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
// failed, or closed. net/http then starts a background read on an HTTP/1.1
// connection to notice the client going away, and a read deadline that fires
// during it cancels the connection's context, which every later request on
// that connection derives from.
type trackedBody struct {
	io.ReadCloser
	done atomic.Bool
}

func (b *trackedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.done.Store(true)
	}
	return n, err
}

func (b *trackedBody) Close() error {
	b.done.Store(true)
	return b.ReadCloser.Close()
}

// unreadBody reports whether part of the request body may still be unread
// from the connection.
func (st *requestState) unreadBody() bool {
	return st.body != nil && !st.body.done.Load()
}

// connDeadlines sets the connection's deadlines for a request with the given
// timeout and returns the handler's deadline, or the zero time for
// NoTimeout, which clears them.
//
// A read deadline is set only while part of the body is unread. With none
// left, net/http may be in its background read, which has already cleared
// the read deadline, and a deadline firing there would cancel the context of
// the connection's later requests. Reading fails a moment after the
// handler's deadline (half the timeout, at most a second): a failed read
// also cancels the request's context, and at the same instant it would race
// the context's own deadline, so a handler could see context.Canceled
// instead of context.DeadlineExceeded. If the read fails part-way through
// the body, net/http does not reuse the connection.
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
	if st.unreadBody() {
		_ = st.conn.SetReadDeadline(read)
	}
	_ = st.conn.SetWriteDeadline(write)
	return deadline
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
