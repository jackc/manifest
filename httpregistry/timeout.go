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

// connDeadlines applies the timeout to the connection and returns the
// handler's deadline, or the zero time for NoTimeout.
//
// Writing may go on for a further timeout past the deadline, so a handler
// that answers at its deadline, and the 503 for one that does not, reach the
// client even under a server WriteTimeout no longer than the timeout. The
// registry does not set a read deadline: bounding a slow client is the
// server's ReadTimeout's job. NoTimeout clears both deadlines, so a stream
// or upload outlasts the server's ReadTimeout and WriteTimeout.
//
// A writer that cannot set deadlines, such as httptest.ResponseRecorder,
// returns http.ErrNotSupported, and only the context's deadline applies.
func (st *requestState) connDeadlines(timeout time.Duration) time.Time {
	if timeout == NoTimeout {
		_ = st.conn.SetReadDeadline(time.Time{})
		_ = st.conn.SetWriteDeadline(time.Time{})
		return time.Time{}
	}
	deadline := st.start.Add(timeout)
	_ = st.conn.SetWriteDeadline(deadline.Add(timeout))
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
