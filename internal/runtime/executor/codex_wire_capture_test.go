package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	codexWireHTTP            = "http"
	codexWireSSE             = "sse"
	codexWireCompact         = "compact"
	codexWireWebsocket       = "websocket"
	codexWireWebsocketStream = "websocket-stream"
)

var codexWirePaths = []string{codexWireHTTP, codexWireSSE, codexWireCompact, codexWireWebsocket, codexWireWebsocketStream}

func codexWireIsWebsocket(path string) bool { return strings.HasPrefix(path, codexWireWebsocket) }

// codexWireRequest is what the upstream received for one request.
type codexWireRequest struct {
	Header http.Header
	Body   []byte
}

// codexWireServer records Codex requests on every transport and completes each one.
type codexWireServer struct {
	*httptest.Server
	requests chan codexWireRequest
	// responseHeader is added to every HTTP response and WebSocket handshake.
	responseHeader http.Header
	// event is sent before the completed event, except for compact requests.
	event string
}

func newCodexWireServer(t *testing.T) *codexWireServer {
	t.Helper()
	const response = `{"id":"resp_wire","object":"response","status":"completed","model":"gpt-5.4","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`
	const completed = `{"type":"response.completed","response":` + response + `}`
	server := &codexWireServer{requests: make(chan codexWireRequest, 16), responseHeader: http.Header{}}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			conn, errUpgrade := upgrader.Upgrade(w, r, server.responseHeader)
			if errUpgrade != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			for {
				_, body, errRead := conn.ReadMessage()
				if errRead != nil {
					return
				}
				server.requests <- codexWireRequest{Header: r.Header.Clone(), Body: body}
				if server.event != "" {
					if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(server.event)); errWrite != nil {
						return
					}
				}
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(completed)); errWrite != nil {
					return
				}
			}
		}
		body, _ := io.ReadAll(r.Body)
		server.requests <- codexWireRequest{Header: r.Header.Clone(), Body: body}
		for key, values := range server.responseHeader {
			w.Header()[key] = values
		}
		if strings.HasSuffix(r.URL.Path, "/compact") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, response)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if server.event != "" {
			_, _ = io.WriteString(w, "data: "+server.event+"\n\n")
		}
		_, _ = io.WriteString(w, "data: "+completed+"\n\n")
	}))
	t.Cleanup(server.Close)
	return server
}

// send runs one Responses request through path and returns what the upstream received.
func (s *codexWireServer) send(t *testing.T, ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, path, model string, headers http.Header, payload string) codexWireRequest {
	t.Helper()
	req := cliproxyexecutor.Request{Model: model, Payload: []byte(payload)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Headers: headers}
	if path == codexWireCompact {
		opts.Alt = "responses/compact"
	}
	var err error
	drain := func(result *cliproxyexecutor.StreamResult, errStream error) error {
		if errStream != nil {
			return errStream
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				errStream = chunk.Err
			}
		}
		return errStream
	}
	switch path {
	case codexWireHTTP, codexWireCompact:
		_, err = NewCodexExecutor(cfg).Execute(ctx, auth, req, opts)
	case codexWireSSE:
		opts.Stream = true
		err = drain(NewCodexExecutor(cfg).ExecuteStream(ctx, auth, req, opts))
	case codexWireWebsocket:
		_, err = NewCodexWebsocketsExecutor(cfg).Execute(ctx, auth, req, opts)
	case codexWireWebsocketStream:
		opts.Stream = true
		err = drain(NewCodexWebsocketsExecutor(cfg).ExecuteStream(ctx, auth, req, opts))
	default:
		t.Fatalf("unknown path %q", path)
	}
	if err != nil {
		t.Fatalf("%s request error = %v", path, err)
	}
	return <-s.requests
}
