package config

import "testing"

func TestCodexIdentityAndTLSSettings(t *testing.T) {
	for _, tt := range []struct {
		name, raw, wantIdentity, wantTLS string
	}{
		{name: "v8", raw: "upstream: {codex: {identity-mode: Enforce, tls-profile: CHROME}}\n", wantIdentity: CodexIdentityEnforce, wantTLS: CodexTLSProfileChrome},
		{name: "legacy", raw: "codex: {identity-mode: passthrough, tls-profile: codex}\n", wantIdentity: CodexIdentityPassthrough, wantTLS: CodexTLSProfileCodex},
		{name: "invalid values use the defaults", raw: "upstream: {codex: {identity-mode: random, tls-profile: firefox}}\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, errParse := ParseConfigBytes([]byte(tt.raw))
			if errParse != nil {
				t.Fatal(errParse)
			}
			if cfg.Codex.IdentityMode != tt.wantIdentity || cfg.Codex.TLSProfile != tt.wantTLS {
				t.Fatalf("identity-mode = %q, tls-profile = %q", cfg.Codex.IdentityMode, cfg.Codex.TLSProfile)
			}
		})
	}
}
