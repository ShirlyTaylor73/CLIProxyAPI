package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func codexDownstreamContext(t *testing.T, apiKey string) context.Context {
	t.Helper()
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	ginCtx.Set("userApiKey", apiKey)
	return context.WithValue(t.Context(), "gin", ginCtx)
}

func TestCodexTurnStateStaysWithItsAccount(t *testing.T) {
	for _, path := range codexWirePaths {
		for _, source := range []string{"header", "event"} {
			if path == codexWireCompact && source == "event" {
				continue // compact responses have no events
			}
			t.Run(path+"/"+source, func(t *testing.T) {
				state := "state-" + t.Name()
				server := newCodexWireServer(t)
				if source == "header" {
					server.responseHeader.Set("X-Codex-Turn-State", state)
				} else {
					server.event = `{"type":"codex.response.metadata","headers":{"X-Codex-Turn-State":"` + state + `"}}`
				}
				request := func(apiKey, authID string) codexWireRequest {
					t.Helper()
					auth := codexOAuthTestAuth(server.URL)
					auth.ID = authID
					payload := codexMetadataPayload(t, "gpt-5.4", map[string]any{"x-codex-turn-state": state, "kept": "yes"})
					return server.send(t, codexDownstreamContext(t, apiKey), &config.Config{}, auth, path, "gpt-5.4", http.Header{"X-Codex-Turn-State": {state}}, payload)
				}
				for _, step := range []struct {
					name, apiKey, authID string
					kept                 bool
				}{
					{"before it was issued", "key-1", "auth-a", false},
					{"issuing account", "key-1", "auth-a", true},
					{"another API key", "key-2", "auth-a", false},
					{"another account", "key-1", "auth-b", false},
				} {
					got := request(step.apiKey, step.authID)
					want := ""
					if step.kept {
						want = state
					}
					if value := got.Header.Get("X-Codex-Turn-State"); value != want {
						t.Errorf("%s: header = %q, want %q", step.name, value, want)
					}
					body := ojson.ParseBytes(got.Body)
					if value := body.Get("client_metadata.x-codex-turn-state").String(); value != want {
						t.Errorf("%s: client_metadata = %q, want %q", step.name, value, want)
					}
					if body.Get("client_metadata.kept").String() != "yes" {
						t.Errorf("%s: other metadata was lost: %s", step.name, got.Body)
					}
				}
			})
		}
	}
}

// Every frame on a long-lived connection is checked, not only the first one.
func TestCodexDuplexTurnStateIsCheckedPerFrame(t *testing.T) {
	const state = "duplex-state"
	received := make(chan []byte, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Error(errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			_, body, errRead := conn.ReadMessage()
			if errRead != nil {
				return
			}
			received <- body
			events := []string{
				`{"type":"codex.response.metadata","headers":{"x-codex-turn-state":"` + state + `"}}`,
				`{"type":"response.created","response":{"id":"r1","status":"in_progress","output":[]}}`,
				`{"type":"response.completed","response":{"id":"r1","status":"completed","output":[]}}`,
			}
			if ojson.GetBytes(body, "type").String() == "response.steer" {
				events = []string{`{"type":"response.steer.accepted","steer":{"id":"s1","previous_response_id":"r1"}}`}
			}
			for _, event := range events {
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(event)); errWrite != nil {
					return
				}
			}
		}
	}))
	defer server.Close()

	exec := NewCodexWebsocketsExecutor(&config.Config{Codex: config.CodexConfig{ResponseSteering: true}})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	defer exec.CloseExecutionSession(t.Name())
	auth := codexOAuthTestAuth(server.URL)
	auth.ID = "auth-duplex"
	auth.Attributes["websockets"] = "true"
	input := make(chan core.WebsocketInput, 1)
	ctx, cancel := context.WithCancel(codexDownstreamContext(t, "duplex-key"))
	defer cancel()
	ctx = core.WithWebsocketInput(core.WithDownstreamWebsocket(ctx), input)
	frame := func(kind, state string) []byte {
		return []byte(`{"type":"` + kind + `","model":"gpt-5.4","input":[],"previous_response_id":"r1","client_metadata":{"x-codex-turn-state":"` + state + `"}}`)
	}
	opts := core.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, ResponseFormat: sdktranslator.FormatOpenAIResponse, Metadata: map[string]any{core.ExecutionSessionMetadataKey: t.Name()}}
	result, errExecute := exec.ExecuteStream(ctx, auth, core.Request{Model: "gpt-5.4", Payload: []byte(`{"model":"gpt-5.4","input":[],"client_metadata":{"x-codex-turn-state":"` + state + `"}}`)}, opts)
	if errExecute != nil {
		t.Fatal(errExecute)
	}
	waitFor := func(eventType string) {
		t.Helper()
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
			if ojson.GetBytes(chunk.Payload, "type").String() == eventType {
				return
			}
		}
		t.Fatalf("stream ended before %s", eventType)
	}
	check := func(name, want string) {
		t.Helper()
		if got := ojson.GetBytes(<-received, "client_metadata.x-codex-turn-state").String(); got != want {
			t.Errorf("%s: turn state = %q, want %q", name, got, want)
		}
	}
	waitFor("response.completed")
	check("first create", "")
	for _, step := range []struct{ kind, state, want, event string }{
		{"response.create", state, state, "response.completed"},
		{"response.create", "foreign", "", "response.completed"},
		{"response.steer", state, state, "response.steer.accepted"},
	} {
		input <- core.WebsocketInput{Payload: frame(step.kind, step.state)}
		waitFor(step.event)
		check(step.kind+" "+step.state, step.want)
	}
}
