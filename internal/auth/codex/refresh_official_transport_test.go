package codex

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	utls "github.com/refraction-networking/utls"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexidentity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codextls"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

// startTunnelTo returns an HTTP proxy that sends every CONNECT tunnel to target.
func startTunnelTo(t *testing.T, target string) string {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "auth.openai.com:443" {
			t.Errorf("proxy request = %s %s, want CONNECT auth.openai.com:443", r.Method, r.Host)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		upstream, errDial := net.Dial("tcp", target)
		if errDial != nil {
			http.Error(w, "dial failed", http.StatusBadGateway)
			return
		}
		client, _, errHijack := http.NewResponseController(w).Hijack()
		if errHijack != nil {
			_ = upstream.Close()
			return
		}
		_, _ = io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n")
		go func() {
			defer func() { _ = upstream.Close() }()
			_, _ = io.Copy(upstream, client)
		}()
		defer func() { _ = client.Close() }()
		_, _ = io.Copy(client, upstream)
	}))
	t.Cleanup(proxy.Close)
	return proxy.URL
}

func TestRefreshInvalidProxyDoesNotConsumeGrant(t *testing.T) {
	resetCodexRefreshGroupForTest()
	t.Cleanup(resetCodexRefreshGroupForTest)
	t.Cleanup(codextls.OverrideTLSConfigForTest(&utls.Config{InsecureSkipVerify: true}))

	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		identity := codexidentity.Default(nil)
		if r.UserAgent() != identity.UserAgent || r.Header.Get("Originator") != identity.Originator || r.Header.Get("Version") != "" {
			t.Errorf("account request identity = %v", r.Header)
		}
		_, _ = io.WriteString(w, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`)
	}))
	t.Cleanup(server.Close)

	cfg := &config.Config{AuthDir: t.TempDir()}
	const grant = "invalid-proxy-grant"
	for _, invalid := range []string{"bad-scheme://user:secret@proxy.example.com:1", "not a proxy"} {
		_, errRefresh := NewCodexAuthWithProxyURL(cfg, invalid).RefreshTokens(context.Background(), grant)
		if _, ok := errors.AsType[*RefreshPreSendError](errRefresh); !ok {
			t.Fatalf("proxy %q error = %v, want RefreshPreSendError", invalid, errRefresh)
		}
		if _, ok := errors.AsType[*proxyutil.ConfigError](errRefresh); !ok {
			t.Fatalf("proxy %q error = %v, want ConfigError in chain", invalid, errRefresh)
		}
		if strings.Contains(errRefresh.Error(), "secret") {
			t.Fatalf("error exposes the proxy password: %v", errRefresh)
		}
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("token requests with an invalid proxy = %d, want 0", got)
	}

	tokens, errRefresh := NewCodexAuthWithProxyURL(cfg, startTunnelTo(t, server.Listener.Addr().String())).RefreshTokens(context.Background(), grant)
	if errRefresh != nil || tokens.RefreshToken != "new-refresh" || calls.Load() != 1 {
		t.Fatalf("refresh after fixing the proxy = %+v, %v (calls=%d)", tokens, errRefresh, calls.Load())
	}
}

func TestRefreshDroppedAfterSendStaysUnknownOnOfficialTransport(t *testing.T) {
	resetCodexRefreshGroupForTest()
	t.Cleanup(resetCodexRefreshGroupForTest)
	t.Cleanup(codextls.OverrideTLSConfigForTest(&utls.Config{InsecureSkipVerify: true}))

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(server.Close)

	auth := NewCodexAuthWithProxyURL(&config.Config{AuthDir: t.TempDir()}, startTunnelTo(t, server.Listener.Addr().String()))
	if _, errRefresh := auth.RefreshTokens(context.Background(), "dropped-grant"); !IsRefreshOutcomeUnknown(errRefresh) {
		t.Fatalf("error = %v, want unknown outcome", errRefresh)
	}
}
