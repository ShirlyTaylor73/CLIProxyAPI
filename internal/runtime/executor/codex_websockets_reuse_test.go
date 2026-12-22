package executor

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	codexSocketTestCreated = `{"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","output":[]}}`
	codexSocketTestDelta   = `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"partial"}`
)

// codexSocketTestTurn is one request that reached the fake upstream.
type codexSocketTestTurn struct {
	conn    *websocket.Conn
	socket  int32
	request int32
	payload []byte
	header  http.Header
}

func (turn codexSocketTestTurn) reply(frames ...string) bool {
	for _, frame := range frames {
		if turn.conn.WriteMessage(websocket.TextMessage, []byte(frame)) != nil {
			return false
		}
	}
	return true
}

// codexSocketUpstream is a fake upstream that keeps its WebSockets open.
type codexSocketUpstream struct {
	*fakeChatGPT
	http atomic.Int32
	// reject is the status that answers further upgrades, or zero to accept them.
	reject atomic.Int32
	mu     sync.Mutex
	turns  []codexSocketTestTurn
	opened int32
	closed chan int32
}

// newCodexSocketUpstream answers every request with handle, which returns false to close
// the socket. A nil handle completes every response.
func newCodexSocketUpstream(t *testing.T, handle func(codexSocketTestTurn) bool) *codexSocketUpstream {
	t.Helper()
	if handle == nil {
		handle = func(turn codexSocketTestTurn) bool {
			return turn.reply(codexSocketTestCreated, codexPoolTestCompleted)
		}
	}
	upstream := &codexSocketUpstream{closed: make(chan int32, 64)}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream.fakeChatGPT = newFakeChatGPT(t, func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			upstream.http.Add(1)
			writeCodexPoolTestSSE(w)
			return
		}
		if status := upstream.reject.Load(); status != 0 {
			w.WriteHeader(int(status))
			return
		}
		conn, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Error(errUpgrade)
			return
		}
		upstream.mu.Lock()
		upstream.opened++
		socket := upstream.opened
		upstream.mu.Unlock()
		defer func() { _ = conn.Close(); upstream.closed <- socket }()
		for request := int32(1); ; request++ {
			_, payload, errRead := conn.ReadMessage()
			if errRead != nil {
				return
			}
			turn := codexSocketTestTurn{conn: conn, socket: socket, request: request, payload: payload, header: r.Header.Clone()}
			upstream.mu.Lock()
			upstream.turns = append(upstream.turns, turn)
			upstream.mu.Unlock()
			if !handle(turn) {
				return
			}
		}
	})
	return upstream
}

func (u *codexSocketUpstream) socketAuth(t *testing.T, id string) *cliproxyauth.Auth {
	auth := u.auth(id)
	auth.Metadata["http_to_websockets"] = true
	t.Cleanup(func() { CloseCodexWebsocketSessionsForAuthID(id, "test") })
	return auth
}

// sockets lists the socket that carried each request, in order.
func (u *codexSocketUpstream) sockets() []int32 {
	u.mu.Lock()
	defer u.mu.Unlock()
	sockets := make([]int32, 0, len(u.turns))
	for _, turn := range u.turns {
		sockets = append(sockets, turn.socket)
	}
	return sockets
}

func (u *codexSocketUpstream) expectSockets(t *testing.T, step string, want ...int32) {
	t.Helper()
	if got := u.sockets(); !slices.Equal(got, want) {
		t.Fatalf("%s: sockets per request = %v, want %v", step, got, want)
	}
}

