package cliproxy

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type codexConnectionTestSocket struct{ closed chan string }

func (codexConnectionTestSocket) Alive() bool               { return true }
func (s codexConnectionTestSocket) CloseIdle(reason string) { s.closed <- reason }

func TestCodexConnectionHookClosesIdleSocketsOfChangedAccount(t *testing.T) {
	enabled := true
	cfg := &config.Config{}
	cfg.Codex.ConnectionPool.Enabled = &enabled
	manager := coreauth.NewManager(nil, nil, nil)
	t.Cleanup(manager.AddHook(codexConnectionHook{}))
	t.Cleanup(func() { helps.CloseCodexAuthConnections("hook-account") })

	auth := &coreauth.Auth{ID: "hook-account", Provider: "codex", Metadata: map[string]any{"access_token": "first"}}
	if _, errRegister := manager.Register(t.Context(), auth.Clone()); errRegister != nil {
		t.Fatal(errRegister)
	}
	keep := func() codexConnectionTestSocket {
		t.Helper()
		socket := codexConnectionTestSocket{closed: make(chan string, 1)}
		key, ok := helps.NewCodexSocketKey(t.Context(), cfg, auth, "wss://chatgpt.com/", "session", nil)
		if !ok || !helps.PutCodexSocket(cfg, key, socket) {
			t.Fatal("the socket was not kept")
		}
		return socket
	}
	update := func(socket codexConnectionTestSocket, wantClosed bool) {
		t.Helper()
		if _, errUpdate := manager.Update(t.Context(), auth.Clone()); errUpdate != nil {
			t.Fatal(errUpdate)
		}
		if got := len(socket.closed) == 1; got != wantClosed {
			t.Fatalf("socket closed = %t, want %t", got, wantClosed)
		}
	}

	socket := keep()
	auth.Label = "renamed"
	update(socket, false)
	auth.Metadata["access_token"] = "second"
	update(socket, true)
	socket = keep()
	auth.Disabled = true
	update(socket, true)
}
