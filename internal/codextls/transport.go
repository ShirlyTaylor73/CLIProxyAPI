// Package codextls reproduces the TLS and HTTP/1.1 wire format of the official
// Codex client, and resolves the proxy every OpenAI-facing connection must use.
package codextls

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	tls "github.com/refraction-networking/utls"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/httpwire"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/proxy"
)

// Options configures one transport or WebSocket dialer.
type Options struct {
	// ProxyURL is the effective proxy setting. Empty inherits HTTPS_PROXY and NO_PROXY.
	ProxyURL string
	// HandshakeContext optionally bounds the TLS handshake.
	HandshakeContext func(context.Context) (context.Context, context.CancelFunc)
	// ClassifyHandshakeError optionally annotates a failed handshake.
	ClassifyHandshakeError func(parent, handshake context.Context, err error) error

	// Test seams.
	dial             func(ctx context.Context, network, addr string) (net.Conn, error)
	environmentProxy func(*http.Request) (*url.URL, error)
	tlsConfig        *tls.Config
}

// Enabled reports whether cfg selects the official client's TLS profiles.
func Enabled(cfg *config.Config) bool {
	return cfg == nil || !cfg.Codex.UsesChromeTLS()
}

// IsProtectedHost reports whether host is an OpenAI account endpoint that must see
// the official client's transport. API-key traffic to api.openai.com is excluded.
func IsProtectedHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return host == "chatgpt.com" || host == "auth.openai.com"
}

var tlsConfigForTest atomic.Pointer[tls.Config]

// OverrideTLSConfigForTest makes every Codex connection start from cfg, so tests can
// trust a local server. It returns a function that restores the previous value.
func OverrideTLSConfigForTest(cfg *tls.Config) func() {
	previous := tlsConfigForTest.Swap(cfg)
	return func() { tlsConfigForTest.Store(previous) }
}

type connObserverKey struct{}

// WithConnObserver makes dials that use ctx pass their raw connection through
// observe before the TLS handshake, so callers can count bytes on the wire.
func WithConnObserver(ctx context.Context, observe func(net.Conn) net.Conn) context.Context {
	if observe == nil {
		return ctx
	}
	return context.WithValue(ctx, connObserverKey{}, observe)
}

// ContextDialer is a dialer that also supports cancellation.
type ContextDialer interface {
	proxy.Dialer
	proxy.ContextDialer
}

// Dialer returns a proxy-aware TCP dialer for HTTPS upstreams. The proxy setting is
// resolved for every dial, and an unusable setting fails the dial with a
// *proxyutil.ConfigError instead of connecting directly.
func Dialer(proxyURL string) ContextDialer {
	return proxyDialer{opts: Options{ProxyURL: proxyURL}}
}

type proxyDialer struct{ opts Options }

// Dial implements proxy.Dialer.
func (d proxyDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

// DialContext implements proxy.ContextDialer.
func (d proxyDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d.opts.dialRaw(ctx, network, addr)
}

func (o Options) dialRaw(ctx context.Context, network, addr string) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if o.dial != nil {
		return o.dial(ctx, network, addr)
	}
	proxyURL := strings.TrimSpace(o.ProxyURL)
	if proxyURL == "" {
		inherited, errInherited := o.inheritedProxy(addr)
		if errInherited != nil {
			return nil, errInherited
		}
		proxyURL = inherited
	}
	direct := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	if proxyURL == "" {
		return direct.DialContext(ctx, network, addr)
	}
	dialer, mode, errBuild := proxyutil.BuildDialer(proxyURL)
	if errBuild != nil {
		return nil, proxyutil.NewConfigError(proxyURL, errBuild)
	}
	if mode == proxyutil.ModeDirect || dialer == nil {
		return direct.DialContext(ctx, network, addr)
	}
	contextDialer, ok := dialer.(proxy.ContextDialer)
	if !ok {
		return nil, proxyutil.NewConfigError(proxyURL, errors.New("proxy dialer does not support cancellation"))
	}
	conn, errDial := contextDialer.DialContext(ctx, network, addr)
	// SOCKS interrupts a blocked handshake through a socket deadline.
	if errDial != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return conn, errDial
}

