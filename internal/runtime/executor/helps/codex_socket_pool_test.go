package helps

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type fakeCodexSocket struct {
	dead   bool
	reason string
}

func (s *fakeCodexSocket) Alive() bool             { return !s.dead }
func (s *fakeCodexSocket) CloseIdle(reason string) { s.reason = reason }

type fakeCodexTimer struct {
	after   time.Duration
	fire    func()
	stopped bool
}

func (t *fakeCodexTimer) Stop() bool { t.stopped = true; return true }

func newFakeCodexSocketPool(capacity int) (*codexSocketPool, *[]*fakeCodexTimer) {
	pool := newCodexSocketPool(capacity)
	timers := &[]*fakeCodexTimer{}
	pool.after = func(d time.Duration, fire func()) interface{ Stop() bool } {
		timer := &fakeCodexTimer{after: d, fire: fire}
		*timers = append(*timers, timer)
		return timer
	}
	return pool, timers
}

func fakeCodexSocketKey(pool *codexSocketPool, session string) CodexSocketKey {
	key := CodexSocketKey{publisher: 1, account: "account", owner: "owner", handshake: session, idle: time.Minute}
	pool.claim(key)
	return key
}

func TestCodexSocketPoolHandsOutEachSocketOnce(t *testing.T) {
	pool, timers := newFakeCodexSocketPool(8)
	key := fakeCodexSocketKey(pool, "a")
	first, second := &fakeCodexSocket{}, &fakeCodexSocket{}
	if !pool.put(key, first) || !pool.put(key, second) {
		t.Fatal("the pool refused a socket")
	}
	if first.reason != "pool_surplus" {
		t.Errorf("the replaced socket closed with %q", first.reason)
	}
	if got := pool.take(key); got != CodexIdleSocket(second) {
		t.Fatalf("take = %v, want the latest socket", got)
	}
	if got := pool.take(key); got != nil {
		t.Fatalf("a socket was handed out twice: %v", got)
	}
	// A timer that lost the race against take must not close the socket in use.
	for _, timer := range *timers {
		if !timer.stopped {
			t.Error("a timer kept running")
		}
		timer.fire()
	}
	if second.reason != "" {
		t.Errorf("the socket in use closed with %q", second.reason)
	}
}

func TestCodexSocketPoolClosesUnusedSockets(t *testing.T) {
	pool, timers := newFakeCodexSocketPool(2)
	expired := &fakeCodexSocket{}
	key := fakeCodexSocketKey(pool, "expired")
	pool.put(key, expired)
	if got := (*timers)[0].after; got != time.Minute {
		t.Errorf("idle time = %s", got)
	}
	(*timers)[0].fire()
	if expired.reason != "idle_timeout" || pool.take(key) != nil {
		t.Errorf("the expired socket closed with %q", expired.reason)
	}

	dead := &fakeCodexSocket{dead: true}
	pool.put(key, dead)
	if got := pool.take(key); got != nil || dead.reason != "idle_closed" {
		t.Errorf("take = %v, dead socket closed with %q", got, dead.reason)
	}

	sockets := []*fakeCodexSocket{{}, {}, {}}
	for i, socket := range sockets {
		pool.put(fakeCodexSocketKey(pool, strconv.Itoa(i)), socket)
	}
	if sockets[0].reason != "pool_surplus" || sockets[1].reason != "" || sockets[2].reason != "" {
		t.Errorf("a full pool closed %q, %q, %q", sockets[0].reason, sockets[1].reason, sockets[2].reason)
	}
}

func TestCodexSocketPoolFollowsAccountState(t *testing.T) {
	pool, _ := newFakeCodexSocketPool(8)
	key := fakeCodexSocketKey(pool, "a")
	idle, busy := &fakeCodexSocket{}, &fakeCodexSocket{}
	pool.put(key, idle)

	pool.setOwner("account", "owner")
	if idle.reason != "" {
		t.Fatalf("an unchanged account closed its socket with %q", idle.reason)
	}
	pool.setOwner("account", "renewed")
	if idle.reason != "credential_changed" {
		t.Errorf("a changed account closed its socket with %q", idle.reason)
	}
	if pool.put(key, busy) {
		t.Error("the pool took back a socket of the earlier credential")
	}

	renewed := key
	renewed.owner = "renewed"
	if !pool.put(renewed, busy) {
		t.Fatal("the pool refused a socket of the current credential")
	}
	pool.setOwner("account", "")
	if busy.reason != "credential_changed" || pool.put(renewed, idle) {
		t.Errorf("a removed account closed its socket with %q", busy.reason)
	}

	other := CodexSocketKey{publisher: 2, account: "other", owner: "owner"}
	pool.claim(other)
	kept := &fakeCodexSocket{}
	closed := &fakeCodexSocket{}
	pool.put(other, kept)
	pool.put(fakeCodexSocketKey(pool, "a"), closed)
	pool.closePublisher(1)
	if closed.reason != "config_changed" || kept.reason != "" {
		t.Errorf("a reload closed %q and, of another runtime, %q", closed.reason, kept.reason)
	}
}

