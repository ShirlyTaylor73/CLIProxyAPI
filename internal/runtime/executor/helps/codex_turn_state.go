package helps

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	codexTurnStateKey        = "x-codex-turn-state"
	codexTurnStateMaxEntries = 4096
	codexTurnStateDefaultTTL = time.Hour
)

// codexTurnStates remembers which account issued each turn state. A turn state routes
// the rest of a turn to one upstream worker, so it is only valid for that account.
var codexTurnStates = newCodexTurnStateTable(time.Now)

type codexTurnStateEntry struct {
	key       [sha256.Size]byte
	authID    string
	expiresAt time.Time
}

// codexTurnStateTable is bounded and keeps only hashes of the values.
type codexTurnStateTable struct {
	mu      sync.Mutex
	now     func() time.Time
	order   *list.List // least recently issued first
	entries map[[sha256.Size]byte]*list.Element
}

func newCodexTurnStateTable(now func() time.Time) *codexTurnStateTable {
	return &codexTurnStateTable{now: now, order: list.New(), entries: make(map[[sha256.Size]byte]*list.Element)}
}

// codexTurnStateHash scopes a state to the downstream API key that received it.
func codexTurnStateHash(apiKey, state string) [sha256.Size]byte {
	scope := sha256.Sum256([]byte(apiKey))
	return sha256.Sum256(append(scope[:], state...))
}

func (t *codexTurnStateTable) record(apiKey, authID, state string, ttl time.Duration) {
	state = strings.TrimSpace(state)
	if state == "" || authID == "" {
		return
	}
	key := codexTurnStateHash(apiKey, state)
	t.mu.Lock()
	defer t.mu.Unlock()
	expiresAt := t.now().Add(ttl)
	if element, ok := t.entries[key]; ok {
		entry := element.Value.(*codexTurnStateEntry)
		entry.authID, entry.expiresAt = authID, expiresAt
		t.order.MoveToBack(element)
		return
	}
	for t.order.Len() >= codexTurnStateMaxEntries {
		t.remove(t.order.Front())
	}
	t.entries[key] = t.order.PushBack(&codexTurnStateEntry{key: key, authID: authID, expiresAt: expiresAt})
}

// owned reports whether authID issued state to apiKey and the entry is still valid.
func (t *codexTurnStateTable) owned(apiKey, authID, state string) bool {
	state = strings.TrimSpace(state)
	if state == "" || authID == "" {
		return false
	}
	key := codexTurnStateHash(apiKey, state)
	t.mu.Lock()
	defer t.mu.Unlock()
	element, ok := t.entries[key]
	if !ok {
		return false
	}
	entry := element.Value.(*codexTurnStateEntry)
	if !t.now().Before(entry.expiresAt) {
		t.remove(element)
		return false
	}
	return entry.authID == authID
}

func (t *codexTurnStateTable) remove(element *list.Element) {
	delete(t.entries, element.Value.(*codexTurnStateEntry).key)
	t.order.Remove(element)
}

// RecordCodexTurnState remembers the turn state in upstream response headers.
func RecordCodexTurnState(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, headers http.Header) {
	if state := headers.Get(codexTurnStateKey); state != "" && auth != nil {
		codexTurnStates.record(APIKeyFromContext(ctx), auth.ID, state, codexTurnStateTTL(cfg))
	}
}

// RecordCodexTurnStateEvent remembers the turn state in a codex.response.metadata
// event. payload is a WebSocket message or one SSE line.
func RecordCodexTurnStateEvent(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, payload []byte) {
	const eventType = "codex.response.metadata"
	if auth == nil || !bytes.Contains(payload, []byte(eventType)) {
		return
	}
	payload = bytes.TrimPrefix(payload, []byte("data:"))
	if ojson.GetBytes(payload, "type").String() != eventType {
		return
	}
	ojson.GetBytes(payload, "headers").ForEach(func(name, value ojson.Result) bool {
		if !strings.EqualFold(name.String(), codexTurnStateKey) {
			return true
		}
		if value.IsArray() {
			value = value.Get("0")
		}
		codexTurnStates.record(APIKeyFromContext(ctx), auth.ID, value.String(), codexTurnStateTTL(cfg))
		return false
	})
}

// codexTurnStateTTL follows the session affinity lifetime: past it, the next request
// of a session may use another account anyway.
func codexTurnStateTTL(cfg *config.Config) time.Duration {
	if cfg != nil {
		if ttl, errParse := time.ParseDuration(strings.TrimSpace(cfg.Routing.SessionAffinityTTL)); errParse == nil && ttl > 0 {
			return ttl
		}
	}
	return codexTurnStateDefaultTTL
}
