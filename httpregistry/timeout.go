package httpregistry

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

// NoTimeout declares that an endpoint has no deadline, for responses that
// stream indefinitely, long uploads, and connections the handler hijacks.
const NoTimeout time.Duration = -1

const defaultTimeout = 30 * time.Second

// trackedBody records when the request body is finished: read to its end,
// failed, or closed. Once net/http's own body reaches its end, it reads the
// HTTP/1.1 connection in the background to notice the client going away, and
// a read deadline that fires during that read cancels the connection's
// context, which every later request on the connection derives from.
type trackedBody struct {
	io.ReadCloser
	st   *requestState
	done atomic.Bool
}

func (b *trackedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.finished()
	}
	return n, err
}

func (b *trackedBody) Close() error {
	b.finished()
	return b.ReadCloser.Close()
}

// finished clears a read deadline that has not yet passed: net/http has
// started its background read, or a reader outside the registry finished the
// body, so the deadline has nothing left to protect.
func (b *trackedBody) finished() {
	if b.done.Swap(true) {
		return
	}
	st := b.st
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.readDeadline.IsZero() && time.Now().Before(st.readDeadline) {
		_ = st.conn.SetReadDeadline(time.Time{})
		st.readCleared = true
	}
}

// connDeadlines sets the connection's deadlines for a request with the given
// timeout and returns the handler's deadline, or the zero time for
// NoTimeout, which clears them.
//
// A read deadline is set only while part of the body is unread, as far as
// the registry can tell, and cleared once it sees the body finished: a
// deadline firing during net/http's background read would cancel the
// context of the connection's later requests. If a reader outside the
// registry finished the body first, the registry cannot tell; see
// readDeadlineMayHaveFired.
//
// Reading fails a moment after the handler's deadline (half the timeout, at
// most a second): a failed read also cancels the request's context, and at
// the same instant it would race the context's own deadline, so a handler
// could see context.Canceled instead of context.DeadlineExceeded. If the read
// fails part-way through the body, net/http does not reuse the connection.
//
// Writing may go on for a further timeout, so a handler that answers at its
// deadline, and the response it buffered, still reach the client.
//
// A writer that cannot set deadlines, such as httptest.ResponseRecorder,
// returns http.ErrNotSupported, and only the context's deadline applies.
func (st *requestState) connDeadlines(timeout time.Duration) time.Time {
	var deadline, read, write time.Time
	if timeout != NoTimeout {
		deadline = st.start.Add(timeout)
		read = deadline.Add(min(timeout/2, time.Second))
		write = deadline.Add(timeout)
	}
	st.mu.Lock()
	if st.body != nil && !st.body.done.Load() {
		_ = st.conn.SetReadDeadline(read)
		st.readDeadline = read
		st.readCleared = false
	}
	st.mu.Unlock()
	_ = st.conn.SetWriteDeadline(write)
	return deadline
}

// readDeadlineMayHaveFired reports whether a read deadline the registry set
// has passed without being cleared. It may then have fired during
// net/http's background read and canceled the connection's context, as when
// a handler outside the registry read the body before the registry ran. A
// connection whose read deadline passed while a body read was pending is
// not reused either way, so closing it costs nothing.
func (st *requestState) readDeadlineMayHaveFired() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return !st.readDeadline.IsZero() && !st.readCleared && !time.Now().Before(st.readDeadline)
}

// timedOut reports whether the entered endpoint's deadline has passed.
func (st *requestState) timedOut() bool {
	st.mu.Lock()
	deadline := st.deadline
	st.mu.Unlock()
	return !deadline.IsZero() && !time.Now().Before(deadline)
}

// withDeadline gives the request's context the deadline, if any.
func withDeadline(r *http.Request, deadline time.Time) (*http.Request, context.CancelFunc) {
	if deadline.IsZero() {
		return r, func() {}
	}
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	return r.WithContext(ctx), cancel
}

func defaultTimedOut(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
}
