package executor

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	codexTestSessionID = "0199c0de-0000-7000-8000-00000000000a"
	codexTestParentID  = "0199c0de-0000-7000-8000-00000000000b"
	codexTestTurnID    = "0199c0de-0000-7000-8000-00000000000c"
	codexTestDeviceID  = "0199c0de-0000-7000-8000-00000000000d"
)

// codexClientIDRequest is a request as an official client sends it.
func codexClientIDRequest() (http.Header, string) {
	const metadata = `{"installation_id":"` + codexTestDeviceID + `","session_id":"` + codexTestSessionID + `","thread_id":"` + codexTestSessionID + `","turn_id":"` + codexTestTurnID + `","window_id":"` + codexTestSessionID + `:3","parent_thread_id":"` + codexTestParentID + `","parent_response_id":"resp_1","prompt_cache_key":"` + codexTestSessionID + `","sequence":3}`
	quoted := strings.ReplaceAll(metadata, `"`, `\"`)
	payload := `{"model":"gpt-5.4","prompt_cache_key":"` + codexTestSessionID + `","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}],"internal_chat_message_metadata_passthrough":{"turn_id":"` + codexTestTurnID + `"}}],` +
		`"client_metadata":{"x-codex-installation-id":"` + codexTestDeviceID + `","session_id":"` + codexTestSessionID + `","thread_id":"` + codexTestSessionID + `","turn_id":"` + codexTestTurnID + `","x-codex-window-id":"` + codexTestSessionID + `:3","x-codex-turn-metadata":"` + quoted + `"}}`
	return http.Header{
		"Session-Id":            {codexTestSessionID},
		"Thread-Id":             {codexTestSessionID},
		"X-Client-Request-Id":   {codexTestSessionID},
		"X-Codex-Window-Id":     {codexTestSessionID + ":3"},
		"X-Codex-Turn-Metadata": {metadata},
	}, payload
}

// codexSentIDs lists every place a client ID reaches the upstream.
func codexSentIDs(request codexWireRequest) map[string]string {
	body := ojson.ParseBytes(request.Body)
	ids := map[string]string{
		"body prompt_cache_key": body.Get("prompt_cache_key").String(),
		"input turn_id":         body.Get("input.#(internal_chat_message_metadata_passthrough).internal_chat_message_metadata_passthrough.turn_id").String(),
	}
	for _, name := range []string{"Session-Id", "Thread-Id", "X-Client-Request-Id", "X-Codex-Window-Id"} {
		ids["header "+name] = request.Header.Get(name)
	}
	for _, name := range []string{"x-codex-installation-id", "session_id", "thread_id", "turn_id", "x-codex-window-id"} {
		ids["client_metadata "+name] = body.Get("client_metadata." + name).String()
	}
	for source, raw := range map[string]string{"header": request.Header.Get("X-Codex-Turn-Metadata"), "body": body.Get("client_metadata.x-codex-turn-metadata").String()} {
		for _, name := range []string{"installation_id", "session_id", "thread_id", "turn_id", "window_id", "parent_thread_id", "parent_response_id", "prompt_cache_key"} {
			ids[source+" metadata "+name] = ojson.Get(raw, name).String()
		}
	}
	return ids
}

