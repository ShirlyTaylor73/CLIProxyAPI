package executor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Every Codex request path must fail before dialing when its proxy is unusable.
func TestCodexInvalidProxyNeverConnects(t *testing.T) {
	var connections atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		connections.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(server.Close)

	responses := cliproxyexecutor.Request{Model: "gpt-5.6", Payload: []byte(`{"model":"gpt-5.6","input":"hi"}`)}
	image := cliproxyexecutor.Request{Model: "gpt-image-2", Payload: []byte(`{"model":"gpt-image-2","prompt":"hi"}`)}
	responsesOptions := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-response")}
	compactOptions := responsesOptions
	compactOptions.Alt = "responses/compact"
	cfg := &config.Config{}
	type executor interface {
		Execute(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
		ExecuteStream(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error)
	}
	tests := []struct {
		name   string
		exec   executor
		req    cliproxyexecutor.Request
		opts   cliproxyexecutor.Options
		stream bool
	}{
		{name: "http", exec: NewCodexExecutor(cfg), req: responses, opts: responsesOptions},
		{name: "sse", exec: NewCodexExecutor(cfg), req: responses, opts: responsesOptions, stream: true},
		{name: "compact", exec: NewCodexExecutor(cfg), req: responses, opts: compactOptions},
		{name: "websocket", exec: NewCodexWebsocketsExecutor(cfg), req: responses, opts: responsesOptions},
		{name: "websocket stream", exec: NewCodexWebsocketsExecutor(cfg), req: responses, opts: responsesOptions, stream: true},
		{name: "image", exec: NewCodexExecutor(cfg), req: image, opts: codexOpenAIImageTestOptions(codexImagesGenerationsPath, false)},
		{name: "image stream", exec: NewCodexExecutor(cfg), req: image, opts: codexOpenAIImageTestOptions(codexImagesGenerationsPath, true), stream: true},
	}
	accounts := map[string]*cliproxyauth.Auth{
		"custom host": {
			ID: "proxy-custom", Provider: "codex", ProxyURL: "bad-scheme://user:secret@proxy.example.com:1",
			Attributes: map[string]string{"base_url": server.URL, "api_key": "key"},
		},
		"chatgpt": {
			ID: "proxy-oauth", Provider: "codex", ProxyURL: "bad-scheme://user:secret@proxy.example.com:1",
			Metadata: map[string]any{"access_token": "token", "account_id": "account"},
		},
	}
	for account, auth := range accounts {
		for _, tt := range tests {
			t.Run(account+"/"+tt.name, func(t *testing.T) {
				var err error
				if tt.stream {
					var result *cliproxyexecutor.StreamResult
					result, err = tt.exec.ExecuteStream(context.Background(), auth.Clone(), tt.req, tt.opts)
					if err == nil {
						for chunk := range result.Chunks {
							err = errors.Join(err, chunk.Err)
						}
					}
				} else {
					_, err = tt.exec.Execute(context.Background(), auth.Clone(), tt.req, tt.opts)
				}
				if _, ok := errors.AsType[*proxyutil.ConfigError](err); !ok {
					t.Fatalf("error = %v, want ConfigError", err)
				}
				if strings.Contains(err.Error(), "secret") {
					t.Fatalf("error exposes the proxy password: %v", err)
				}
			})
		}
	}
	if got := connections.Load(); got != 0 {
		t.Fatalf("direct connections with an invalid proxy = %d, want 0", got)
	}
}
