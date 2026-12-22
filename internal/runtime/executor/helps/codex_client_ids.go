package helps

import (
	"crypto/sha256"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	codexItemMetadataKey = "internal_chat_message_metadata_passthrough"
	codexItemTurnIDPath  = codexItemMetadataKey + ".turn_id"
)

// codexClientIDs derives the IDs that one account sees from the IDs a client sent.
// Equal inputs give equal outputs whatever field they are in, so a session, its
// threads, and its prompt cache key keep their relations. The zero value maps nothing.
type codexClientIDs struct {
	enabled bool
	scope   [sha256.Size]byte
}

func newCodexClientIDs(auth *cliproxyauth.Auth, apiKey string) codexClientIDs {
	key := sha256.Sum256([]byte(apiKey))
	seed := append([]byte("cli-proxy-api\x00codex\x00client-ids\x00"), key[:]...)
	return codexClientIDs{enabled: true, scope: sha256.Sum256(append(seed, codexAccountNamespace(auth)...))}
}

// codexAccountNamespace names the upstream account and user. Members of one team share
// an account ID, and a credential file can be renamed or signed in again.
func codexAccountNamespace(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	metadata := func(key string) string {
		value, _ := auth.Metadata[key].(string)
		return strings.TrimSpace(value)
	}
	account, user := metadata("account_id"), ""
	for _, key := range []string{"id_token", "access_token"} {
		claims, errParse := codexauth.ParseJWTToken(metadata(key))
		if errParse != nil {
			continue
		}
		if account == "" {
			account = strings.TrimSpace(claims.CodexAuthInfo.ChatgptAccountID)
		}
		for _, candidate := range []string{claims.CodexAuthInfo.ChatgptUserID, claims.CodexAuthInfo.UserID, claims.Sub} {
			if user == "" {
				user = strings.TrimSpace(candidate)
			}
		}
	}
	if user == "" {
		user = strings.ToLower(metadata("email"))
	}
	if user == "" {
		return "auth\x00" + auth.ID
	}
	return "user\x00" + account + "\x00" + user
}

// named derives the value of the field name, or returns value when it holds no client ID.
func (c codexClientIDs) named(name, value string) string {
	if !c.enabled {
		return value
	}
	name = strings.ReplaceAll(strings.ToLower(name), "-", "_")
	name = strings.TrimPrefix(name, "ws_request_header_")
	name = strings.TrimPrefix(strings.TrimPrefix(name, "x_"), "codex_")
	switch name {
	case "installation_id", "session_id", "conversation_id", "thread_id", "turn_id",
		"context_window_id", "root_turn_id", "parent_turn_id", "parent_thread_id",
		"forked_from_thread_id", "client_request_id", "prompt_cache_key":
		return c.derive(value)
	case "window_id":
		// "<thread ID>:<number>"
		if index := strings.LastIndexByte(value, ':'); index >= 0 {
			return c.derive(value[:index]) + value[index:]
		}
		return c.derive(value)
	}
	return value
}

// derive returns a UUIDv4 for value. The second half of the UUID authenticates the
// first, so a derived ID that comes back is recognized and not derived again.
func (c codexClientIDs) derive(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return value
	}
	if parsed, errParse := uuid.Parse(value); errParse == nil && c.complete(parsed) == value {
		return value
	}
	digest := sha256.Sum256(append(c.scope[:], value...))
	return c.complete(uuid.UUID(digest[:16]))
}

// complete keeps the first half of id and computes the second.
func (c codexClientIDs) complete(id uuid.UUID) string {
	id[6] = (id[6] & 0x0f) | 0x40
	seed := append(c.scope[:], "\x00tail\x00"...)
	digest := sha256.Sum256(append(seed, id[:8]...))
	copy(digest[8:16], digest[:8])
	copy(digest[:8], id[:8])
	return uuidV4FromDigest(digest)
}

// fields derives the client IDs among the members of the object at path.
func (c codexClientIDs) fields(doc *ojson.Doc, path string) {
	if !c.enabled {
		return
	}
	object, prefix := doc.Get("@this"), ""
	if path != "" {
		object, prefix = doc.Get(path), path+"."
	}
	derived := make(map[string]string)
	object.ForEach(func(name, value ojson.Result) bool {
		if value.Type == ojson.String {
			if id := c.named(name.String(), value.String()); id != value.String() {
				derived[strings.Clone(name.String())] = id
			}
		}
		return true
	})
	for name, id := range derived {
		_ = doc.Set(prefix+name, id)
	}
}

// inputItems derives the turn IDs that official clients attach to input items.
func (c codexClientIDs) inputItems(doc *ojson.Doc) {
	if !c.enabled {
		return
	}
	input := doc.Get("input")
	if !input.IsArray() || !strings.Contains(input.Raw, codexItemMetadataKey) {
		return
	}
	var out strings.Builder
	derived := make(map[string]string)
	changed := false
	input.ForEach(func(_, item ojson.Result) bool {
		if out.Len() == 0 {
			out.Grow(len(input.Raw))
			out.WriteByte('[')
		} else {
			out.WriteByte(',')
		}
		if turnID := item.Get(codexItemTurnIDPath); turnID.Type == ojson.String && turnID.String() != "" {
			id, ok := derived[turnID.String()]
			if !ok {
				id = c.derive(turnID.String())
				derived[turnID.String()] = id
			}
			itemDoc := ojson.NewDocString(item.Raw)
			if errSet := itemDoc.Set(codexItemTurnIDPath, id); errSet == nil {
				out.WriteString(itemDoc.String())
				changed = true
				return true
			}
		}
		out.WriteString(item.Raw)
		return true
	})
	if changed {
		out.WriteByte(']')
		_ = doc.SetRaw("input", out.String())
	}
}
