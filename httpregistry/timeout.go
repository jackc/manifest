package httpregistry

import (
	"context"
	"net/http"
	"time"
)

// NoTimeout declares that an endpoint has no deadline, for responses that
// stream indefinitely, long uploads, and connections the handler hijacks.
const NoTimeout time.Duration = -1

const defaultTimeout = 30 * time.Second

// connDeadlines sets the connection's read and write deadlines for a request
// with the given timeout and returns the handler's deadline, or the zero time
// for NoTimeout, which clears both.
//
// Reading fails a moment after the handler's deadline (half the timeout, at
// most a second): net/http cancels the request's context when a read fails,
// so a read deadline at the same instant would race the context's own
// deadline, and a handler could see context.Canceled instead of
// context.DeadlineExceeded. Writing may go on for a further timeout, so a
// handler that answers at its deadline, and the response it buffered, still
// reach the client.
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
	_ = st.conn.SetReadDeadline(read)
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
