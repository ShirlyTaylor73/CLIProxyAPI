package codextls

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	stdtls "crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	tls "github.com/refraction-networking/utls"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

// The expected values below were read from ClientHellos sent by the official
// codex 0.179.0 x86_64-unknown-linux-musl release on Ubuntu 24.04. SNI and key
// share contents vary per connection and are reduced to stable markers.
var (
	officialRustls = helloSummary{
		ciphers: "130213011303c02cc02bcca9c030c02fcca800ff",
		extensions: []string{
			"0:sni", "5:0100000000", "10:000811ec001d00170018", "11:0100",
			"13:001a0503040306030807080608050804060105010401090409050906",
			"23:", "35:", "43:0403040303", "45:0101", "51:11ec/1216,001d/32",
		},
	}
	officialOpenSSL = helloSummary{
		ciphers: "130213031301c02cc030009fcca9cca8ccaac02bc02f009ec024c028006bc023c0270067c00ac0140039c009c0130033009d009c003d003c0035002f",
		extensions: []string{
			"65281:00", "0:sni", "11:0100", "10:001011ec001d0017001e0018001901000101", "35:", "22:", "23:",
			"13:003409050906090404030503060308070808081a081b081c0809080a080b080408050806040105010601030303010302040205020602",
			"43:0403040303", "45:0101", "51:11ec/1216,001d/32",
		},
	}
)

type helloSummary struct {
	ciphers    string
	extensions []string
}

func summarizeHello(t *testing.T, record []byte) helloSummary {
	t.Helper()
	body := record[4:] // handshake type and length
	if got := binary.BigEndian.Uint16(body); got != 0x0303 {
		t.Fatalf("legacy version = %#x", got)
	}
	body = body[2+32:]
	if body[0] != 32 {
		t.Fatalf("session ID length = %d, want 32", body[0])
	}
	body = body[1+int(body[0]):]
	cipherLength := int(binary.BigEndian.Uint16(body))
	summary := helloSummary{ciphers: hex.EncodeToString(body[2 : 2+cipherLength])}
	body = body[2+cipherLength:]
	if hex.EncodeToString(body[:2]) != "0100" {
		t.Fatalf("compression methods = %x", body[:2])
	}
	for body = body[4:]; len(body) > 0; {
		id, length := binary.BigEndian.Uint16(body), int(binary.BigEndian.Uint16(body[2:]))
		data := body[4 : 4+length]
		body = body[4+length:]
		value := hex.EncodeToString(data)
		switch id {
		case 0:
			value = "sni"
		case 51:
			var shares []string
			for data = data[2:]; len(data) > 0; {
				size := int(binary.BigEndian.Uint16(data[2:]))
				shares = append(shares, fmt.Sprintf("%x/%d", data[:2], size))
				data = data[4+size:]
			}
			value = strings.Join(shares, ",")
		}
		summary.extensions = append(summary.extensions, fmt.Sprintf("%d:%s", id, value))
	}
	return summary
}

func captureHello(t *testing.T, profile Profile) helloSummary {
	t.Helper()
	client, server := net.Pipe()
	record := make(chan []byte, 1)
	go func() {
		defer func() { _ = server.Close() }()
		header := make([]byte, 5)
		if _, err := io.ReadFull(server, header); err != nil {
			record <- nil
			return
		}
		payload := make([]byte, binary.BigEndian.Uint16(header[3:]))
		if _, err := io.ReadFull(server, payload); err != nil {
			payload = nil
		}
		record <- payload
	}()
	opts := Options{dial: func(context.Context, string, string) (net.Conn, error) { return client, nil }}
	if _, err := opts.dialTLS(t.Context(), "tcp", "chatgpt.com:443", profile); err == nil {
		t.Fatal("handshake against a closed peer succeeded")
	}
	payload := <-record
	if payload == nil {
		t.Fatal("no ClientHello was sent")
	}
	return summarizeHello(t, payload)
}

func TestOpenSSLHelloMatchesOfficialClient(t *testing.T) {
	got := captureHello(t, ProfileOpenSSL)
	if got.ciphers != officialOpenSSL.ciphers || !slices.Equal(got.extensions, officialOpenSSL.extensions) {
		t.Fatalf("hello = %+v\nwant  %+v", got, officialOpenSSL)
	}
}

