package helps

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

// codexSocketPoolCapacity bounds the idle WebSockets of the whole process.
const codexSocketPoolCapacity = 256

// CodexIdleSocket is an upstream WebSocket between two requests.
type CodexIdleSocket interface {
	// Alive reports whether the socket can still carry a request.
	Alive() bool
	// CloseIdle closes the socket. It must not call back into the pool.
	CloseIdle(reason string)
}

// CodexSocketKey names the requests that may use one WebSocket after another: those of
// one client session on one account and proxy, sent with the same credential and the
// same identity headers. The zero value is not poolable.
type CodexSocketKey struct {
	publisher uint64
	account   string
	owner     string
	target    string
	proxy     string
	handshake string
	idle      time.Duration
}

// codexPerRequestHeaders change with every request of a session. The official client
// also leaves them out when it decides whether to keep its connection.
var codexPerRequestHeaders = []string{
	"cookie", "x-client-request-id", "x-codex-turn-metadata", "x-codex-turn-state", "x-codex-window-id",
}

// NewCodexSocketKey returns the pool key of a request, or false when its connection must
// not be kept: pooling is off, the account is not a ChatGPT login, or the client did not
// name its session.
func NewCodexSocketKey(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, target, session string, headers http.Header) (CodexSocketKey, bool) {
	settings := ResolveCodexPoolSettings(cfg)
	account := proxyPoolIdentity(auth)
	session = strings.TrimSpace(session)
	if settings.MaxIdle <= 0 || account == "" || session == "" || auth.AuthKind() == cliproxyauth.AuthKindAPIKey {
		return CodexSocketKey{}, false
	}
	setting, errParse := proxyutil.Parse(effectiveProxyURL(ctx, cfg, auth))
	if errParse != nil {
		return CodexSocketKey{}, false
	}
	key := CodexSocketKey{
		publisher: cfg.ProxyPoolPublisher,
		account:   account,
		owner:     codexConnectionOwner(auth),
		target:    target,
		handshake: codexHandshakeDigest(session, headers),
		idle:      settings.IdleTimeout,
	}
	key.proxy, _ = proxyPoolCacheTarget(setting)
	codexSockets.claim(key)
	return key, true
}

func codexHandshakeDigest(session string, headers http.Header) string {
	lines := make([]string, 0, len(headers))
	for name, values := range headers {
		if name = strings.ToLower(name); !slices.Contains(codexPerRequestHeaders, name) {
			lines = append(lines, name+"\x00"+strings.Join(values, "\x00"))
		}
	}
	slices.Sort(lines)
	digest := sha256.Sum256([]byte(session + "\x01" + strings.Join(lines, "\x01")))
	return hex.EncodeToString(digest[:])
}

// codexConnectionOwner identifies the state of an account that connections depend on.
// It changes when the credential or the account's own proxy does.
func codexConnectionOwner(auth *cliproxyauth.Auth) string {
	parts := []string{strings.TrimSpace(auth.ProxyURL), AuthMetadataRefreshToken(auth.Metadata), AuthMetadataAccessToken(auth.Metadata)}
	if siwc, ok := auth.Metadata["siwc"].(map[string]any); ok {
		parts = append(parts, authMetadataFirstString(siwc, proxyPoolRefreshTokenKeys...), authMetadataFirstString(siwc, proxyPoolAccessTokenKeys...))
	}
	return proxyPoolSecretScope("", strings.Join(parts, "\x00"))
}

type codexSocketEntry struct {
	key    CodexSocketKey
	socket CodexIdleSocket
	timer  interface{ Stop() bool }
}

// codexSocketPool keeps at most one idle socket per key. Taking a socket removes it, so
// a socket never serves two requests at a time.
type codexSocketPool struct {
	mu       sync.Mutex
	capacity int
	// order keeps the most recently returned socket at the front.
	order *list.List
	items map[CodexSocketKey]*list.Element
	// owners is the latest known state of each account. A socket that was opened for an
	// older state, or for an account that was removed meanwhile, is not taken back.
	owners map[string]string
	after  func(time.Duration, func()) interface{ Stop() bool }
}

