package executor

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func codexMetadataPayload(t *testing.T, model string, metadata map[string]any) string {
	t.Helper()
	raw, errMarshal := json.Marshal(map[string]any{"model": model, "input": "hello", "client_metadata": metadata})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	return string(raw)
}

func TestCodexTurnMetadataOnWire(t *testing.T) {
	const desktop = `{"model":"team/gpt-5.4","client_type":"desktop","originator":"Codex Desktop","sandbox":"seatbelt","turn_id":"t-1","big":9007199254740993,"note":"目录😀","nested":{"a":[1,2]}}`
	const rewritten = `{"model":"gpt-5.4","originator":"codex_cli_rs","sandbox":"seccomp","turn_id":"t-1","big":9007199254740993,"note":"\u76ee\u5f55\ud83d\ude00","nested":{"a":[1,2]}}`
	const kept = `{"model":"gpt-5.4","client_type":"desktop","originator":"Codex Desktop","sandbox":"seatbelt","turn_id":"t-1","big":9007199254740993,"note":"\u76ee\u5f55\ud83d\ude00","nested":{"a":[1,2]}}`
	for _, path := range codexWirePaths {
		for _, tt := range []struct {
			name, mode, metadata, want, wantOriginator string
		}{
			{name: "rewritten", metadata: desktop, want: rewritten, wantOriginator: "codex_cli_rs"},
			{name: "passthrough", mode: config.CodexIdentityPassthrough, metadata: desktop, want: kept, wantOriginator: "Codex Desktop"},
			{name: "malformed", metadata: `{"model":`, wantOriginator: "codex_cli_rs"},
			{name: "not an object", metadata: `["team/gpt-5.4"]`, wantOriginator: "codex_cli_rs"},
		} {
			t.Run(path+"/"+tt.name, func(t *testing.T) {
				server := newCodexWireServer(t)
				cfg := &config.Config{}
				cfg.Codex.IdentityMode = tt.mode
				cfg.Codex.IsolateClientIDs = new(bool)
				payload := codexMetadataPayload(t, "gpt-5.4", map[string]any{
					"x-codex-turn-metadata":              tt.metadata,
					"originator":                         "Codex Desktop",
					"x-codex-ws-stream-request-start-ms": "1700000000000",
				})
				got := server.send(t, context.Background(), cfg, codexOAuthTestAuth(server.URL), path, "gpt-5.4", http.Header{"X-Codex-Turn-Metadata": {tt.metadata}, "X-Codex-Ws-Stream-Request-Start-Ms": {"1"}}, payload)
				body := ojson.ParseBytes(got.Body)
				if value := got.Header.Get("X-Codex-Turn-Metadata"); value != tt.want {
					t.Errorf("header metadata = %s, want %s", value, tt.want)
				}
				if value := body.Get("client_metadata.x-codex-turn-metadata").String(); value != tt.want {
					t.Errorf("body metadata = %s, want %s", value, tt.want)
				}
				if value := body.Get("client_metadata.originator").String(); value != tt.wantOriginator {
					t.Errorf("client_metadata.originator = %q, want %q", value, tt.wantOriginator)
				}
				if sent := body.Get("client_metadata.x-codex-ws-stream-request-start-ms").Exists(); sent != codexWireIsWebsocket(path) {
					t.Errorf("WebSocket timing in the body = %t", sent)
				}
				if got.Header.Get("X-Codex-Ws-Stream-Request-Start-Ms") != "" {
					t.Error("WebSocket timing was sent as a header")
				}
				if strings.Contains(string(got.Body), "team/") {
					t.Errorf("routing prefix reached the upstream: %s", got.Body)
				}
			})
		}
	}
}

// User payload rules must see the cleaned metadata and have the last word.
func TestCodexPayloadRulesRunAfterMetadataCleanup(t *testing.T) {
	rule := func(params map[string]any) []config.PayloadRule {
		return []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: params}}
	}
	for _, path := range codexWirePaths {
		t.Run(path, func(t *testing.T) {
			server := newCodexWireServer(t)
			cfg := &config.Config{Payload: config.PayloadConfig{
				Override: rule(map[string]any{
					"client_metadata.originator":                         "user-choice",
					"client_metadata.x-codex-ws-stream-request-start-ms": "user-time",
				}),
				Filter: []config.PayloadFilterRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: []string{"client_metadata.x-codex-turn-metadata"}}},
			}}
			payload := codexMetadataPayload(t, "gpt-5.4", map[string]any{"originator": "Codex Desktop", "x-codex-turn-metadata": `{"model":"gpt-5.4"}`})
			body := ojson.ParseBytes(server.send(t, context.Background(), cfg, codexOAuthTestAuth(server.URL), path, "gpt-5.4", nil, payload).Body)
			if got := body.Get("client_metadata.originator").String(); got != "user-choice" {
				t.Errorf("originator = %q, want the configured value", got)
			}
			if got := body.Get("client_metadata.x-codex-ws-stream-request-start-ms").String(); got != "user-time" {
				t.Errorf("timing = %q, want the configured value", got)
			}
			if body.Get("client_metadata.x-codex-turn-metadata").Exists() {
				t.Error("filtered metadata was restored")
			}
		})
	}
}