func TestRustlsHelloMatchesOfficialClient(t *testing.T) {
	orders := make(map[string]bool)
	for range 8 {
		got := captureHello(t, ProfileRustls)
		orders[strings.Join(got.extensions, "|")] = true
		sorted, want := slices.Clone(got.extensions), slices.Clone(officialRustls.extensions)
		slices.Sort(sorted)
		slices.Sort(want)
		if got.ciphers != officialRustls.ciphers || !slices.Equal(sorted, want) {
			t.Fatalf("hello = %+v\nwant  %+v", got, officialRustls)
		}
	}
	if len(orders) < 2 {
		t.Fatal("extension order did not change between handshakes")
	}
}

// testUpstream is a TLS server that records raw request heads and ALPN.
type testUpstream struct {
	addr  string
	roots *x509.CertPool
	heads chan string
}

func newTestUpstream(t *testing.T) *testUpstream {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "codex test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"chatgpt.com"}, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := stdtls.Listen("tcp", "127.0.0.1:0", &stdtls.Config{
		Certificates: []stdtls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		NextProtos:   []string{"h2", "http/1.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	upstream := &testUpstream{addr: listener.Addr().String(), roots: x509.NewCertPool(), heads: make(chan string, 8)}
	upstream.roots.AddCert(leaf)
	go func() {
		for {
			conn, errAccept := listener.Accept()
			if errAccept != nil {
				return
			}
			go upstream.serve(conn)
		}
	}()
	return upstream
}

func (u *testUpstream) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	var head strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		head.WriteString(line)
		if line == "\r\n" {
			break
		}
	}
	u.heads <- head.String()
	_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	_, _ = io.Copy(io.Discard, reader)
}

func headerNames(head string) []string {
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(head), "\r\n")[1:] {
		names = append(names, line[:strings.IndexByte(line, ':')])
	}
	return names
}

// startProxy runs an HTTP CONNECT or SOCKS5 proxy that always tunnels to target.
func startProxy(t *testing.T, scheme, target string) (string, chan string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	seen := make(chan string, 8)
	go func() {
		for {
			conn, errAccept := listener.Accept()
			if errAccept != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				reader := bufio.NewReader(conn)
				if scheme == "http" {
					req, errRead := http.ReadRequest(reader)
					if errRead != nil {
						return
					}
					seen <- req.Host
					_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
				} else {
					greeting := make([]byte, 3)
					_, _ = io.ReadFull(reader, greeting)
					_, _ = conn.Write([]byte{5, 0})
					header := make([]byte, 5)
					_, _ = io.ReadFull(reader, header)
					rest := make([]byte, int(header[4])+2)
					_, _ = io.ReadFull(reader, rest)
					seen <- fmt.Sprintf("%s:%d", rest[:header[4]], binary.BigEndian.Uint16(rest[header[4]:]))
					_, _ = conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
				}
				upstream, errDial := net.Dial("tcp", target)
				if errDial != nil {
					return
				}
				defer func() { _ = upstream.Close() }()
				go func() { _, _ = io.Copy(upstream, reader) }()
				_, _ = io.Copy(conn, upstream)
			}()
		}
	}()
	return scheme + "://" + listener.Addr().String(), seen
}

func TestHTTPTransportWireFormatThroughProxies(t *testing.T) {
	upstream := newTestUpstream(t)
	for _, scheme := range []string{"direct", "http", "socks5"} {
		t.Run(scheme, func(t *testing.T) {
			opts := Options{ProxyURL: "direct", tlsConfig: &tls.Config{RootCAs: upstream.roots}}
			var seen chan string
			if scheme == "direct" {
				opts.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, upstream.addr)
				}
			} else {
				opts.ProxyURL, seen = startProxy(t, scheme, upstream.addr)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{
				"User-Agent", "Originator", "Chatgpt-Account-Id", "Authorization", "Content-Type", "Accept", "Accept-Encoding",
				"Thread-Id", "Session-Id", "X-Client-Request-Id", "X-Codex-Turn-Metadata", "X-Codex-Beta-Features", "Version", "X-Custom",
			} {
				req.Header.Set(name, "v")
			}
			resp, err := (&http.Client{Transport: NewHTTPTransport(opts)}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.ProtoMajor != 1 {
				t.Fatalf("protocol = %s, want HTTP/1.1", resp.Proto)
			}
			_ = resp.Body.Close()
			head := <-upstream.heads
			want := []string{
				"version", "x-codex-beta-features", "x-codex-turn-metadata", "x-client-request-id", "session-id", "thread-id",
				"accept", "content-type", "authorization", "chatgpt-account-id", "originator", "user-agent",
				"x-custom", "accept-encoding", "host", "content-length",
			}
			if got := headerNames(head); !slices.Equal(got, want) {
				t.Fatalf("headers = %v\nwant      %v", got, want)
			}
			if seen != nil {
				if got := <-seen; got != "chatgpt.com:443" {
					t.Fatalf("proxy target = %q", got)
				}
			}
		})
	}
}

