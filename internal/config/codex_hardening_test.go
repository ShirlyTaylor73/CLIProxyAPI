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

func TestCodexClientIDIsolationDefaultsToEnabled(t *testing.T) {
	for raw, want := range map[string]bool{
		"port: 1\n": true,
		"upstream: {codex: {isolate-client-ids: true}}\n":  true,
		"upstream: {codex: {isolate-client-ids: false}}\n": false,
		"codex: {isolate-client-ids: false}\n":             false,
	} {
		cfg, errParse := ParseConfigBytes([]byte(raw))
		if errParse != nil {
			t.Fatal(errParse)
		}
		if got := cfg.Codex.ClientIDIsolationEnabled(); got != want {
			t.Errorf("%q: isolation = %t, want %t", raw, got, want)
		}
	}
}

func TestCodexConnectionPoolSettings(t *testing.T) {
	for _, raw := range []string{
		"upstream: {codex: {connection-pool: {enabled: true, idle-conn-timeout: 45s, max-idle-conns-per-host: 3}}}\n",
		"codex: {connection-pool: {enabled: true, idle-conn-timeout: 45s, max-idle-conns-per-host: 3}}\n",
	} {
		cfg, errParse := ParseConfigBytes([]byte(raw))
		if errParse != nil {
			t.Fatal(errParse)
		}
		pool := cfg.Codex.ConnectionPool
		if pool.Enabled == nil || !*pool.Enabled || pool.IdleConnTimeout != "45s" || pool.MaxIdleConnsPerHost == nil || *pool.MaxIdleConnsPerHost != 3 {
			t.Errorf("%q: pool = %+v", raw, pool)
		}
	}
	cfg, errParse := ParseConfigBytes([]byte("port: 1\n"))
	if errParse != nil {
		t.Fatal(errParse)
	}
	if cfg.Codex.ConnectionPool != (CodexConnectionPoolConfig{}) {
		t.Errorf("default pool = %+v", cfg.Codex.ConnectionPool)
	}
}

func TestCodexHTTPToWebsocketsDefaultsToDisabled(t *testing.T) {
	for raw, want := range map[string]bool{
		"port: 1\n": false,
		"upstream: {codex: {http-to-websockets: true}}\n": true,
		"codex: {http-to-websockets: true}\n":             true,
	} {
		cfg, errParse := ParseConfigBytes([]byte(raw))
		if errParse != nil {
			t.Fatal(errParse)
		}
		if got := cfg.Codex.HTTPToWebsockets; got != want {
			t.Errorf("%q: http-to-websockets = %t, want %t", raw, got, want)
		}
	}
}
