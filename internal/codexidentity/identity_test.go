package codexidentity

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

func TestOfficialClientVersion(t *testing.T) {
	const platform = " (Ubuntu 24.4.0; x86_64) xterm-256color"
	for _, tt := range []struct {
		userAgent, originator, want string
	}{
		{"codex_cli_rs/0.179.0" + platform, "codex_cli_rs", "0.179.0"},
		{"codex_cli_rs/0.179.0" + platform + " (codex_exec; 0.179.0)", "codex_cli_rs", "0.179.0"},
		{"codex_vscode/0.144.0" + platform, "codex_vscode", "0.144.0"},
		{"Codex Desktop/0.180.0-alpha.2" + platform, "Codex Desktop", "0.180.0-alpha.2"},
		{"codex_cli_rs/0.143.9" + platform, "codex_cli_rs", ""},
		{"codex-tui/0.179.0" + platform, "codex-tui", ""},
		{"codex_cli_rs/0.179.0" + platform, "Codex Desktop", ""},
		{"codex_cli_rs/0.179.0" + platform, "", ""},
		{"codex_cli_rs/0.179.0", "codex_cli_rs", ""},
		{"codex_cli_rs/0.179" + platform, "codex_cli_rs", ""},
		{"codex_cli_rs", "codex_cli_rs", ""},
		{"Mozilla/5.0 (X11; Linux x86_64)", "Mozilla", ""},
		{"", "", ""},
	} {
		version, official := officialClientVersion(tt.userAgent, tt.originator)
		if official != (tt.want != "") || (official && version != tt.want) {
			t.Errorf("officialClientVersion(%q, %q) = %q, %t; want %q", tt.userAgent, tt.originator, version, official, tt.want)
		}
	}
}

func TestResolveCloakingDisabledTakesPrecedence(t *testing.T) {
	cfg := &config.Config{CodexHeaderDefaults: config.CodexHeaderDefaults{UserAgent: "locked/1.2.3"}}
	cfg.Codex.IdentityMode = config.CodexIdentityEnforce
	if _, ok := Resolve(cfg, true, nil); ok {
		t.Fatal("disabled cloaking still rewrites the identity")
	}
}

func TestRefreshVersionOnlyMovesForward(t *testing.T) {
	previousURL := latestReleaseURL
	t.Cleanup(func() {
		latestReleaseURL = previousURL
		latestVersion.Store(nil)
	})
	var body string
	status, requests := http.StatusOK, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	latestReleaseURL = server.URL

	for _, tt := range []struct {
		name, body string
		status     int
		want       string
		wantErr    bool
	}{
		{name: "older", body: `{"tag_name":"rust-v0.150.0"}`, want: versionFloor},
		{name: "newer", body: `{"tag_name":"rust-v0.181.2"}`, want: "0.181.2"},
		{name: "rollback", body: `{"tag_name":"rust-v0.180.0"}`, want: "0.181.2"},
		{name: "prerelease tag", body: `{"tag_name":"rust-v0.182.0-alpha.1"}`, want: "0.181.2", wantErr: true},
		{name: "prerelease flag", body: `{"tag_name":"rust-v0.182.0","prerelease":true}`, want: "0.181.2", wantErr: true},
		{name: "other product", body: `{"tag_name":"v9.0.0"}`, want: "0.181.2", wantErr: true},
		{name: "server error", body: `{}`, status: http.StatusInternalServerError, want: "0.181.2", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body, status = tt.body, http.StatusOK
			if tt.status != 0 {
				status = tt.status
			}
			if errRefresh := refreshVersion(context.Background(), nil); (errRefresh != nil) != tt.wantErr {
				t.Fatalf("error = %v, want error %t", errRefresh, tt.wantErr)
			}
			if got := LatestVersion(); got != tt.want {
				t.Fatalf("version = %q, want %q", got, tt.want)
			}
		})
	}

	before := requests
	locked := &config.Config{CodexHeaderDefaults: config.CodexHeaderDefaults{UserAgent: "locked/1.2.3"}}
	if errRefresh := refreshVersion(context.Background(), locked); errRefresh != nil || requests != before {
		t.Fatalf("a pinned User-Agent still polled releases: %v", errRefresh)
	}
	invalid := &config.Config{SDKConfig: config.SDKConfig{ProxyURL: "bad-scheme://proxy"}}
	errRefresh := refreshVersion(context.Background(), invalid)
	if _, ok := errors.AsType[*proxyutil.ConfigError](errRefresh); !ok || requests != before {
		t.Fatalf("invalid proxy error = %v, requests = %d", errRefresh, requests-before)
	}
}
