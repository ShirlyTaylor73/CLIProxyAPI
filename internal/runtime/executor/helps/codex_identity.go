package helps

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexidentity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// ResolveCodexIdentity returns the client identity for a ChatGPT account request made
// with auth on behalf of a client that sent clientHeaders. ok is false when the
// configuration asks for the client's own identity.
func ResolveCodexIdentity(cfg *config.Config, auth *cliproxyauth.Auth, clientHeaders http.Header) (codexidentity.Identity, bool) {
	disabled := cfg != nil && cfg.Codex.DisableCodexCloaking
	if auth != nil {
		if parsed, errParse := strconv.ParseBool(strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeCodexDisableCloaking])); errParse == nil {
			disabled = parsed
		}
	}
	return codexidentity.Resolve(cfg, disabled, clientHeaders)
}

// ApplyCodexIdentityToRequest sets the identity headers of an outgoing request made on
// behalf of a client that sent clientHeaders. API-key requests and hosts other than the
// OpenAI account endpoints are not changed.
func ApplyCodexIdentityToRequest(req *http.Request, cfg *config.Config, auth *cliproxyauth.Auth, clientHeaders http.Header) {
	if req == nil || auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") || auth.AuthKind() == cliproxyauth.AuthKindAPIKey {
		return
	}
	endpoint := codexidentity.EndpointForURL(req.URL)
	if endpoint == codexidentity.EndpointOther {
		return
	}
	if identity, ok := ResolveCodexIdentity(cfg, auth, clientHeaders); ok {
		identity.Apply(req.Header, endpoint)
	}
	if endpoint == codexidentity.EndpointCodex || endpoint == codexidentity.EndpointRealtime {
		NewCodexRequestRewrite(req.Context(), cfg, auth, clientHeaders, false).Headers(req.Header, "")
	}
}
