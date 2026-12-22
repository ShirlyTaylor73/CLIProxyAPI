package helps

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func codexPoolConfig(maxIdle *int, idle string) *config.Config {
	enabled := true
	cfg := &config.Config{}
	cfg.Codex.ConnectionPool = config.CodexConnectionPoolConfig{Enabled: &enabled, IdleConnTimeout: idle, MaxIdleConnsPerHost: maxIdle}
	return cfg
}

func TestResolveCodexPoolSettings(t *testing.T) {
	number := func(n int) *int { return &n }
	disabled := codexPoolConfig(nil, "")
	*disabled.Codex.ConnectionPool.Enabled = false
	for _, tt := range []struct {
		name string
		cfg  *config.Config
		want CodexPoolSettings
	}{
		{"nil config", nil, CodexPoolSettings{}},
		{"unset", &config.Config{}, CodexPoolSettings{}},
		{"disabled", disabled, CodexPoolSettings{}},
		{"defaults", codexPoolConfig(nil, ""), CodexPoolSettings{true, 90 * time.Second, 2}},
		{"explicit", codexPoolConfig(number(5), "30s"), CodexPoolSettings{true, 30 * time.Second, 5}},
		{"capped", codexPoolConfig(number(5000), "2h"), CodexPoolSettings{true, 600 * time.Second, 100}},
		{"cookies only", codexPoolConfig(number(0), ""), CodexPoolSettings{true, 90 * time.Second, 0}},
		{"no idle time", codexPoolConfig(number(3), "0s"), CodexPoolSettings{true, 90 * time.Second, 0}},
		{"invalid duration", codexPoolConfig(nil, "soon"), CodexPoolSettings{true, 90 * time.Second, 2}},
	} {
		if got := ResolveCodexPoolSettings(tt.cfg); got != tt.want {
			t.Errorf("%s: settings = %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

type codexRoundTripFunc func(*http.Request) (*http.Response, error)

func (f codexRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestCodexCookiesStayWithAccountAndProxy(t *testing.T) {
	// The upstream answers every request with a cookie that names the caller.
	send := func(cfg *config.Config, authID, account string) string {
		t.Helper()
		var received string
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(codexRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			received = req.Header.Get("Cookie")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Set-Cookie": {"__oailb=" + account + "; Path=/"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		})))
		auth := &cliproxyauth.Auth{ID: authID, Provider: "codex"}
		req, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, "https://chatgpt.com/backend-api/codex/models", nil)
		if errRequest != nil {
			t.Fatal(errRequest)
		}
		resp, errDo := NewUtlsHTTPClient(ctx, cfg, auth, 0).Do(req)
		if errDo != nil {
			t.Fatal(errDo)
		}
		if errClose := resp.Body.Close(); errClose != nil {
			t.Fatal(errClose)
		}
		if len(req.Header) != 0 {
			t.Errorf("the caller's request was changed: %v", req.Header)
		}
		return received
	}
	t.Cleanup(func() {
		CloseCodexAuthConnections("cookie-a")
		CloseCodexAuthConnections("cookie-b")
	})

	cfg := codexPoolConfig(nil, "")
	if got := send(cfg, "cookie-a", "a"); got != "" {
		t.Errorf("first request of account a sent %q", got)
	}
	if got := send(cfg, "cookie-b", "b"); got != "" {
		t.Errorf("first request of account b sent %q", got)
	}
	if got := send(cfg, "cookie-a", "a"); got != "__oailb=a" {
		t.Errorf("second request of account a sent %q", got)
	}
	if got := send(&config.Config{}, "cookie-a", "a"); got != "" {
		t.Errorf("a disabled pool sent %q", got)
	}

	proxied := func(proxyURL string) http.Header {
		header := http.Header{}
		req, _ := http.NewRequest(http.MethodGet, "https://chatgpt.com/", nil)
		CodexCookies(context.Background(), cfg, &cliproxyauth.Auth{ID: "cookie-a", ProxyURL: proxyURL}).Attach(req.URL, header)
		return header
	}
	if got := proxied(""); got.Get("Cookie") != "__oailb=a" {
		t.Errorf("same exit received %v", got)
	}
	if got := proxied("socks5://user:pass@127.0.0.1:1080"); len(got) != 0 {
		t.Errorf("another proxy received %v", got)
	}
	CloseCodexAuthConnections("cookie-a")
	if got := proxied(""); len(got) != 0 {
		t.Errorf("a removed account kept %v", got)
	}
	if CodexCookies(context.Background(), cfg, &cliproxyauth.Auth{}) != nil || CodexCookies(context.Background(), cfg, nil) != nil {
		t.Error("an unidentified account received a store")
	}
}
