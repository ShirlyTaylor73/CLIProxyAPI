package executor

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	utls "github.com/refraction-networking/utls"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codextls"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// fakeChatGPT serves chatgpt.com behind a CONNECT proxy, so requests use the real
// Codex transport end to end.
type fakeChatGPT struct {
	proxyURL string
	// connections counts the tunnels opened through the proxy.
	connections atomic.Int32
	server      *httptest.Server
}

func newFakeChatGPT(t *testing.T, handler http.HandlerFunc) *fakeChatGPT {
	t.Helper()
	fake := &fakeChatGPT{server: httptest.NewTLSServer(handler)}
	t.Cleanup(fake.server.Close)
	t.Cleanup(codextls.OverrideTLSConfigForTest(&utls.Config{InsecureSkipVerify: true}))
	fake.proxyURL = fake.newProxy(t)
	return fake
}

// newProxy adds another exit in front of the same upstream.
func (f *fakeChatGPT) newProxy(t *testing.T) string {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream, errDial := net.Dial("tcp", f.server.Listener.Addr().String())
		if errDial != nil {
			http.Error(w, errDial.Error(), http.StatusBadGateway)
			return
		}
		client, _, errHijack := w.(http.Hijacker).Hijack()
		if errHijack != nil {
			_ = upstream.Close()
			return
		}
		f.connections.Add(1)
		if _, errWrite := io.WriteString(client, "HTTP/1.1 200 OK\r\n\r\n"); errWrite != nil {
			_ = client.Close()
			_ = upstream.Close()
			return
		}
		var once sync.Once
		closeBoth := func() { once.Do(func() { _ = client.Close(); _ = upstream.Close() }) }
		go func() { defer closeBoth(); _, _ = io.Copy(upstream, client) }()
		go func() { defer closeBoth(); _, _ = io.Copy(client, upstream) }()
	}))
	t.Cleanup(proxy.Close)
	return proxy.URL
}

func codexPoolTestConfig() *config.Config {
	enabled := true
	cfg := &config.Config{}
	cfg.Codex.ConnectionPool.Enabled = &enabled
	return cfg
}

func (f *fakeChatGPT) auth(id string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID: id, Provider: "codex", ProxyURL: f.proxyURL,
		Metadata: map[string]any{"type": "codex", "access_token": "token-" + id, "refresh_token": "refresh-" + id},
	}
}

const codexPoolTestCompleted = `{"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`

func codexPoolTestRequest(session string) (cliproxyexecutor.Request, cliproxyexecutor.Options) {
	payload := []byte(`{"model":"gpt-5.4","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	if session != "" {
		payload = []byte(`{"model":"gpt-5.4","stream":true,"prompt_cache_key":"` + session + `","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	}
	return cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: payload, Stream: true, Headers: http.Header{}}
}

func TestCodexCookiesAreSharedByWebsocketAndHTTP(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	fake := newFakeChatGPT(t, func(w http.ResponseWriter, r *http.Request) {
		kind := "http"
		if websocket.IsWebSocketUpgrade(r) {
			kind = "ws"
		}
		mu.Lock()
		seen = append(seen, kind+" "+r.Header.Get("Cookie"))
		mu.Unlock()
		if kind == "ws" {
			w.Header().Add("Set-Cookie", "__cf_bm=edge; Path=/; Secure")
			w.Header().Add("Set-Cookie", "account=secret; Path=/; Secure")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+codexPoolTestCompleted+"\n\n")
	})
	auth := fake.auth("cookie-ws")
	auth.Metadata["http_to_websockets"] = true
	t.Cleanup(func() { CloseCodexWebsocketSessionsForAuthID(auth.ID, "test") })

	exec := NewCodexAutoExecutor(codexPoolTestConfig())
	for range 2 {
		req, opts := codexPoolTestRequest("")
		result, errStream := exec.ExecuteStream(t.Context(), auth, req, opts)
		if errStream != nil {
			t.Fatal(errStream)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
		}
	}
	// The rejected upgrade also moves the account's second request to HTTP.
	want := []string{"ws ", "http __cf_bm=edge", "http __cf_bm=edge"}
	if !slices.Equal(seen, want) {
		t.Fatalf("cookies = %q, want %q", seen, want)
	}
}

// runCodexPoolTest sends one streaming request and returns the first error.
func runCodexPoolTest(ctx context.Context, exec *CodexAutoExecutor, auth *cliproxyauth.Auth, session string) error {
	req, opts := codexPoolTestRequest(session)
	result, errStream := exec.ExecuteStream(ctx, auth, req, opts)
	if errStream != nil {
		return errStream
	}
	var errChunk error
	for chunk := range result.Chunks {
		if errChunk == nil {
			errChunk = chunk.Err
		}
	}
	return errChunk
}

func mustRunCodexPoolTest(t *testing.T, exec *CodexAutoExecutor, auth *cliproxyauth.Auth, session string) {
	t.Helper()
	if errRun := runCodexPoolTest(t.Context(), exec, auth, session); errRun != nil {
		t.Fatal(errRun)
	}
}

func writeCodexPoolTestSSE(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, "data: "+codexPoolTestCompleted+"\n\n")
}

