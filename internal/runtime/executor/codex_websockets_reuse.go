package executor

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// An HTTP client's request owns its upstream WebSocket for one response. With
// upstream.codex.connection-pool, the socket then waits for the next request of the same
// client session, as it does in the official client. Every request still sends its full
// input, so nothing depends on getting the same socket again.

var errCodexSocketExpired = errors.New("codex websockets executor: reused connection reached its age limit")

// codexSocketTurn is one request on a request-owned WebSocket.
type codexSocketTurn struct {
	sess   *codexWebsocketSession
	conn   *websocket.Conn
	closer *websocketConnectionCloser
	readCh chan codexWebsocketRead
	// handshake is nil while the turn runs on a reused connection.
	handshake *http.Response
	// sent is called when the request was written, before waiting for the answer.
	sent func()
	// readErr is the unmapped error of a request that was written but not answered.
	readErr error
}

// Alive implements helps.CodexIdleSocket.
func (s *codexWebsocketSession) Alive() bool {
	s.connMu.Lock()
	conn := s.conn
	s.connMu.Unlock()
	return conn != nil && s.upstreamDisconnectError(conn) == nil
}

// CloseIdle implements helps.CodexIdleSocket.
func (s *codexWebsocketSession) CloseIdle(reason string) { closeCodexWebsocketSession(s, reason) }

// takeIdleSocket returns a session with an open connection that the request may use, or
// sess itself, prepared to be kept after the response.
func (e *CodexWebsocketsExecutor) takeIdleSocket(ctx context.Context, auth *cliproxyauth.Auth, opts cliproxyexecutor.Options, sess *codexWebsocketSession, wsURL string, headers http.Header, body []byte) *codexWebsocketSession {
	// Home accounts for connections itself, and a WebSocket client keeps its own.
	if sess == nil || !sess.ephemeral || opts.ExecutionLifecycle != nil || cliproxyexecutor.DownstreamWebsocket(ctx) {
		return sess
	}
	key, ok := helps.NewCodexSocketKey(ctx, e.cfg, auth, wsURL, codexSocketSessionID(headers, body), headers)
	if !ok {
		return sess
	}
	sess.poolKey = key
	idle, _ := helps.TakeCodexSocket(key).(*codexWebsocketSession)
	if idle == nil {
		return sess
	}
	idle.idle.Store(false)
	idle.requestRewrite.Store(sess.requestRewrite.Load())
	idle.connMu.Lock()
	idle.turnContext = ctx
	idle.connMu.Unlock()
	return idle
}

// codexSocketSessionID names the client session of a request. Relays drop Session-Id, so
// the turn metadata and the prompt cache key also count.
func codexSocketSessionID(headers http.Header, body []byte) string {
	if id := codexSessionHeaderValue(headers); id != "" {
		return id
	}
	if metadata := headerValueCaseInsensitive(headers, "x-codex-turn-metadata"); metadata != "" {
		if id := strings.TrimSpace(ojson.Get(metadata, "session_id").String()); id != "" {
			return id
		}
	}
	return strings.TrimSpace(ojson.GetBytesNoCopy(body, "prompt_cache_key").String())
}

// releaseSocket ends the use of a request-owned socket. It is kept only after a complete
// response with nothing left to read; everything else closes it.
func (e *CodexWebsocketsExecutor) releaseSocket(sess *codexWebsocketSession, conn *websocket.Conn, readCh chan codexWebsocketRead, reason string, completed bool) {
	if completed && sess.poolKey != (helps.CodexSocketKey{}) {
		// From here on, the read loop treats another response frame as a fault.
		sess.idle.Store(true)
		sess.clearActive(conn, readCh)
		sess.forgetTurn(conn)
		if len(readCh) == 0 && sess.Alive() && helps.PutCodexSocket(e.cfg, sess.poolKey, sess) {
			return
		}
	}
	sess.clearActive(conn, readCh)
	closeCodexWebsocketSession(sess, reason)
}

// forgetTurn drops the state of a finished turn, which the next request must not see.
func (s *codexWebsocketSession) forgetTurn(conn *websocket.Conn) {
	s.requestRewrite.Store(nil)
	s.connMu.Lock()
	s.turnContext = nil
	s.multiAgentV2OptimizedConn = nil
	s.connMu.Unlock()
	s.activeMu.Lock()
	if s.responseStateConn == conn {
		s.terminalResponseIDs = make(map[string]string)
	}
	s.activeMu.Unlock()
}

