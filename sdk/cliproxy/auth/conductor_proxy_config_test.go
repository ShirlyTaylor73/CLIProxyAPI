package auth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

type brokenProxyExecutor struct{ calls map[string]int }

func (e *brokenProxyExecutor) Identifier() string { return "codex" }

func (e *brokenProxyExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.calls[auth.ID]++
	if auth.ProxyURL != "" {
		return cliproxyexecutor.Response{}, &url.Error{Op: "Post", URL: "https://chatgpt.com/backend-api/codex/responses", Err: proxyutil.NewConfigError(auth.ProxyURL, errors.New("unsupported scheme"))}
	}
	return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
}

func (e *brokenProxyExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, errors.New("not implemented")
}

func (e *brokenProxyExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) { return auth, nil }

func (e *brokenProxyExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (e *brokenProxyExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

// An unusable proxy must move the request to another credential without cooling the
// credential, and must not wait for retry rounds that cannot repair the setting.
func TestManagerProxyConfigErrorFailsOverWithoutCooldown(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	model := "gpt-proxy-" + uuid.NewString()
	run := func(t *testing.T, withHealthy bool) (*brokenProxyExecutor, *Manager, string, cliproxyexecutor.Response, error) {
		t.Helper()
		manager := NewManager(nil, &FillFirstSelector{}, nil)
		manager.SetRetryConfig(3, 0, 0)
		exec := &brokenProxyExecutor{calls: map[string]int{}}
		manager.RegisterExecutor(exec)
		brokenID := "a-broken-" + uuid.NewString()
		auths := []*Auth{{ID: brokenID, Provider: "codex", ProxyURL: "bad-scheme://proxy"}}
		if withHealthy {
			auths = append(auths, &Auth{ID: "b-healthy-" + uuid.NewString(), Provider: "codex"})
		}
		for _, auth := range auths {
			registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
				t.Fatal(errRegister)
			}
		}
		resp, errExecute := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		return exec, manager, brokenID, resp, errExecute
	}
	assertNotCooled := func(t *testing.T, manager *Manager, id string) {
		t.Helper()
		auth, ok := manager.GetByID(id)
		if !ok || auth.Unavailable || !auth.NextRetryAfter.IsZero() {
			t.Fatalf("broken proxy cooled the credential: %+v", auth)
		}
		if state := auth.ModelStates[model]; state != nil && (state.Unavailable || !state.NextRetryAfter.IsZero()) {
			t.Fatalf("broken proxy cooled the model: %+v", state)
		}
	}

	t.Run("fails over", func(t *testing.T) {
		exec, manager, brokenID, resp, errExecute := run(t, true)
		if errExecute != nil || len(resp.Payload) == 0 || string(resp.Payload) == brokenID {
			t.Fatalf("response = %q, error = %v, want the healthy credential", resp.Payload, errExecute)
		}
		if exec.calls[brokenID] != 1 {
			t.Fatalf("broken credential calls = %d, want 1", exec.calls[brokenID])
		}
		assertNotCooled(t, manager, brokenID)
	})
	t.Run("no healthy credential", func(t *testing.T) {
		exec, manager, brokenID, _, errExecute := run(t, false)
		if !isProxyConfigError(errExecute) {
			t.Fatalf("error = %v, want ConfigError", errExecute)
		}
		if exec.calls[brokenID] != 1 {
			t.Fatalf("broken credential calls = %d, want no retry rounds", exec.calls[brokenID])
		}
		assertNotCooled(t, manager, brokenID)
	})
}
