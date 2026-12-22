package executor

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexidentity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexIdentityModesOnWire(t *testing.T) {
	const payload = `{"model":"gpt-5.6-luna","input":"hello"}`
	// The model catalog forces an older identity on this model.
	override := registry.ModelOverrideHeaders("gpt-5.6-luna")
	if override["user-agent"] == "" {
		t.Fatal("model catalog no longer overrides gpt-5.6-luna; pick another model")
	}
	desktop := http.Header{
		"User-Agent": {"Codex Desktop/0.178.0 (Mac OS 26.5.2; arm64) unknown (Codex Desktop; 26.1.1)"},
		"Originator": {"Codex Desktop"},
	}
	tui := http.Header{
		"User-Agent": {"codex-tui/0.179.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.179.0)"},
		"Originator": {"codex-tui"},
		"Version":    {"0.179.0"},
	}
	browser := http.Header{"User-Agent": {"Mozilla/5.0 (X11; Linux x86_64)"}, "Version": {"0.100.0"}}
	builtin := codexidentity.Default(nil)
	desktopIdentity := codexidentity.Identity{UserAgent: desktop.Get("User-Agent"), Originator: "Codex Desktop", Version: "0.178.0"}

	tests := []struct {
		name   string
		mode   string
		locked string
		client http.Header
		want   codexidentity.Identity
	}{
		{name: "auto official", client: desktop, want: desktopIdentity},
		{name: "auto tui", mode: config.CodexIdentityAuto, client: tui, want: builtin},
		{name: "auto browser", client: browser, want: builtin},
		{name: "auto no identity", client: http.Header{}, want: builtin},
		{name: "enforce official", mode: config.CodexIdentityEnforce, client: desktop, want: builtin},
		{name: "locked", locked: "Codex Desktop/0.177.0 (Windows 11; x86_64)", client: desktop, want: codexidentity.Identity{UserAgent: "Codex Desktop/0.177.0 (Windows 11; x86_64)", Originator: "Codex Desktop", Version: "0.177.0"}},
		{name: "locked without version", locked: "my-agent", client: tui, want: codexidentity.Identity{UserAgent: "my-agent", Originator: "my-agent"}},
		{name: "passthrough keeps catalog override", mode: config.CodexIdentityPassthrough, client: tui, want: codexidentity.Identity{UserAgent: override["user-agent"], Originator: override["originator"], Version: "0.179.0"}},
	}
	for _, tt := range tests {
		for _, path := range codexWirePaths {
			t.Run(tt.name+"/"+path, func(t *testing.T) {
				server := newCodexWireServer(t)
				cfg := &config.Config{CodexHeaderDefaults: config.CodexHeaderDefaults{UserAgent: tt.locked}}
				cfg.Codex.IdentityMode = tt.mode
				got := server.send(t, context.Background(), cfg, codexOAuthTestAuth(server.URL), path, "gpt-5.6-luna", tt.client, payload).Header
				for key, want := range map[string]string{"User-Agent": tt.want.UserAgent, "Originator": tt.want.Originator, "Version": tt.want.Version} {
					if value := got.Get(key); value != want {
						t.Errorf("%s = %q, want %q", key, value, want)
					}
				}
				if !codexWireIsWebsocket(path) {
					if value := got.Get("Accept-Encoding"); value != "zstd,gzip" {
						t.Errorf("Accept-Encoding = %q", value)
					}
					if value, sent := got["Connection"]; sent {
						t.Errorf("Connection = %q, want none", value)
					}
				}
			})
		}
	}
}

func TestCodexIdentityLeavesAPIKeyRequestsUnchanged(t *testing.T) {
	for _, path := range []string{codexWireHTTP, codexWireSSE, codexWireWebsocket} {
		t.Run(path, func(t *testing.T) {
			server := newCodexWireServer(t)
			got := server.send(t, context.Background(), &config.Config{}, codexAPIKeyTestAuth(server.URL), path, "gpt-5.4", http.Header{}, `{"model":"gpt-5.4","input":"hello"}`).Header
			if got.Get("User-Agent") != codexUserAgent || got.Get("Originator") != codexOriginator || got.Get("Version") != "" {
				t.Fatalf("API-key identity changed: %v", got)
			}
		})
	}
}

func TestCodexPrepareRequestIdentityByEndpoint(t *testing.T) {
	want := codexidentity.Default(nil)
	auth := &cliproxyauth.Auth{Provider: "codex", Metadata: map[string]any{"access_token": "oauth-token", "account_id": "acct"}}
	for _, tt := range []struct {
		target                 string
		originator, version    bool
		userAgentIsLeftAsGiven bool
	}{
		{target: "https://chatgpt.com/backend-api/codex/alpha/search", originator: true, version: true},
		{target: "https://chatgpt.com/backend-api/wham/usage"},
		{target: "https://api.openai.com/v1/realtime?call_id=1", originator: true, version: true},
		{target: "https://api.openai.com/v1/responses", userAgentIsLeftAsGiven: true},
	} {
		t.Run(strings.TrimPrefix(tt.target, "https://"), func(t *testing.T) {
			req, errRequest := http.NewRequest(http.MethodGet, tt.target, nil)
			if errRequest != nil {
				t.Fatal(errRequest)
			}
			req.Header = http.Header{"User-Agent": {"third-party/1.0"}, "Originator": {"third-party"}, "Version": {"1.0"}}
			if errPrepare := NewCodexExecutor(&config.Config{}).PrepareRequest(req, auth); errPrepare != nil {
				t.Fatal(errPrepare)
			}
			wantHeaders := map[string]string{"User-Agent": want.UserAgent, "Originator": "", "Version": ""}
			if tt.originator {
				wantHeaders["Originator"] = want.Originator
			}
			if tt.version {
				wantHeaders["Version"] = want.Version
			}
			if tt.userAgentIsLeftAsGiven {
				wantHeaders = map[string]string{"User-Agent": "third-party/1.0", "Originator": "third-party", "Version": "1.0"}
			}
			for key, value := range wantHeaders {
				if got := req.Header.Get(key); got != value {
					t.Errorf("%s = %q, want %q", key, got, value)
				}
			}
		})
	}
}