// sendSocketTurn writes the request and waits for the first frame of the answer. When a
// reused connection turns out to be closed or expired, it sends the same payload once
// more on a new connection of the same account.
func (e *CodexWebsocketsExecutor) sendSocketTurn(ctx context.Context, auth *cliproxyauth.Auth, opts cliproxyexecutor.Options, turn *codexSocketTurn, reqLog helps.UpstreamRequestLog, headers http.Header, useSIWC bool, model string, payload []byte) error {
	errSend := turn.exchange(ctx, payload)
	if errSend == nil || turn.handshake != nil || ctx.Err() != nil ||
		(!errors.Is(errSend, errCodexSocketExpired) && !codexWebsocketLostBeforeReply(errSend)) {
		return errSend
	}
	log.Debugf("codex websockets: reused connection is not usable, dialing again auth=%s err=%v", reqLog.AuthID, errSend)
	stale := turn.sess
	turn.sess = newEphemeralCodexWebsocketSession()
	turn.sess.poolKey = stale.poolKey
	turn.sess.requestRewrite.Store(stale.requestRewrite.Load())
	turn.sess.turnContext = ctx
	e.releaseSocket(stale, turn.conn, turn.readCh, "stale_connection", false)

	conn, closer, handshake, errDial := e.ensureUpstreamConnWithSIWC(ctx, auth, turn.sess, reqLog.AuthID, reqLog.URL, headers, useSIWC)
	turn.conn, turn.closer, turn.handshake, turn.readCh, turn.readErr = conn, closer, handshake, nil, nil
	if errDial != nil {
		body := recordWebsocketDialRetryFailure(ctx, e.cfg, reqLog, handshake, errDial)
		if handshake != nil && handshake.StatusCode > 0 {
			return newCodexStatusErrWithHeadersAndCooling(handshake.StatusCode, handshake.Header, body, e.modelLevelCooling())
		}
		return errDial
	}
	if errBind := turn.sess.bindExecutionLifecycle(opts, conn, closer, model); errBind != nil {
		return errBind
	}
	helps.RecordAPIWebsocketRequest(ctx, e.cfg, reqLog)
	recordAPIWebsocketHandshake(ctx, e.cfg, handshake)
	turn.readCh = turn.sess.activate(conn)
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	return turn.exchange(ctx, payload)
}

// deferReadError leaves a failed wait for the answer to the caller's read loop, which
// reports it like any other read error.
func (t *codexSocketTurn) deferReadError() bool {
	if t.readErr == nil {
		return false
	}
	t.sess.firstFrame = &codexWebsocketRead{conn: t.conn, err: t.readErr}
	return true
}

func (t *codexSocketTurn) exchange(ctx context.Context, payload []byte) error {
	t.readErr = nil
	if errSend := writeCodexWebsocketRequest(ctx, t.sess, t.conn, t.closer, payload); errSend != nil {
		return mapCodexWebsocketWriteError(t.sess, t.conn, errSend)
	}
	if t.sent != nil {
		t.sent()
	}
	msgType, frame, errRead := readCodexWebsocketMessage(ctx, t.sess, t.conn, t.readCh)
	if errRead != nil {
		t.readErr = errRead
		return mapCodexWebsocketReadError(errRead)
	}
	if t.handshake == nil && isCodexWebsocketConnectionLimitError(frame) {
		return errCodexSocketExpired
	}
	t.sess.firstFrame = &codexWebsocketRead{conn: t.conn, msgType: msgType, payload: frame}
	return nil
}

// codexWebsocketLostBeforeReply reports whether err means that the connection went away,
// as opposed to the upstream refusing the request.
func codexWebsocketLostBeforeReply(err error) bool {
	if err == nil {
		return false
	}
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		return closeErr.Code != websocket.CloseMessageTooBig && closeErr.Code != websocket.ClosePolicyViolation
	}
	return errors.Is(err, websocket.ErrCloseSent) || cliproxyexecutor.IsUpstreamWebsocketTurnError(codexWebsocketTurnTransportError(err))
}

// fallBackToHTTP decides whether an HTTP client's request continues over HTTP because its
// WebSocket failed before any output, and keeps the account on HTTP for a while. handshake
// is the rejected upgrade, or nil when the connection was lost.
func (e *CodexWebsocketsExecutor) fallBackToHTTP(ctx context.Context, auth *cliproxyauth.Auth, opts cliproxyexecutor.Options, handshake *http.Response, err error) bool {
	if opts.ExecutionLifecycle != nil || cliproxyexecutor.DownstreamWebsocket(ctx) || ctx.Err() != nil {
		return false
	}
	status := 0
	if handshake != nil && handshake.StatusCode == http.StatusSwitchingProtocols {
		handshake = nil
	}
	if handshake != nil {
		if status = handshake.StatusCode; !shouldFallbackCodexHTTPOnDialFailure(handshake) {
			return false
		}
	} else if !codexWebsocketLostBeforeReply(err) {
		return false
	}
	helps.RecordCodexWebsocketFailure(auth, handshake)
	authID := ""
	if auth != nil {
		authID = auth.ID
	}
	log.Infof("codex websockets: account uses HTTP for now auth=%s status=%d err=%v", authID, status, err)
	return true
}

// codexHandshakeResponseHeaders returns the upgrade headers that the client may see.
func codexHandshakeResponseHeaders(ctx context.Context, handshake *http.Response) http.Header {
	if handshake == nil {
		return nil
	}
	headers := handshake.Header.Clone()
	if !cliproxyexecutor.DownstreamWebsocket(ctx) {
		stripWebsocketUpgradeResponseHeaders(headers)
	}
	return headers
}