func TestCodexSocketKeyTellsConnectionsApart(t *testing.T) {
	auth := func() *cliproxyauth.Auth {
		return &cliproxyauth.Auth{ID: "socket-key", Provider: "codex", Metadata: map[string]any{"access_token": "token", "refresh_token": "refresh"}}
	}
	t.Cleanup(func() { CloseCodexAuthConnections("socket-key") })
	cfg := codexPoolConfig(nil, "")
	headers := http.Header{"User-Agent": {"codex"}, "X-Codex-Turn-Metadata": {"{}"}}
	keyOf := func(cfg *config.Config, auth *cliproxyauth.Auth, target, session string, headers http.Header) (CodexSocketKey, bool) {
		return NewCodexSocketKey(context.Background(), cfg, auth, target, session, headers)
	}
	base, ok := keyOf(cfg, auth(), "wss://chatgpt.com/a", "session", headers)
	if !ok {
		t.Fatal("no key for a ChatGPT login")
	}

	nextTurn := headers.Clone()
	nextTurn.Set("X-Codex-Turn-Metadata", `{"turn_id":"2"}`)
	nextTurn.Set("X-Client-Request-Id", "2")
	if got, _ := keyOf(cfg, auth(), "wss://chatgpt.com/a", "session", nextTurn); got != base {
		t.Error("the next turn of a session received another key")
	}

	renewed, proxied := auth(), auth()
	renewed.Metadata["access_token"] = "renewed"
	proxied.ProxyURL = "socks5://127.0.0.1:1080"
	otherAgent := http.Header{"User-Agent": {"other"}}
	seen := []CodexSocketKey{base}
	for _, tc := range []struct {
		name            string
		auth            *cliproxyauth.Auth
		target, session string
		headers         http.Header
	}{
		{"credential", renewed, "wss://chatgpt.com/a", "session", headers},
		{"proxy", proxied, "wss://chatgpt.com/a", "session", headers},
		{"target", auth(), "wss://chatgpt.com/b", "session", headers},
		{"session", auth(), "wss://chatgpt.com/a", "other", headers},
		{"identity", auth(), "wss://chatgpt.com/a", "session", otherAgent},
	} {
		got, okKey := keyOf(cfg, tc.auth, tc.target, tc.session, tc.headers)
		if !okKey || slices.Contains(seen, got) {
			t.Errorf("another %s: key = %+v, %t", tc.name, got, okKey)
		}
		seen = append(seen, got)
	}

	none := 0
	apiKey := &cliproxyauth.Auth{ID: "socket-key", Provider: "codex", Attributes: map[string]string{"api_key": "key"}}
	for name, call := range map[string]func() (CodexSocketKey, bool){
		"pool off": func() (CodexSocketKey, bool) { return keyOf(&config.Config{}, auth(), "wss://a", "session", headers) },
		"cookies only": func() (CodexSocketKey, bool) {
			return keyOf(codexPoolConfig(&none, ""), auth(), "wss://a", "session", headers)
		},
		"API key":    func() (CodexSocketKey, bool) { return keyOf(cfg, apiKey, "wss://a", "session", headers) },
		"no account": func() (CodexSocketKey, bool) { return keyOf(cfg, &cliproxyauth.Auth{}, "wss://a", "session", headers) },
		"no session": func() (CodexSocketKey, bool) { return keyOf(cfg, auth(), "wss://a", " ", headers) },
	} {
		if key, okKey := call(); okKey || key != (CodexSocketKey{}) {
			t.Errorf("%s: key = %+v, %t", name, key, okKey)
		}
	}
}
