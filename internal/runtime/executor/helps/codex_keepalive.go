package helps

import (
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	// codexStaleConnectionWindow separates an idle connection that the upstream had
	// already closed, which fails at once, from a request that was lost while the
	// upstream worked on it. Only the first case is sent again.
	codexStaleConnectionWindow = 5 * time.Second

	// A finished response is only reusable after its end marker was read. The
	// upstream sends the marker right behind the last event, so these bounds are
	// reached only when the connection is not worth keeping.
	codexBodyDrainTime  = 100 * time.Millisecond
	codexBodyDrainBytes = 64 << 10
)

// codexKeepAliveTransport makes responses leave their connection reusable and
// repeats a request once when a reused connection turns out to be closed.
type codexKeepAliveTransport struct {
	base *http.Transport
}

// RoundTrip implements http.RoundTripper.
func (t *codexKeepAliveTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, stale, errRoundTrip := t.send(req)
	if errRoundTrip != nil && stale && req.Context().Err() == nil {
		if again := repeatableRequest(req); again != nil {
			log.Debugf("codex connection pool: reused connection was closed, dialing again: %v", errRoundTrip)
			// The other idle connections are at least as old.
			t.base.CloseIdleConnections()
			resp, _, errRoundTrip = t.send(again)
		}
	}
	if errRoundTrip != nil {
		return nil, errRoundTrip
	}
	if resp.Body != nil && resp.Body != http.NoBody {
		resp.Body = &codexKeepAliveBody{ReadCloser: resp.Body, ctx: req.Context()}
	}
	return resp, nil
}

// CloseIdleConnections implements the optional http.Client hook.
func (t *codexKeepAliveTransport) CloseIdleConnections() { t.base.CloseIdleConnections() }

func (t *codexKeepAliveTransport) send(req *http.Request) (resp *http.Response, stale bool, err error) {
	var reused atomic.Bool
	var lastProgress atomic.Int64
	started := time.Now()
	mark := func() { lastProgress.Store(int64(time.Since(started))) }
	trace := &httptrace.ClientTrace{
		GotConn:      func(info httptrace.GotConnInfo) { reused.Store(info.Reused); mark() },
		WroteRequest: func(httptrace.WroteRequestInfo) { mark() },
	}
	resp, err = t.base.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	if err != nil {
		waited := time.Since(started) - time.Duration(lastProgress.Load())
		stale = reused.Load() && waited < codexStaleConnectionWindow
	}
	return resp, stale, err
}

func repeatableRequest(req *http.Request) *http.Request {
	again := req.Clone(req.Context())
	if req.Body == nil || req.Body == http.NoBody {
		return again
	}
	if req.GetBody == nil {
		return nil
	}
	body, errBody := req.GetBody()
	if errBody != nil {
		return nil
	}
	again.Body = body
	return again
}

// codexKeepAliveBody reads the rest of a finished response before closing it,
// because net/http drops a connection whose body was not read to the end.
// Cancelled requests skip that and close their connection.
type codexKeepAliveBody struct {
	io.ReadCloser
	ctx   context.Context
	ended atomic.Bool
	once  sync.Once
	err   error
}

func (b *codexKeepAliveBody) Read(p []byte) (int, error) {
	n, errRead := b.ReadCloser.Read(p)
	if errRead != nil {
		b.ended.Store(true)
	}
	return n, errRead
}

func (b *codexKeepAliveBody) Close() error {
	b.once.Do(func() {
		if !b.ended.Load() && b.ctx.Err() == nil {
			b.drain()
		}
		b.err = b.ReadCloser.Close()
	})
	return b.err
}

func (b *codexKeepAliveBody) drain() {
	// Closing the body interrupts a blocked read and discards the connection.
	timer := time.AfterFunc(codexBodyDrainTime, func() { _ = b.ReadCloser.Close() })
	defer timer.Stop()
	_, _ = io.CopyN(io.Discard, b.ReadCloser, codexBodyDrainBytes)
}