func TestWebsocketDialerWireFormat(t *testing.T) {
	upstream := newTestUpstream(t)
	proxyURL, seen := startProxy(t, "http", upstream.addr)
	dialer := &websocket.Dialer{EnableCompression: true, Proxy: http.ProxyFromEnvironment}
	ConfigureWebsocketDialer(dialer, Options{ProxyURL: proxyURL, tlsConfig: &tls.Config{RootCAs: upstream.roots}})
	header := http.Header{}
	for _, name := range []string{"Thread-Id", "Session-Id", "Authorization", "User-Agent", "Originator", "Openai-Beta", "Chatgpt-Account-Id", "Version"} {
		header.Set(name, "v")
	}
	_, _, err := dialer.DialContext(t.Context(), "wss://chatgpt.com/backend-api/codex/responses", header)
	if !errors.Is(err, websocket.ErrBadHandshake) {
		t.Fatalf("dial error = %v, want the server's non-upgrade response", err)
	}
	want := []string{
		"Host", "Connection", "Upgrade", "Sec-WebSocket-Version", "Sec-WebSocket-Key",
		"chatgpt-account-id", "authorization", "user-agent", "originator", "openai-beta", "version",
		"session-id", "thread-id", "sec-websocket-extensions",
	}
	if got := headerNames(<-upstream.heads); !slices.Equal(got, want) {
		t.Fatalf("headers = %v\nwant      %v", got, want)
	}
	if got := <-seen; got != "chatgpt.com:443" {
		t.Fatalf("proxy target = %q", got)
	}
}

func TestInvalidProxyNeverDialsDirectly(t *testing.T) {
	hits := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits <- struct{}{} }))
	defer server.Close()
	const setting = "ftp://user:secret-password@proxy.example:21"
	for name, attempt := range map[string]func() error{
		"dialer": func() error {
			_, err := Dialer(setting).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
			return err
		},
		"http": func() error {
			_, err := (&http.Client{Transport: NewHTTPTransport(Options{ProxyURL: setting})}).Get(server.URL)
			return err
		},
		"websocket": func() error {
			dialer := &websocket.Dialer{}
			ConfigureWebsocketDialer(dialer, Options{ProxyURL: setting})
			_, _, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			return err
		},
	} {
		err := attempt()
		if _, ok := errors.AsType[*proxyutil.ConfigError](err); !ok {
			t.Errorf("%s error = %v, want ConfigError", name, err)
			continue
		}
		if strings.Contains(err.Error(), "secret-password") {
			t.Errorf("%s error leaks the proxy password: %v", name, err)
		}
	}
	if len(hits) != 0 {
		t.Fatal("an invalid proxy setting produced a direct request")
	}
}

func TestEmptyProxyInheritsEnvironment(t *testing.T) {
	proxyURL, seen := startProxy(t, "http", "127.0.0.1:1")
	parsed, err := url.Parse(proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{environmentProxy: func(req *http.Request) (*url.URL, error) {
		if req.URL.Scheme != "https" || req.URL.Host != "chatgpt.com:443" {
			t.Errorf("proxy lookup URL = %v", req.URL)
		}
		return parsed, nil
	}}
	conn, err := opts.dialRaw(t.Context(), "tcp", "chatgpt.com:443")
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if got := <-seen; got != "chatgpt.com:443" {
		t.Fatalf("proxy target = %q", got)
	}

	opts.environmentProxy = func(*http.Request) (*url.URL, error) { return nil, errors.New("bad http://user:secret@host") }
	if _, err = opts.dialRaw(t.Context(), "tcp", "chatgpt.com:443"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("environment error = %v, want a redacted failure", err)
	}
}

func TestRoutingAndProfileSelection(t *testing.T) {
	for host, want := range map[string]bool{
		"chatgpt.com": true, "ChatGPT.com.": true, "auth.openai.com": true,
		"api.openai.com": false, "chatgpt.com.example": false, "ab.chatgpt.com": false,
	} {
		if got := IsProtectedHost(host); got != want {
			t.Errorf("IsProtectedHost(%q) = %t, want %t", host, got, want)
		}
	}
	if !Enabled(nil) || !Enabled(&config.Config{}) {
		t.Error("the official profile is not the default")
	}
	if Enabled(&config.Config{Codex: config.CodexConfig{TLSProfile: "chrome"}}) {
		t.Error("tls-profile chrome did not disable the official profile")
	}
}
