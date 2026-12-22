package helps

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexidentity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	codexTurnMetadataKey    = "x-codex-turn-metadata"
	codexWebsocketTimingKey = "x-codex-ws-stream-request-start-ms"
	codexClientMetadataPath = "client_metadata"
)

// CodexRequestRewrite adapts the metadata a client supplied to one upstream attempt.
// It always starts from the client's values, so a retry on another account builds a
// new one. A nil rewrite changes nothing.
type CodexRequestRewrite struct {
	// identity is the zero value when the client's identity is kept.
	identity  codexidentity.Identity
	websocket bool
	authID    string
	apiKey    string
	ids       codexClientIDs
}

// NewCodexRequestRewrite prepares a rewrite for a ChatGPT account request.
func NewCodexRequestRewrite(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, clientHeaders http.Header, websocket bool) *CodexRequestRewrite {
	rewrite := &CodexRequestRewrite{websocket: websocket, apiKey: APIKeyFromContext(ctx)}
	if auth != nil {
		rewrite.authID = auth.ID
		if cfg == nil || cfg.Codex.ClientIDIsolationEnabled() {
			rewrite.ids = newCodexClientIDs(auth, rewrite.apiKey)
		}
	}
	if identity, ok := ResolveCodexIdentity(cfg, auth, clientHeaders); ok && identity.Rewritten {
		rewrite.identity = identity
	}
	return rewrite
}

// Body rewrites a request body or WebSocket control frame. It must run before user
// payload rules. model is the upstream model for frames that do not name one.
func (r *CodexRequestRewrite) Body(doc *ojson.Doc, model string) {
	if r == nil || doc == nil {
		return
	}
	if key := doc.Get("prompt_cache_key"); key.Type == ojson.String {
		SetStringIfDifferentDoc(doc, "prompt_cache_key", r.ids.named("prompt_cache_key", key.String()))
	}
	r.ids.inputItems(doc)
	if !doc.Get(codexClientMetadataPath).IsObject() {
		return
	}
	r.ids.fields(doc, codexClientMetadataPath)
	if !r.websocket {
		_ = doc.Delete(codexClientMetadataPath + "." + codexWebsocketTimingKey)
	}
	statePath := codexClientMetadataPath + "." + codexTurnStateKey
	if state := doc.Get(statePath); state.Exists() && !codexTurnStates.owned(r.apiKey, r.authID, state.String()) {
		_ = doc.Delete(statePath)
	}
	if r.identity.Originator != "" && doc.Get(codexClientMetadataPath+".originator").Exists() {
		SetStringIfDifferentDoc(doc, codexClientMetadataPath+".originator", r.identity.Originator)
	}
	path := codexClientMetadataPath + "." + codexTurnMetadataKey
	if metadata := doc.Get(path); metadata.Exists() {
		raw := metadata.Raw
		if metadata.Type == ojson.String {
			raw = metadata.String()
		}
		if bodyModel := doc.Get("model").String(); bodyModel != "" {
			model = bodyModel
		}
		if rewritten, ok := r.turnMetadata(raw, model); ok {
			_ = doc.Set(path, rewritten)
		} else {
			_ = doc.Delete(path)
		}
	}
}

// SearchBody rewrites an Alpha Search body, whose id is the client's session.
func (r *CodexRequestRewrite) SearchBody(body []byte) []byte {
	if r == nil || !r.ids.enabled {
		return body
	}
	doc := ojson.NewDoc(body)
	if id := doc.Get("id"); id.Type == ojson.String {
		SetStringIfDifferentDoc(doc, "id", r.ids.named("session_id", id.String()))
	}
	r.ids.inputItems(doc)
	return doc.Bytes()
}

// Headers rewrites the request headers. model is the final upstream model, or empty when
// the caller does not know it.
func (r *CodexRequestRewrite) Headers(headers http.Header, model string) {
	if r == nil || headers == nil {
		return
	}
	if !r.websocket {
		headers.Del(codexWebsocketTimingKey)
	}
	// An unknown state may belong to another account. Upstream then issues a new one.
	if !codexTurnStates.owned(r.apiKey, r.authID, headers.Get(codexTurnStateKey)) {
		headers.Del(codexTurnStateKey)
	}
	for name, values := range headers {
		for index, value := range values {
			values[index] = r.ids.named(name, value)
		}
	}
	if raw := headers.Get(codexTurnMetadataKey); raw != "" {
		if rewritten, ok := r.turnMetadata(raw, model); ok {
			headers.Set(codexTurnMetadataKey, rewritten)
		} else {
			headers.Del(codexTurnMetadataKey)
		}
	}
}

// turnMetadata returns raw adapted to this attempt as ASCII-only JSON. It edits the
// raw text, so unknown fields and large integers keep their exact form. ok is false
// when raw is not a JSON object.
func (r *CodexRequestRewrite) turnMetadata(raw, model string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if !ojson.Valid(raw) || !ojson.Parse(raw).IsObject() {
		return "", false
	}
	doc := ojson.NewDocString(raw)
	r.ids.fields(doc, "")
	if model = strings.TrimSpace(model); model != "" && doc.Get("model").Exists() {
		SetStringIfDifferentDoc(doc, "model", model)
	}
	if r.identity.Originator != "" && doc.Get("originator").Exists() {
		SetStringIfDifferentDoc(doc, "originator", r.identity.Originator)
	}
	if r.identity.IsCLI() {
		// Desktop clients name their type; the CLI does not.
		_ = doc.Delete("client_type")
	}
	if r.identity.IsLinux() {
		// The platform sandbox has a different name on each system.
		if sandbox := doc.Get("sandbox").String(); sandbox == "seatbelt" || strings.HasPrefix(sandbox, "windows_") {
			SetStringIfDifferentDoc(doc, "sandbox", "seccomp")
		}
	}
	return asciiJSON(doc.String()), true
}

// asciiJSON escapes non-ASCII characters, which are only valid inside JSON strings.
func asciiJSON(raw string) string {
	ascii := true
	for index := 0; index < len(raw); index++ {
		if raw[index] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		return raw
	}
	var out strings.Builder
	out.Grow(len(raw) + 16)
	escape := func(unit rune) {
		digits := strconv.FormatUint(uint64(unit), 16)
		out.WriteString(`\u`)
		out.WriteString("0000"[len(digits):])
		out.WriteString(digits)
	}
	for _, char := range raw {
		switch {
		case char < utf8.RuneSelf:
			out.WriteByte(byte(char))
		case char <= 0xFFFF:
			escape(char)
		default:
			high, low := utf16.EncodeRune(char)
			escape(high)
			escape(low)
		}
	}
	return out.String()
}
