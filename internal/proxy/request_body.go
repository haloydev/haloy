package proxy

import (
	"io"
	"net/http"
	"sync"
	"time"
)

// requestBodyIdleTimeout bounds how long a client may go without sending any
// request body data. It restarts on every read, so slow uploads of any size
// succeed as long as they make progress.
const requestBodyIdleTimeout = 60 * time.Second

// pastDeadline makes pending and future reads fail immediately.
var pastDeadline = time.Unix(1, 0)

func hasBody(r *http.Request) bool {
	return r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0
}

// limitUnproxiedBody bounds the whole body of a request the proxy may answer
// itself. net/http drains unread bodies before responding, so a stalled client
// would otherwise hold the connection open. Requests that are proxied replace
// this with the idle timeout of a proxiedBody.
func (p *Proxy) limitUnproxiedBody(w http.ResponseWriter, r *http.Request) {
	if hasBody(r) {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(p.bodyIdleTimeout))
	}
}

// proxiedBody is an inbound request body that is being sent to a backend.
//
// It keeps returning io.EOF once fully read. For requests with a
// Content-Length, http.Transport reads once more after the last byte to detect
// excess data. If the backend is already responding by then, net/http has
// closed the inbound HTTP/1 body and that read fails with
// ErrBodyReadAfterClose instead of io.EOF. The transport treats this as a
// failed upload and closes the backend connection, truncating the response.
//
// It also aborts reads that stay blocked for the idle timeout. The connection's
// read deadline is only touched to abort: a deadline left armed after the body
// ends would cancel requests whose response takes longer than the timeout.
type proxiedBody struct {
	io.ReadCloser
	eof bool // only used by the reading goroutine

	rc      *http.ResponseController
	timeout time.Duration

	mu       sync.Mutex
	timer    *time.Timer
	deadline time.Time // when the blocked read times out; zero if none is
	exempt   bool
	timedOut bool
}

// newProxiedBody returns r and nil if r has no body. Otherwise it returns a
// shallow copy of r with a wrapped body; the caller's request is not modified.
func (p *Proxy) newProxiedBody(w http.ResponseWriter, r *http.Request) (*http.Request, *proxiedBody) {
	if !hasBody(r) {
		return r, nil
	}
	body := &proxiedBody{
		ReadCloser: r.Body,
		rc:         http.NewResponseController(w),
		timeout:    p.bodyIdleTimeout,
	}
	// Lift the limit set by limitUnproxiedBody.
	_ = body.rc.SetReadDeadline(time.Time{})
	r = r.WithContext(r.Context())
	r.Body = body
	return r, body
}

func (b *proxiedBody) Read(p []byte) (int, error) {
	if b.eof {
		return 0, io.EOF
	}
	b.startTimer()
	n, err := b.ReadCloser.Read(p)
	b.stopTimer()
	b.eof = err == io.EOF
	return n, err
}

func (b *proxiedBody) startTimer() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.exempt {
		return
	}
	b.deadline = time.Now().Add(b.timeout)
	if b.timer == nil {
		b.timer = time.AfterFunc(b.timeout, b.abortIfIdle)
	} else {
		b.timer.Reset(b.timeout)
	}
}

func (b *proxiedBody) stopTimer() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deadline = time.Time{}
	if b.timer != nil {
		b.timer.Stop()
	}
}

func (b *proxiedBody) abortIfIdle() {
	b.mu.Lock()
	defer b.mu.Unlock()
	// A stale callback may run after its read finished or a new one began.
	if b.exempt || b.deadline.IsZero() || time.Now().Before(b.deadline) {
		return
	}
	b.timedOut = true
	_ = b.rc.SetReadDeadline(pastDeadline)
}

// Close closes the inbound body. An HTTP/1 body waits for a blocked read, so
// the timeout must stay active until that returns. Afterwards the connection
// may be reused and must not be touched.
func (b *proxiedBody) Close() error {
	err := b.ReadCloser.Close()
	b.disableTimeout()
	return err
}

func (b *proxiedBody) disableTimeout() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.exempt = true
	if b.timer != nil {
		b.timer.Stop()
	}
}

// didTimeOut reports whether the client stalled. It is safe on a nil body.
func (b *proxiedBody) didTimeOut() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.timedOut
}
