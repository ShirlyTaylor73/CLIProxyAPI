package executor

import (
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexidentity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// Every Realtime entry point prepares its request with PrepareRequest.
func TestCodexPrepareRequestForRealtime(t *testing.T) {
	const desktop = "Codex Desktop/0.179.0 (Mac OS 26.0; arm64)"
	for name, target := range map[string]string{
		"call":     "https://chatgpt.com/backend-api/codex/realtime/calls?intent=quicksilver",
		"sideband": "https://api.openai.com/v1/live/rtc_1",
		"direct":   "https://api.openai.com/v1/realtime?model=gpt-realtime",
		"hangup":   "https://api.openai.com/v1/realtime/calls/rtc_1/hangup",
	} {
		t.Run(name, func(t *testing.T) {
			prepare := func(userAgent, originator string, siwc bool) http.Header {
				t.Helper()
				request, errRequest := http.NewRequestWithContext(codexDownstreamContext(t, "key"), http.MethodPost, target, nil)
				if errRequest != nil {
					t.Fatal(errRequest)
				}
				request.Header = http.Header{
					"X-Session-Id":          {codexTestSessionID},
					"Session-Id":            {codexTestSessionID},
					"Thread-Id":             {codexTestSessionID},
					"Voice-Session-Id":      {"voice-1"},
					"X-Codex-Turn-Metadata": {`{"thread_id":"` + codexTestSessionID + `"}`},
				}
				if userAgent != "" {
					request.Header.Set("User-Agent", userAgent)
					request.Header.Set("Originator", originator)
				}
				auth := codexOAuthTestAuth("")
				if siwc {
					auth.Metadata["use_siwc"] = true
					auth.Metadata["siwc"] = map[string]any{"access_token": "siwc-token"}
				}
				executor := NewCodexExecutor(&config.Config{})
				// The auth manager prepares a request when it is built and when it is sent.
				for range 2 {
					if errPrepare := executor.PrepareRequest(request, auth); errPrepare != nil {
						t.Fatal(errPrepare)
					}
				}
				return request.Header
			}

			identity := codexidentity.Default(nil)
			for _, tt := range []struct{ name, userAgent, originator, wantUserAgent, wantOriginator string }{
				{"no identity", "", "", identity.UserAgent, identity.Originator},
				{"other client", "python-requests/2.32", "", identity.UserAgent, identity.Originator},
				{"official client", desktop, "Codex Desktop", desktop, "Codex Desktop"},
			} {
				headers := prepare(tt.userAgent, tt.originator, false)
				if got := headers.Get("User-Agent"); got != tt.wantUserAgent {
					t.Errorf("%s: User-Agent = %q, want %q", tt.name, got, tt.wantUserAgent)
				}
				if got := headers.Get("Originator"); got != tt.wantOriginator {
					t.Errorf("%s: Originator = %q, want %q", tt.name, got, tt.wantOriginator)
				}
				sessionID := headers.Get("Session-Id")
				if sessionID == "" || sessionID == codexTestSessionID {
					t.Errorf("%s: Session-Id = %q", tt.name, sessionID)
				}
				for _, header := range []string{"X-Session-Id", "Thread-Id"} {
					if got := headers.Get(header); got != sessionID {
						t.Errorf("%s: %s = %q, want %q", tt.name, header, got, sessionID)
					}
				}
				if got := ojson.Get(headers.Get("X-Codex-Turn-Metadata"), "thread_id").String(); got != sessionID {
					t.Errorf("%s: metadata thread_id = %q, want %q", tt.name, got, sessionID)
				}
				if got := headers.Get("Voice-Session-Id"); got != "voice-1" {
					t.Errorf("%s: Voice-Session-Id = %q", tt.name, got)
				}
			}

			siwc := prepare("", "", true)
			if got, want := siwc.Get("User-Agent"), codexSIWCUserAgent(nil); got != want {
				t.Errorf("SIWC User-Agent = %q, want %q", got, want)
			}
			if got := siwc.Get("Session-Id"); got != codexTestSessionID {
				t.Errorf("SIWC Session-Id = %q, want the client's", got)
			}
		})
	}
}
