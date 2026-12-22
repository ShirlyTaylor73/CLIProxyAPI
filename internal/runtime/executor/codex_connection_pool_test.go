package executor

import (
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
	want := []string{"ws ", "http __cf_bm=edge", "ws __cf_bm=edge", "http __cf_bm=edge"}
	if !slices.Equal(seen, want) {
		t.Fatalf("cookies = %q, want %q", seen, want)
	}
}
