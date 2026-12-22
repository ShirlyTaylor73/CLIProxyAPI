package helps

import (
	"reflect"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestPayloadRuleConditions(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	previous := payloadRuleNow
	payloadRuleNow = func() time.Time { return now }
	t.Cleanup(func() { payloadRuleNow = previous })

	team := &cliproxyauth.Auth{Provider: "codex", Attributes: map[string]string{"plan_type": " Team "}}
	plus := &cliproxyauth.Auth{Provider: "codex", Attributes: map[string]string{"plan_type": "plus"}}
	for _, tt := range []struct {
		name      string
		plans     []string
		expiresAt string
		auth      *cliproxyauth.Auth
		want      bool
	}{
		{name: "no conditions", want: true},
		{name: "plan matches", plans: []string{"business", "team"}, auth: team, want: true},
		{name: "other plan", plans: []string{"team"}, auth: plus},
		{name: "unknown plan", plans: []string{"team"}, auth: &cliproxyauth.Auth{Provider: "codex"}},
		{name: "blank plan entry", plans: []string{""}, auth: &cliproxyauth.Auth{Provider: "codex"}},
		{name: "no account", plans: []string{"team"}},
		{name: "before expiry", expiresAt: "2026-12-21T20:00:01+08:00", want: true},
		{name: "at expiry", expiresAt: "2026-12-21T12:00:00Z"},
		{name: "after expiry", expiresAt: "2026-12-20T00:00:00Z"},
		{name: "malformed expiry", expiresAt: "2027-01-01"},
		{name: "plan matches after expiry", plans: []string{"team"}, expiresAt: "2026-12-20T00:00:00Z", auth: team},
	} {
		t.Run(tt.name, func(t *testing.T) {
			models := []config.PayloadModelRule{{Name: "*", PlanTypes: tt.plans}}
			rule := func(path string, value any) []config.PayloadRule {
				return []config.PayloadRule{{Models: models, ExpiresAt: tt.expiresAt, Params: map[string]any{path: value}}}
			}
			cfg := &config.Config{Payload: config.PayloadConfig{
				Default:     rule("default", "on"),
				DefaultRaw:  rule("default_raw", `"on"`),
				Override:    rule("override", "on"),
				OverrideRaw: rule("override_raw", `"on"`),
				Replace: []config.PayloadReplaceRule{{
					Models: models, ExpiresAt: tt.expiresAt,
					Target:       config.PayloadReplaceTarget{Paths: []string{"replace"}},
					Replacements: []config.PayloadReplacement{{"off": "on"}},
				}},
				Filter: []config.PayloadFilterRule{{Models: models, ExpiresAt: tt.expiresAt, Params: []string{"filter"}}},
			}}
			before := cfg.CloneForRuntime()
			body := []byte(`{"model":"gpt-5.4","override":"off","override_raw":"off","replace":"off","filter":"off"}`)
			finalize := NewPayloadFinalizer(cfg, "codex", "gpt-5.4", "codex", "", body, cliproxyexecutor.Request{Model: "gpt-5.4"}, cliproxyexecutor.Options{}, tt.auth)
			doc := ojson.NewDoc(finalize(body))
			for _, path := range []string{"default", "default_raw", "override", "override_raw", "replace"} {
				if got := doc.Get(path).String() == "on"; got != tt.want {
					t.Errorf("%s applied = %t, want %t", path, got, tt.want)
				}
			}
			if got := !doc.Get("filter").Exists(); got != tt.want {
				t.Errorf("filter applied = %t, want %t", got, tt.want)
			}
			if !reflect.DeepEqual(before.Payload, cfg.Payload) {
				t.Error("evaluating rules changed the configuration")
			}
		})
	}
}

// One entry that does not apply must not disable the others of its rule.
func TestPayloadRulePlanIsPerModelEntry(t *testing.T) {
	cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "gpt-*", PlanTypes: []string{"team"}}, {Name: "gpt-5.4"}},
		Params: map[string]any{"service_tier": "priority"},
	}}}}
	for model, want := range map[string]string{"gpt-5.4": "priority", "gpt-5.5": ""} {
		body := []byte(`{"model":"` + model + `"}`)
		finalize := NewPayloadFinalizer(cfg, "codex", model, "codex", "", body, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		if got := ojson.GetBytes(finalize(body), "service_tier").String(); got != want {
			t.Errorf("%s: service_tier = %q, want %q", model, got, want)
		}
	}
}
