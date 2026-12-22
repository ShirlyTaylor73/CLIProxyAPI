package helps

import (
	"net/http"
	"testing"
	"time"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexWebsocketFailureKeepsAccountOnHTTP(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	previous := codexHTTPFallbacks.now
	codexHTTPFallbacks.now = func() time.Time { return now }
	t.Cleanup(func() { codexHTTPFallbacks.now = previous })

	handshake := func(status int, retryAfter string) *http.Response {
		resp := &http.Response{StatusCode: status, Header: http.Header{}}
		if retryAfter != "" {
			resp.Header.Set("Retry-After", retryAfter)
		}
		return resp
	}
	other := &cliproxyauth.Auth{ID: "fallback-other"}
	for _, tc := range []struct {
		name      string
		handshake *http.Response
		// cooldown is zero when the account must stay on HTTP.
		cooldown time.Duration
	}{
		{"lost connection", nil, 5 * time.Minute},
		{"bad gateway", handshake(http.StatusBadGateway, ""), 5 * time.Minute},
		{"short Retry-After", handshake(http.StatusServiceUnavailable, "30"), 5 * time.Minute},
		{"long Retry-After", handshake(http.StatusServiceUnavailable, "900"), 15 * time.Minute},
		{"excessive Retry-After", handshake(http.StatusServiceUnavailable, "99999999"), 24 * time.Hour},
		{"not offered", handshake(http.StatusUpgradeRequired, ""), 0},
	} {
		auth := &cliproxyauth.Auth{ID: "fallback-" + tc.name}
		t.Cleanup(func() { CloseCodexAuthConnections(auth.ID) })
		if CodexWebsocketUnavailable(auth) {
			t.Fatalf("%s: unavailable before any failure", tc.name)
		}
		RecordCodexWebsocketFailure(auth, tc.handshake)
		if !CodexWebsocketUnavailable(auth) || CodexWebsocketUnavailable(other) {
			t.Fatalf("%s: the failure must affect this account only", tc.name)
		}
		if tc.cooldown == 0 {
			now = now.Add(1000 * time.Hour)
			RecordCodexWebsocketFailure(auth, nil)
			now = now.Add(time.Hour)
			if !CodexWebsocketUnavailable(auth) {
				t.Errorf("%s: WebSockets came back", tc.name)
			}
			CloseCodexAuthConnections(auth.ID)
			if CodexWebsocketUnavailable(auth) {
				t.Errorf("%s: a removed account kept its state", tc.name)
			}
			continue
		}
		now = now.Add(tc.cooldown - time.Second)
		if !CodexWebsocketUnavailable(auth) {
			t.Errorf("%s: WebSockets came back too early", tc.name)
		}
		now = now.Add(time.Second)
		if CodexWebsocketUnavailable(auth) {
			t.Errorf("%s: WebSockets stayed unavailable", tc.name)
		}
	}
}