func (u *codexSocketUpstream) waitClosed(t *testing.T, want int32) {
	t.Helper()
	select {
	case got := <-u.closed:
		if got != want {
			t.Fatalf("socket %d closed, want %d", got, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("socket %d stayed open", want)
	}
}

func TestCodexSocketReuseWithinOneClientSession(t *testing.T) {
	for _, mode := range []string{"stream", "buffered stream", "single response"} {
		t.Run(mode, func(t *testing.T) {
			upstream := newCodexSocketUpstream(t, nil)
			cfg := codexPoolTestConfig()
			cfg.Codex.StreamBootstrapBuffering = mode == "buffered stream"
			exec := NewCodexAutoExecutor(cfg)
			auth := upstream.socketAuth(t, "socket-reuse")
			for range 5 {
				if mode != "single response" {
					mustRunCodexPoolTest(t, exec, auth, "session-a")
					continue
				}
				req, opts := codexPoolTestRequest("session-a")
				opts.Stream = false
				if _, errExecute := exec.Execute(t.Context(), auth, req, opts); errExecute != nil {
					t.Fatal(errExecute)
				}
			}
			upstream.expectSockets(t, "five requests", 1, 1, 1, 1, 1)
			if got := upstream.connections.Load(); got != 1 {
				t.Fatalf("connections = %d, want 1", got)
			}
			// Each request stands on its own: nothing refers to the previous one.
			for i, turn := range upstream.turns {
				if got := ojson.GetBytes(turn.payload, "previous_response_id"); got.Exists() {
					t.Errorf("request %d refers to %s", i, got.Raw)
				}
				if got := ojson.GetBytes(turn.payload, "input.#").Int(); got != 1 {
					t.Errorf("request %d has %d input items", i, got)
				}
			}
		})
	}
}

func TestCodexSocketReuseKeepsOwnersApart(t *testing.T) {
	upstream := newCodexSocketUpstream(t, nil)
	exec := NewCodexAutoExecutor(codexPoolTestConfig())
	first := upstream.socketAuth(t, "socket-owner-a")
	second := upstream.socketAuth(t, "socket-owner-b")

	mustRunCodexPoolTest(t, exec, first, "session-a")
	mustRunCodexPoolTest(t, exec, first, "session-b")
	mustRunCodexPoolTest(t, exec, second, "session-a")
	upstream.expectSockets(t, "sessions and accounts", 1, 2, 3)

	moved := first.Clone()
	moved.ProxyURL = upstream.newProxy(t)
	mustRunCodexPoolTest(t, exec, moved, "session-a")
	upstream.expectSockets(t, "another proxy", 1, 2, 3, 4)

	mustRunCodexPoolTest(t, exec, second, "session-a")
	upstream.expectSockets(t, "the other account keeps its socket", 1, 2, 3, 4, 3)

	// Without a session, requests of unrelated clients would share one socket.
	for range 2 {
		mustRunCodexPoolTest(t, exec, first, "")
	}
	upstream.expectSockets(t, "unnamed session", 1, 2, 3, 4, 3, 5, 6)

	unpooled := NewCodexAutoExecutor(&config.Config{})
	for range 2 {
		mustRunCodexPoolTest(t, unpooled, second, "session-c")
	}
	upstream.expectSockets(t, "pool disabled", 1, 2, 3, 4, 3, 5, 6, 7, 8)
}

func TestCodexSocketReuseNeverSharesConcurrently(t *testing.T) {
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	upstream := newCodexSocketUpstream(t, func(turn codexSocketTestTurn) bool {
		arrived <- struct{}{}
		<-release
		return turn.reply(codexSocketTestCreated, codexPoolTestCompleted)
	})
	exec := NewCodexAutoExecutor(codexPoolTestConfig())
	auth := upstream.socketAuth(t, "socket-concurrent")
	results := make(chan error, 2)
	for range 2 {
		selected := auth.Clone()
		go func() { results <- runCodexPoolTest(t.Context(), exec, selected, "session-a") }()
	}
	<-arrived
	<-arrived
	close(release)
	for range 2 {
		if errRun := <-results; errRun != nil {
			t.Fatal(errRun)
		}
	}
	got := upstream.sockets()
	slices.Sort(got)
	if !slices.Equal(got, []int32{1, 2}) {
		t.Fatalf("sockets = %v, want one per request", got)
	}
	// One idle socket per session is enough; the other one closes.
	var surplus int32
	select {
	case surplus = <-upstream.closed:
	case <-time.After(10 * time.Second):
		t.Fatal("both sockets stayed open")
	}
	mustRunCodexPoolTest(t, exec, auth, "session-a")
	if last := upstream.sockets()[2]; last != 3-surplus {
		t.Fatalf("third request used socket %d after socket %d closed", last, surplus)
	}
}

func TestCodexSocketIsNotKeptAfterUnfinishedResponse(t *testing.T) {
	for _, tc := range []struct {
		name, last string
		wantErr    bool
	}{
		{"failed", `{"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"code":"server_error","message":"failed"}}}`, true},
		{"error", `{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"bad"}}`, true},
		{"incomplete", `{"type":"response.incomplete","response":{"id":"resp_1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[]}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newCodexSocketUpstream(t, func(turn codexSocketTestTurn) bool {
				if turn.socket == 1 {
					return turn.reply(codexSocketTestCreated, codexSocketTestDelta, tc.last)
				}
				return turn.reply(codexSocketTestCreated, codexPoolTestCompleted)
			})
			exec := NewCodexAutoExecutor(codexPoolTestConfig())
			auth := upstream.socketAuth(t, "socket-"+tc.name)
			if errRun := runCodexPoolTest(t.Context(), exec, auth, "session-a"); (errRun != nil) != tc.wantErr {
				t.Fatalf("first request: %v", errRun)
			}
			upstream.waitClosed(t, 1)
			mustRunCodexPoolTest(t, exec, auth, "session-a")
			upstream.expectSockets(t, tc.name, 1, 2)
		})
	}

	t.Run("cancelled", func(t *testing.T) {
		upstream := newCodexSocketUpstream(t, func(turn codexSocketTestTurn) bool {
			if turn.socket == 1 {
				return turn.reply(codexSocketTestCreated, codexSocketTestDelta)
			}
			return turn.reply(codexSocketTestCreated, codexPoolTestCompleted)
		})
		exec := NewCodexAutoExecutor(codexPoolTestConfig())
		auth := upstream.socketAuth(t, "socket-cancelled")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req, opts := codexPoolTestRequest("session-a")
		result, errStream := exec.ExecuteStream(ctx, auth, req, opts)
		if errStream != nil {
			t.Fatal(errStream)
		}
		<-result.Chunks
		cancel()
		for range result.Chunks {
		}
		upstream.waitClosed(t, 1)
		mustRunCodexPoolTest(t, exec, auth, "session-a")
		upstream.expectSockets(t, "cancelled", 1, 2)
	})
}

func TestCodexSocketClosesOnFrameBetweenResponses(t *testing.T) {
	upstream := newCodexSocketUpstream(t, func(turn codexSocketTestTurn) bool {
		if turn.socket == 1 {
			return turn.reply(codexSocketTestCreated, codexPoolTestCompleted, codexSocketTestDelta)
		}
		return turn.reply(codexSocketTestCreated, codexPoolTestCompleted)
	})
	exec := NewCodexAutoExecutor(codexPoolTestConfig())
	auth := upstream.socketAuth(t, "socket-unsolicited")
	mustRunCodexPoolTest(t, exec, auth, "session-a")
	upstream.waitClosed(t, 1)
	mustRunCodexPoolTest(t, exec, auth, "session-a")
	upstream.expectSockets(t, "unsolicited frame", 1, 2)
}

// A reused socket may turn out to be gone or expired only when the next request uses it.
func TestCodexSocketRedialsUnusableReusedSocketOnce(t *testing.T) {
	limit := `{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"websocket_connection_limit_reached","message":"limit"}}`
	for _, tc := range []struct {
		name string
		last func(codexSocketTestTurn) bool
	}{
		{"closed", func(codexSocketTestTurn) bool { return false }},
		{"expired", func(turn codexSocketTestTurn) bool { return turn.reply(limit) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newCodexSocketUpstream(t, func(turn codexSocketTestTurn) bool {
				if turn.socket == 1 && turn.request == 2 {
					return tc.last(turn)
				}
				return turn.reply(codexSocketTestCreated, codexPoolTestCompleted)
			})
			exec := NewCodexAutoExecutor(codexPoolTestConfig())
			auth := upstream.socketAuth(t, "socket-redial-"+tc.name)
			for range 3 {
				mustRunCodexPoolTest(t, exec, auth, "session-a")
			}
			upstream.expectSockets(t, tc.name, 1, 1, 2, 2)
			if first, second := string(upstream.turns[1].payload), string(upstream.turns[2].payload); first != second {
				t.Errorf("the repeated request changed:\n%s\n%s", first, second)
			}
			if got := upstream.http.Load(); got != 0 {
				t.Errorf("HTTP requests = %d, want 0", got)
			}
		})
	}
}

// Once dialing again did not help either, the request continues over HTTP, and so do the
// account's next requests.
func TestCodexSocketFailureFallsBackToHTTP(t *testing.T) {
	for _, buffering := range []bool{false, true} {
		upstream := newCodexSocketUpstream(t, func(turn codexSocketTestTurn) bool {
			return turn.socket == 1 && turn.request == 1 && turn.reply(codexSocketTestCreated, codexPoolTestCompleted)
		})
		cfg := codexPoolTestConfig()
		cfg.Codex.StreamBootstrapBuffering = buffering
		exec := NewCodexAutoExecutor(cfg)
		auth := upstream.socketAuth(t, "socket-fallback")
		for range 3 {
			mustRunCodexPoolTest(t, exec, auth, "session-a")
		}
		upstream.expectSockets(t, "fallback", 1, 1, 2)
		if got := upstream.http.Load(); got != 2 {
			t.Fatalf("buffering=%t: HTTP requests = %d, want 2", buffering, got)
		}
		CloseCodexWebsocketSessionsForAuthID(auth.ID, "test")
	}
}

// When the replacement connection is refused, the refusal decides what happens.
func TestCodexSocketRedialRefused(t *testing.T) {
	for _, tc := range []struct {
		status   int
		wantHTTP int32
	}{
		{http.StatusServiceUnavailable, 1},
		{http.StatusTooManyRequests, 0},
	} {
		for _, stream := range []bool{true, false} {
			upstream := newCodexSocketUpstream(t, func(turn codexSocketTestTurn) bool {
				return turn.request == 1 && turn.reply(codexSocketTestCreated, codexPoolTestCompleted)
			})
			exec := NewCodexAutoExecutor(codexPoolTestConfig())
			auth := upstream.socketAuth(t, "socket-refused")
			mustRunCodexPoolTest(t, exec, auth, "session-a")
			upstream.reject.Store(int32(tc.status))

			var errRun error
			if stream {
				errRun = runCodexPoolTest(t.Context(), exec, auth, "session-a")
			} else {
				req, opts := codexPoolTestRequest("session-a")
				opts.Stream = false
				_, errRun = exec.Execute(t.Context(), auth, req, opts)
			}
			if got := upstream.http.Load(); got != tc.wantHTTP {
				t.Errorf("%d, stream=%t: HTTP requests = %d, want %d", tc.status, stream, got, tc.wantHTTP)
			}
			if tc.wantHTTP == 1 {
				if errRun != nil {
					t.Errorf("%d, stream=%t: %v", tc.status, stream, errRun)
				}
			} else if status, ok := errRun.(interface{ StatusCode() int }); !ok || status.StatusCode() != tc.status {
				t.Errorf("%d, stream=%t: error = %v", tc.status, stream, errRun)
			}
			CloseCodexWebsocketSessionsForAuthID(auth.ID, "test")
		}
	}
}

func TestCodexSocketFailureAfterOutputIsNotReplayed(t *testing.T) {
	upstream := newCodexSocketUpstream(t, func(turn codexSocketTestTurn) bool {
		if turn.request == 1 {
			return turn.reply(codexSocketTestCreated, codexPoolTestCompleted)
		}
		turn.reply(codexSocketTestCreated, codexSocketTestDelta)
		return false
	})
	exec := NewCodexAutoExecutor(codexPoolTestConfig())
	auth := upstream.socketAuth(t, "socket-no-replay")
	mustRunCodexPoolTest(t, exec, auth, "session-a")
	if errRun := runCodexPoolTest(t.Context(), exec, auth, "session-a"); errRun == nil {
		t.Fatal("a response that broke off was reported as complete")
	}
	upstream.expectSockets(t, "no replay", 1, 1)
	if got := upstream.http.Load(); got != 0 {
		t.Fatalf("HTTP requests = %d, want 0", got)
	}
	if helps.CodexWebsocketUnavailable(auth) {
		t.Error("a response that broke off after output moved the account to HTTP")
	}
}

func TestCodexSocketFollowsAccountAndConfigChanges(t *testing.T) {
	upstream := newCodexSocketUpstream(t, nil)
	cfg := codexPoolTestConfig()
	exec := NewCodexAutoExecutor(cfg)
	auth := upstream.socketAuth(t, "socket-lifecycle")
	mustRunCodexPoolTest(t, exec, auth, "session-a")

	renewed := auth.Clone()
	renewed.Metadata["access_token"] = "renewed"
	helps.SyncCodexAuthConnections(renewed)
	upstream.waitClosed(t, 1)
	mustRunCodexPoolTest(t, exec, renewed, "session-a")
	upstream.expectSockets(t, "refreshed credential", 1, 2)
	if got := upstream.turns[1].header.Get("Authorization"); !strings.HasSuffix(got, "renewed") {
		t.Errorf("the new socket used %q", got)
	}

	helps.SyncCodexAuthConnections(renewed)
	mustRunCodexPoolTest(t, exec, renewed, "session-a")
	upstream.expectSockets(t, "unchanged credential", 1, 2, 2)

	disabled := renewed.Clone()
	disabled.Disabled = true
	helps.SyncCodexAuthConnections(disabled)
	upstream.waitClosed(t, 2)

	mustRunCodexPoolTest(t, exec, renewed, "session-a")
	CloseCodexWebsocketSessionsForAuthID(auth.ID, "removed")
	upstream.waitClosed(t, 3)
}

// A socket in use while its account or configuration changes finishes its response and
// then closes.
func TestCodexSocketInUseIsNotKeptAfterChange(t *testing.T) {
	for _, change := range []string{"account", "config"} {
		t.Run(change, func(t *testing.T) {
			arrived, release := make(chan struct{}), make(chan struct{})
			upstream := newCodexSocketUpstream(t, func(turn codexSocketTestTurn) bool {
				arrived <- struct{}{}
				<-release
				return turn.reply(codexSocketTestCreated, codexPoolTestCompleted)
			})
			cfg := codexPoolTestConfig()
			publisher := helps.RegisterProxyPoolPublisher()
			helps.AdvanceProxyPoolGeneration(publisher, cfg)
			exec := NewCodexAutoExecutor(cfg)
			auth := upstream.socketAuth(t, "socket-change-"+change)
			done := make(chan error, 1)
			selected := auth.Clone()
			go func() { done <- runCodexPoolTest(t.Context(), exec, selected, "session-a") }()
			<-arrived
			if change == "account" {
				renewed := auth.Clone()
				renewed.Metadata["access_token"] = "renewed"
				helps.SyncCodexAuthConnections(renewed)
			} else {
				helps.AdvanceProxyPoolGeneration(publisher, codexPoolTestConfig())
			}
			close(release)
			if errRun := <-done; errRun != nil {
				t.Fatal(errRun)
			}
			upstream.waitClosed(t, 1)
		})
	}
}

func TestCodexHTTPToWebsocketsProviderDefault(t *testing.T) {
	cfg := &config.Config{}
	cfg.Codex.HTTPToWebsockets = true
	login := &cliproxyauth.Auth{ID: "default-login", Provider: "codex", Metadata: map[string]any{"access_token": "token"}}
	optedOut := login.Clone()
	optedOut.Metadata["http_to_websockets"] = false
	optedIn := login.Clone()
	optedIn.Metadata["http_to_websockets"] = true
	apiKey := &cliproxyauth.Auth{ID: "default-key", Provider: "codex", Attributes: map[string]string{"api_key": "key"}}
	for _, tc := range []struct {
		name string
		cfg  *config.Config
		auth *cliproxyauth.Auth
		want bool
	}{
		{"login follows the default", cfg, login, true},
		{"login opted out", cfg, optedOut, false},
		{"login opted in", &config.Config{}, optedIn, true},
		{"default off", &config.Config{}, login, false},
		{"API key", cfg, apiKey, false},
		{"no credential", cfg, nil, false},
	} {
		if got := codexHTTPToWebsocketsEnabled(tc.cfg, tc.auth); got != tc.want {
			t.Errorf("%s: enabled = %t, want %t", tc.name, got, tc.want)
		}
	}
}

// A relay may drop Session-Id. The turn metadata then names the session, and values that
// change with every request reach the upstream in the request, not in the handshake.
func TestCodexSocketReuseFollowsTurnMetadataSession(t *testing.T) {
	upstream := newCodexSocketUpstream(t, nil)
	exec := NewCodexAutoExecutor(codexPoolTestConfig())
	auth := upstream.socketAuth(t, "socket-metadata")
	for _, turn := range []string{"turn-1", "turn-2"} {
		req, opts := codexPoolTestRequest("")
		opts.Headers.Set("User-Agent", "codex_cli_rs/0.150.0 (Mac OS 26.0.0; arm64) iTerm.app")
		opts.Headers.Set("Originator", "codex_cli_rs")
		opts.Headers.Set("X-Codex-Turn-Metadata", `{"session_id":"11111111-1111-4111-8111-111111111111","turn_id":"`+turn+`"}`)
		opts.Headers.Set("X-Client-Request-Id", turn)
		opts.Headers.Set("X-Codex-Turn-State", "foreign-"+turn)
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
	upstream.expectSockets(t, "two turns", 1, 1)
	turnIDs := map[string]bool{}
	for i, turn := range upstream.turns {
		if state := ojson.GetBytes(turn.payload, "client_metadata.x-codex-turn-state"); state.Exists() {
			t.Errorf("request %d sent a turn state of unknown origin: %s", i, state.Raw)
		}
		metadata := ojson.GetBytes(turn.payload, "client_metadata.x-codex-turn-metadata").String()
		if id := ojson.Get(metadata, "turn_id").String(); id != "" {
			turnIDs[id] = true
		}
	}
	if len(turnIDs) != 2 {
		t.Errorf("turn IDs = %v, want one per request", turnIDs)
	}
}