func TestCodexClientIDsAreIsolatedPerAccount(t *testing.T) {
	headers, payload := codexClientIDRequest()
	originals := codexSentIDs(codexWireRequest{Header: headers, Body: []byte(payload)})
	for _, path := range codexWirePaths {
		t.Run(path, func(t *testing.T) {
			server := newCodexWireServer(t)
			send := func(cfg *config.Config, auth *cliproxyauth.Auth) map[string]string {
				return codexSentIDs(server.send(t, codexDownstreamContext(t, "key"), cfg, auth, path, "gpt-5.4", headers.Clone(), payload))
			}
			account := func(id string) *cliproxyauth.Auth {
				auth := codexOAuthTestAuth(server.URL)
				auth.ID, auth.Metadata["account_id"], auth.Metadata["email"] = id, id, id+"@example.com"
				return auth
			}
			first := send(&config.Config{}, account("a"))
			mapped := make(map[string]string) // original -> derived
			for place, original := range originals {
				if original == "" {
					t.Fatalf("%s is missing from the client request", place)
				}
				got := first[place]
				if strings.HasSuffix(place, "parent_response_id") {
					if got != original {
						t.Errorf("%s = %q, want the upstream's own ID", place, got)
					}
					continue
				}
				original, wantSuffix, _ := strings.Cut(original, ":")
				got, suffix, _ := strings.Cut(got, ":")
				if parsed, errParse := uuid.Parse(got); errParse != nil || parsed.Version() != 4 || got == original || suffix != wantSuffix {
					t.Errorf("%s = %q for %q", place, first[place], originals[place])
				}
				if previous, seen := mapped[original]; seen && previous != got {
					t.Errorf("%s = %q, but the same ID is %q elsewhere", place, got, previous)
				}
				mapped[original] = got
			}
			if len(mapped) != 4 {
				t.Errorf("mapped %d different IDs, want 4", len(mapped))
			}
			again, other := send(&config.Config{}, account("a")), send(&config.Config{}, account("b"))
			for place, value := range first {
				if again[place] != value {
					t.Errorf("%s changed between requests: %q, %q", place, value, again[place])
				}
				if !strings.HasSuffix(place, "parent_response_id") && other[place] == value {
					t.Errorf("%s is the same on two accounts", place)
				}
			}
			for name, unchanged := range map[string]map[string]string{
				"disabled": send(&config.Config{Codex: config.CodexConfig{IsolateClientIDs: new(bool)}}, account("a")),
				"API key":  send(&config.Config{}, codexAPIKeyTestAuth(server.URL)),
			} {
				for place, original := range originals {
					if unchanged[place] != original {
						t.Errorf("%s: %s = %q, want %q", name, place, unchanged[place], original)
					}
				}
			}
		})
	}
}

// Isolation must run before user payload rules, which keep the last word.
func TestCodexPayloadRulesRunAfterClientIDIsolation(t *testing.T) {
	headers, payload := codexClientIDRequest()
	models := []config.PayloadModelRule{{Name: "*"}}
	for _, path := range codexWirePaths {
		t.Run(path, func(t *testing.T) {
			server := newCodexWireServer(t)
			cfg := &config.Config{Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{Models: models, Params: map[string]any{"prompt_cache_key": "user-key", "client_metadata.session_id": "user-session"}}},
				Filter:   []config.PayloadFilterRule{{Models: models, Params: []string{"client_metadata.thread_id"}}},
			}}
			body := ojson.ParseBytes(server.send(t, context.Background(), cfg, codexOAuthTestAuth(server.URL), path, "gpt-5.4", headers, payload).Body)
			if got := body.Get("prompt_cache_key").String(); got != "user-key" {
				t.Errorf("prompt_cache_key = %q", got)
			}
			if got := body.Get("client_metadata.session_id").String(); got != "user-session" {
				t.Errorf("session_id = %q", got)
			}
			if body.Get("client_metadata.thread_id").Exists() {
				t.Error("filtered thread_id was restored")
			}
		})
	}
}

// The uncompressed retry prepares the same headers a second time.
func TestCodexHeadersAreIsolatedOnce(t *testing.T) {
	auth := codexOAuthTestAuth("https://example.invalid")
	headers := http.Header{"Session-Id": {codexTestSessionID}}
	finalizeCodexHeaders(t.Context(), headers, nil, auth, "gpt-5.4", nil, false)
	first := headers.Get("Session-Id")
	if first == codexTestSessionID {
		t.Fatal("Session-Id was not isolated")
	}
	finalizeCodexHeaders(t.Context(), headers, nil, auth, "gpt-5.4", nil, false)
	if second := headers.Get("Session-Id"); second != first {
		t.Errorf("Session-Id = %q after preparing headers again, want %q", second, first)
	}
}
