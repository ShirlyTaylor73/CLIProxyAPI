package executor

import (
	"context"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// Plan-limited rules follow the account of the current attempt, and the routing
// hint always names the tier that the body carries.
func TestCodexPlanLimitedServiceTierOnWire(t *testing.T) {
	cfg := &config.Config{Payload: config.PayloadConfig{Default: []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "gpt-5.4", PlanTypes: []string{"team"}}},
		Params: map[string]any{"service_tier": "priority"},
	}}}}
	for _, path := range codexWirePaths {
		t.Run(path, func(t *testing.T) {
			server := newCodexWireServer(t)
			for _, tt := range []struct{ name, plan, clientTier, want string }{
				{name: "team", plan: "team", want: "priority"},
				{name: "retried on plus", plan: "plus"},
				{name: "client leaves it open", plan: "team", clientTier: "auto", want: "priority"},
				// The translation drops tiers the upstream does not accept; the rule must not replace them.
				{name: "client chose standard", plan: "team", clientTier: "default"},
				{name: "client chose flex", plan: "team", clientTier: "flex"},
			} {
				if path == "compact" && tt.clientTier != "" {
					tt.want = tt.clientTier // compact requests are forwarded without translation
				}
				auth := codexOAuthTestAuth(server.URL)
				auth.Attributes["plan_type"] = tt.plan
				payload := `{"model":"gpt-5.4","input":"hello"}`
				if tt.clientTier != "" {
					payload = `{"model":"gpt-5.4","input":"hello","service_tier":"` + tt.clientTier + `"}`
				}
				request := server.send(t, context.Background(), cfg, auth, path, "gpt-5.4", http.Header{}, payload)
				if got := ojson.GetBytes(request.Body, "service_tier").String(); got != tt.want {
					t.Errorf("%s: service_tier = %q, want %q", tt.name, got, tt.want)
				}
				hint := "model=gpt-5.4"
				if tt.want != "" {
					hint += ";tier=" + tt.want
				}
				if got := request.Header.Get("X-Codex-Routing-Hint"); got != hint {
					t.Errorf("%s: routing hint = %q, want %q", tt.name, got, hint)
				}
			}
		})
	}
}