func (o Options) inheritedProxy(addr string) (string, error) {
	lookup := o.environmentProxy
	if lookup == nil {
		lookup = http.ProxyFromEnvironment
	}
	proxyURL, errProxy := lookup(&http.Request{URL: &url.URL{Scheme: "https", Host: addr}})
	if errProxy != nil {
		// The standard library error quotes the raw value, which may hold credentials.
		return "", &proxyutil.ConfigError{Setting: "environment", Cause: errors.New("malformed proxy environment variable")}
	}
	if proxyURL == nil {
		return "", nil
	}
	return proxyURL.String(), nil
}

func (o Options) dialTLS(ctx context.Context, network, addr string, profile Profile) (net.Conn, error) {
	host, _, errSplit := net.SplitHostPort(addr)
	if errSplit != nil {
		return nil, fmt.Errorf("codex tls: split upstream address: %w", errSplit)
	}
	rawConn, errDial := o.dialRaw(ctx, network, addr)
	if errDial != nil {
		return nil, fmt.Errorf("codex tls: dial upstream: %w", errDial)
	}
	if observe, ok := ctx.Value(connObserverKey{}).(func(net.Conn) net.Conn); ok {
		rawConn = observe(rawConn)
	}
	tlsConfig := &tls.Config{}
	if o.tlsConfig != nil {
		tlsConfig = o.tlsConfig.Clone()
	} else if override := tlsConfigForTest.Load(); override != nil {
		tlsConfig = override.Clone()
	}
	tlsConfig.ServerName = host
	tlsConn := tls.UClient(rawConn, tlsConfig, tls.HelloCustom)
	fail := func(stage string, err error) (net.Conn, error) {
		if errClose := rawConn.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
			log.Debugf("codex tls: close failed connection: %v", errClose)
		}
		return nil, fmt.Errorf("codex tls: %s: %w", stage, err)
	}
	if errPreset := tlsConn.ApplyPreset(clientHelloSpec(profile)); errPreset != nil {
		return fail("apply ClientHello", errPreset)
	}
	handshakeCtx, cancel := ctx, context.CancelFunc(func() {})
	if o.HandshakeContext != nil {
		handshakeCtx, cancel = o.HandshakeContext(ctx)
	}
	defer cancel()
	if errHandshake := tlsConn.HandshakeContext(handshakeCtx); errHandshake != nil {
		if o.ClassifyHandshakeError != nil {
			errHandshake = o.ClassifyHandshakeError(ctx, handshakeCtx, errHandshake)
		}
		return fail("handshake upstream", errHandshake)
	}
	order := httpHeaders
	if profile == ProfileRustls {
		order = websocketHeaders
	}
	return httpwire.NewClientRequestConn(tlsConn, order), nil
}

// NewHTTPTransport returns an HTTP/1.1 transport with the official client's HTTPS
// profile. Connections close with their response, so no idle connection is shared
// between accounts.
func NewHTTPTransport(opts Options) *http.Transport {
	return &http.Transport{
		// A negative limit disables idle reuse without adding "Connection: close",
		// which the official client never sends.
		MaxIdleConnsPerHost: -1,
		DialContext:         opts.dialRaw,
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return opts.dialTLS(ctx, network, addr, ProfileOpenSSL)
		},
	}
}

type routingTransport struct {
	protected http.RoundTripper
	fallback  http.RoundTripper
}

// NewRoutingTransport sends protected HTTPS hosts through the official profile and
// every other request through fallback.
func NewRoutingTransport(opts Options, fallback http.RoundTripper) http.RoundTripper {
	return &routingTransport{protected: NewHTTPTransport(opts), fallback: fallback}
}

// RoundTrip implements http.RoundTripper.
func (t *routingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL != nil && req.URL.Scheme == "https" && IsProtectedHost(req.URL.Hostname()) {
		return t.protected.RoundTrip(req)
	}
	if t.fallback == nil {
		return http.DefaultTransport.RoundTrip(req)
	}
	return t.fallback.RoundTrip(req)
}

// CloseIdleConnections implements the optional http.Client hook.
func (t *routingTransport) CloseIdleConnections() {
	if closer, ok := t.fallback.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// ConfigureWebsocketDialer makes dialer use the official client's WebSocket
// profile. The proxy tunnel is built inside the dial functions because
// gorilla/websocket cannot combine Dialer.Proxy with NetDialTLSContext.
func ConfigureWebsocketDialer(dialer *websocket.Dialer, opts Options) {
	dialer.Proxy = nil
	dialer.NetDialContext = opts.dialRaw
	dialer.NetDialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return opts.dialTLS(ctx, network, addr, ProfileRustls)
	}
}
