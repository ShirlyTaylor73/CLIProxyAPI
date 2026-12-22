package helps

import (
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func codexTestJWT(t *testing.T, accountID, userID, issue string) string {
	t.Helper()
	raw, errMarshal := json.Marshal(map[string]any{"jti": issue, "https://api.openai.com/auth": map[string]any{"chatgpt_account_id": accountID, "chatgpt_user_id": userID}})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(raw) + ".sig"
}

func TestCodexClientIDsFollowTheAccount(t *testing.T) {
	t.Parallel()
	const original = "0199c0de-0000-7000-8000-000000000001"
	auth := func(id, account, user, issue string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{ID: id, Metadata: map[string]any{"account_id": account, "id_token": codexTestJWT(t, account, user, issue)}}
	}
	base := newCodexClientIDs(auth("a.json", "team", "alice", "1"), "key").derive(original)
	parsed, errParse := uuid.Parse(base)
	if errParse != nil || parsed.Version() != 4 || parsed.Variant() != uuid.RFC4122 || parsed.String() != base || base == original {
		t.Fatalf("derived ID = %q", base)
	}
	accessOnly := &cliproxyauth.Auth{ID: "c.json", Metadata: map[string]any{"access_token": codexTestJWT(t, "team", "alice", "3")}}
	for name, got := range map[string]string{
		"renamed and refreshed credential": newCodexClientIDs(auth("b.json", "team", "alice", "2"), "key").derive(original),
		"identity from the access token":   newCodexClientIDs(accessOnly, "key").derive(original),
	} {
		if got != base {
			t.Errorf("%s: ID changed to %q, want %q", name, got, base)
		}
	}
	noIdentity := func(id string) *cliproxyauth.Auth { return &cliproxyauth.Auth{ID: id} }
	seen := map[string]string{base: "base"}
	for name, got := range map[string]string{
		"team member":         newCodexClientIDs(auth("a.json", "team", "bob", "1"), "key").derive(original),
		"other workspace":     newCodexClientIDs(auth("a.json", "personal", "alice", "1"), "key").derive(original),
		"other API key":       newCodexClientIDs(auth("a.json", "team", "alice", "1"), "other").derive(original),
		"other original":      newCodexClientIDs(auth("a.json", "team", "alice", "1"), "key").derive(original + "x"),
		"no identity, auth 1": newCodexClientIDs(noIdentity("1"), "key").derive(original),
		"no identity, auth 2": newCodexClientIDs(noIdentity("2"), "key").derive(original),
	} {
		if previous, exists := seen[got]; exists {
			t.Errorf("%s and %s share the ID %q", name, previous, got)
		}
		seen[got] = name
	}
}

func TestCodexClientIDsFields(t *testing.T) {
	t.Parallel()
	ids := newCodexClientIDs(&cliproxyauth.Auth{ID: "a"}, "key")
	derived := ids.derive("root")
	if again := ids.derive(derived); again != derived {
		t.Errorf("a derived ID was derived again: %q -> %q", derived, again)
	}
	for _, name := range []string{"session_id", "Session-Id", "Thread-Id", "x-codex-installation-id", "X-Client-Request-Id", "x-codex-parent-thread-id", "forked_from_thread_id", "context_window_id", "root_turn_id", "parent_turn_id", "turn_id", "prompt_cache_key"} {
		if got := ids.named(name, "root"); got != derived {
			t.Errorf("%s = %q, want %q", name, got, derived)
		}
		if got := ids.named(name, ""); got != "" {
			t.Errorf("empty %s became %q", name, got)
		}
	}
	for _, name := range []string{"window_id", "X-Codex-Window-Id"} {
		if got := ids.named(name, "root:12"); got != derived+":12" {
			t.Errorf("%s = %q, want %q", name, got, derived+":12")
		}
	}
	for _, name := range []string{"parent_response_id", "x-codex-turn-state", "sequence", "originator", "request_kind", "X-Request-Id"} {
		if got := ids.named(name, "root"); got != "root" {
			t.Errorf("%s was changed to %q", name, got)
		}
	}
	if got := (codexClientIDs{}).named("session_id", "root"); got != "root" {
		t.Errorf("disabled isolation returned %q", got)
	}
}

func TestCodexClientIDsInputItems(t *testing.T) {
	t.Parallel()
	ids := newCodexClientIDs(&cliproxyauth.Auth{ID: "a"}, "key")
	turn := ids.derive("turn-1")
	const before = `{"model":"m","input":[{"type":"message","content":"internal_chat_message_metadata_passthrough","n":9007199254740993},{"type":"message","internal_chat_message_metadata_passthrough":{"turn_id":"turn-1","create_time":1.25},"id":"msg_1"},{"type":"function_call","internal_chat_message_metadata_passthrough":{"create_time":2}}],"store":false}`
	want := `{"model":"m","input":[{"type":"message","content":"internal_chat_message_metadata_passthrough","n":9007199254740993},{"type":"message","internal_chat_message_metadata_passthrough":{"turn_id":"` + turn + `","create_time":1.25},"id":"msg_1"},{"type":"function_call","internal_chat_message_metadata_passthrough":{"create_time":2}}],"store":false}`
	doc := ojson.NewDocString(before)
	ids.inputItems(doc)
	if got := doc.String(); got != want {
		t.Errorf("body = %s\nwant   %s", got, want)
	}
	for _, body := range []string{`{"input":"internal_chat_message_metadata_passthrough"}`, `{"input":[]}`, `{}`, `{"input":["internal_chat_message_metadata_passthrough"]}`} {
		doc = ojson.NewDocString(body)
		ids.inputItems(doc)
		if got := doc.String(); got != body {
			t.Errorf("body = %s, want %s", got, body)
		}
	}
}
