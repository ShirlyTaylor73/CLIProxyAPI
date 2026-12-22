package cliproxy

import (
	"context"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// codexConnectionHook closes the idle upstream connections of a Codex account as soon as
// its credential, proxy, or enabled state changes.
type codexConnectionHook struct{ coreauth.NoopHook }

// NeedsOriginalRequestOnResult reports that the hook observes credential changes only.
func (codexConnectionHook) NeedsOriginalRequestOnResult() bool { return false }

// OnAuthUpdated implements coreauth.Hook.
func (codexConnectionHook) OnAuthUpdated(_ context.Context, auth *coreauth.Auth) {
	if auth != nil && strings.EqualFold(auth.Provider, "codex") {
		helps.SyncCodexAuthConnections(auth)
	}
}