func newCodexSocketPool(capacity int) *codexSocketPool {
	return &codexSocketPool{
		capacity: capacity,
		order:    list.New(),
		items:    make(map[CodexSocketKey]*list.Element),
		owners:   make(map[string]string),
		after:    func(d time.Duration, f func()) interface{ Stop() bool } { return time.AfterFunc(d, f) },
	}
}

var codexSockets = newCodexSocketPool(codexSocketPoolCapacity)

// TakeCodexSocket removes and returns the idle socket for key, or nil.
func TakeCodexSocket(key CodexSocketKey) CodexIdleSocket { return codexSockets.take(key) }

// PutCodexSocket keeps socket for the next request with key. It returns false, and leaves
// the socket to the caller, when cfg or the account state behind key is outdated.
func PutCodexSocket(cfg *config.Config, key CodexSocketKey, socket CodexIdleSocket) bool {
	if cfg == nil || key == (CodexSocketKey{}) || socket == nil {
		return false
	}
	// The lock keeps a configuration reload from purging the pool in between.
	proxyPoolFence.RLock()
	defer proxyPoolFence.RUnlock()
	if cfg.ProxyPoolGeneration != 0 && cfg.ProxyPoolGeneration != proxyPoolFence.current[cfg.ProxyPoolPublisher] {
		return false
	}
	return codexSockets.put(key, socket)
}

func (p *codexSocketPool) claim(key CodexSocketKey) {
	p.mu.Lock()
	p.owners[key.account] = key.owner
	p.mu.Unlock()
}

func (p *codexSocketPool) take(key CodexSocketKey) CodexIdleSocket {
	p.mu.Lock()
	element := p.items[key]
	var socket CodexIdleSocket
	if element != nil {
		socket = p.removeLocked(element)
	}
	p.mu.Unlock()
	if socket != nil && !socket.Alive() {
		socket.CloseIdle("idle_closed")
		return nil
	}
	return socket
}

func (p *codexSocketPool) put(key CodexSocketKey, socket CodexIdleSocket) bool {
	p.mu.Lock()
	if p.owners[key.account] != key.owner {
		p.mu.Unlock()
		return false
	}
	var surplus []CodexIdleSocket
	if previous := p.items[key]; previous != nil {
		surplus = append(surplus, p.removeLocked(previous))
	}
	entry := &codexSocketEntry{key: key, socket: socket}
	element := p.order.PushFront(entry)
	p.items[key] = element
	entry.timer = p.after(key.idle, func() { p.expire(element) })
	for p.order.Len() > p.capacity {
		surplus = append(surplus, p.removeLocked(p.order.Back()))
	}
	p.mu.Unlock()
	for _, old := range surplus {
		old.CloseIdle("pool_surplus")
	}
	return true
}

func (p *codexSocketPool) expire(element *list.Element) {
	p.mu.Lock()
	entry := element.Value.(*codexSocketEntry)
	if p.items[entry.key] != element {
		p.mu.Unlock()
		return
	}
	socket := p.removeLocked(element)
	p.mu.Unlock()
	socket.CloseIdle("idle_timeout")
}

func (p *codexSocketPool) removeLocked(element *list.Element) CodexIdleSocket {
	entry := p.order.Remove(element).(*codexSocketEntry)
	delete(p.items, entry.key)
	entry.timer.Stop()
	return entry.socket
}

func (p *codexSocketPool) closeMatching(reason string, match func(CodexSocketKey) bool) {
	p.mu.Lock()
	var matched []CodexIdleSocket
	for key, element := range p.items {
		if match(key) {
			matched = append(matched, p.removeLocked(element))
		}
	}
	p.mu.Unlock()
	for _, socket := range matched {
		socket.CloseIdle(reason)
	}
}

// setOwner records the state of an account and closes its sockets from any other state.
// An empty owner means the account must not use connections any more.
func (p *codexSocketPool) setOwner(account, owner string) {
	p.mu.Lock()
	if _, known := p.owners[account]; known {
		if owner == "" {
			delete(p.owners, account)
		} else {
			p.owners[account] = owner
		}
	}
	p.mu.Unlock()
	p.closeMatching("credential_changed", func(key CodexSocketKey) bool { return key.account == account && key.owner != owner })
}

func (p *codexSocketPool) closePublisher(publisher uint64) {
	p.closeMatching("config_changed", func(key CodexSocketKey) bool { return key.publisher == publisher })
}