func TestCodexHTTPKeepAliveReusesOneConnectionPerAccountAndProxy(t *testing.T) {
	fake := newFakeChatGPT(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Connection"); got != "" {
			t.Errorf("Connection header = %q, which the official client never sends", got)
		}
		writeCodexPoolTestSSE(w)
	})
	exec := NewCodexAutoExecutor(codexPoolTestConfig())
	first, second := fake.auth("keepalive-a"), fake.auth("keepalive-b")
	expect := func(want int32, step string) {
		t.Helper()
		if got := fake.connections.Load(); got != want {
			t.Fatalf("%s: connections = %d, want %d", step, got, want)
		}
	}

	for range 5 {
		mustRunCodexPoolTest(t, exec, first, "")
	}
	expect(1, "five requests of one account")
	mustRunCodexPoolTest(t, exec, second, "")
	expect(2, "another account")
	moved := first.Clone()
	moved.ProxyURL = fake.newProxy(t)
	mustRunCodexPoolTest(t, exec, moved, "")
	expect(3, "another proxy")
	renewed := first.Clone()
	renewed.Metadata["refresh_token"] = "rotated"
	mustRunCodexPoolTest(t, exec, renewed, "")
	expect(4, "rotated credential")
	CloseCodexWebsocketSessionsForAuthID(first.ID, "test")
	mustRunCodexPoolTest(t, exec, first, "")
	expect(5, "removed account")

	unpooled := NewCodexAutoExecutor(&config.Config{})
	for range 2 {
		mustRunCodexPoolTest(t, unpooled, first, "")
	}
	expect(7, "pool disabled")
	cookiesOnly := codexPoolTestConfig()
	cookiesOnly.Codex.ConnectionPool.MaxIdleConnsPerHost = new(int)
	for range 2 {
		mustRunCodexPoolTest(t, NewCodexAutoExecutor(cookiesOnly), first, "")
	}
	expect(9, "cookies only")
}

func TestCodexHTTPKeepAliveDropsCancelledConnection(t *testing.T) {
	var requests atomic.Int32
	fake := newFakeChatGPT(t, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) > 1 {
			writeCodexPoolTestSSE(w)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	exec := NewCodexAutoExecutor(codexPoolTestConfig())
	auth := fake.auth("keepalive-cancel")
	t.Cleanup(func() { CloseCodexWebsocketSessionsForAuthID(auth.ID, "test") })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, opts := codexPoolTestRequest("")
	result, errStream := exec.ExecuteStream(ctx, auth, req, opts)
	if errStream != nil {
		t.Fatal(errStream)
	}
	<-result.Chunks
	cancel()
	for range result.Chunks {
	}
	mustRunCodexPoolTest(t, exec, auth, "")
	if got := fake.connections.Load(); got != 2 {
		t.Fatalf("connections = %d, want 2", got)
	}
}

func TestCodexHTTPKeepAliveRedialsClosedConnectionOnce(t *testing.T) {
	var requests atomic.Int32
	var closeFrom, closeTo int32
	fake := newFakeChatGPT(t, func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil || len(body) == 0 {
			t.Errorf("request body = %q, %v", body, errRead)
		}
		if n := requests.Add(1); n >= closeFrom && n <= closeTo {
			conn, _, errHijack := w.(http.Hijacker).Hijack()
			if errHijack != nil {
				t.Error(errHijack)
				return
			}
			_ = conn.Close()
			return
		}
		writeCodexPoolTestSSE(w)
	})
	exec := NewCodexAutoExecutor(codexPoolTestConfig())
	auth := fake.auth("keepalive-stale")
	t.Cleanup(func() { CloseCodexWebsocketSessionsForAuthID(auth.ID, "test") })

	closeFrom, closeTo = 2, 2
	mustRunCodexPoolTest(t, exec, auth, "")
	mustRunCodexPoolTest(t, exec, auth, "")
	if got := requests.Load(); got != 3 {
		t.Fatalf("requests = %d, want the closed one to be sent again once", got)
	}
	if got := fake.connections.Load(); got != 2 {
		t.Fatalf("connections = %d, want 2", got)
	}

	closeFrom, closeTo = 4, 100
	if errRun := runCodexPoolTest(t.Context(), exec, auth, ""); errRun == nil {
		t.Fatal("a request that failed twice reported success")
	}
	if got := requests.Load(); got != 5 {
		t.Fatalf("requests = %d, want one repeat", got)
	}
	if errRun := runCodexPoolTest(t.Context(), exec, auth, ""); errRun == nil {
		t.Fatal("a request that failed on a new connection reported success")
	}
	if got := requests.Load(); got != 6 {
		t.Fatalf("requests = %d, want no repeat on a new connection", got)
	}
}
