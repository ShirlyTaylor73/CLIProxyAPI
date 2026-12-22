package helps

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// codexWebsocketCooldown is how long the official client stays on HTTP after its
// WebSocket transport failed.
const codexWebsocketCooldown = 5 * time.Minute

// codexHTTPFallbacks remembers the accounts whose HTTP requests skip the WebSocket
// transport. A zero time has no end.
var codexHTTPFallbacks = struct {
	sync.Mutex
	until map[string]time.Time
	now   func() time.Time
}{until: make(map[string]time.Time), now: time.Now}

// RecordCodexWebsocketFailure keeps an account on HTTP after its WebSocket transport
// failed. handshake is the rejected upgrade, or nil when the connection was lost. An
// upstream that answers 426 does not offer WebSockets, so that has no end.
func RecordCodexWebsocketFailure(auth *cliproxyauth.Auth, handshake *http.Response) {
	account := proxyPoolIdentity(auth)
	if account == "" {
		return
	}
	cooldown := codexWebsocketCooldown
	if handshake != nil {
		if seconds, errParse := strconv.Atoi(strings.TrimSpace(handshake.Header.Get("Retry-After"))); errParse == nil {
			cooldown = max(cooldown, time.Duration(min(seconds, 24*60*60))*time.Second)
		}
	}
	codexHTTPFallbacks.Lock()
	defer codexHTTPFallbacks.Unlock()
	if current, known := codexHTTPFallbacks.until[account]; known && current.IsZero() {
		return
	}
	if handshake != nil && handshake.StatusCode == http.StatusUpgradeRequired {
		codexHTTPFallbacks.until[account] = time.Time{}
		return
	}
	codexHTTPFallbacks.until[account] = codexHTTPFallbacks.now().Add(cooldown)
}

// CodexWebsocketUnavailable reports whether the account's HTTP requests must stay on
// HTTP because of an earlier WebSocket failure.
func CodexWebsocketUnavailable(auth *cliproxyauth.Auth) bool {
	account := proxyPoolIdentity(auth)
	if account == "" {
		return false
	}
	codexHTTPFallbacks.Lock()
	defer codexHTTPFallbacks.Unlock()
	until, known := codexHTTPFallbacks.until[account]
	if !known {
		return false
	}
	if until.IsZero() || codexHTTPFallbacks.now().Before(until) {
		return true
	}
	delete(codexHTTPFallbacks.until, account)
	return false
}

func forgetCodexWebsocketFailure(account string) {
	codexHTTPFallbacks.Lock()
	delete(codexHTTPFallbacks.until, account)
	codexHTTPFallbacks.Unlock()
}
