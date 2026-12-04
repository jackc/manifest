package httpregistry

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"runtime"
	"sync"
	"time"
)

// RequestIDHeader carries the request ID on every response and, with
// RequestIDConfig.TrustIncoming, on the request.
const RequestIDHeader = "X-Request-Id"

// RequestLog receives one record per finished request.
type RequestLog struct {
	// Name is reported by the inventory, as stage and unmatched handler
	// names are.
	Name string
	// Write is called after the request finishes, with the context the
	// handler ran with. It must not retain rec.Request's body.
	Write func(ctx context.Context, rec RequestRecord)
}

// RequestRecord describes one finished request.
type RequestRecord struct {
	// Request is the request as the registry received it.
	Request *http.Request
	ID      string
	// ClientIP is the client address, as ClientIP returns it.
	ClientIP netip.Addr
	// Route is the declared path of the endpoint that served the request,
	// or "" when no endpoint matched.
	Route string
	// Status is the final status sent: 200 when the handler wrote nothing,
	// 0 when no response was sent (a hijack, or a panic that aborted the
	// connection first). A buffered response that panicked before it was
	// sent reports the status of the recovery response.
	Status   int
	Bytes    int64
	Duration time.Duration
	Hijacked bool
	// Streamed is true when the response was sent before the handler
	// returned: a streaming endpoint, a Flush, or a buffered response that
	// outgrew Config.ResponseBufferBytes.
	Streamed bool
	// Encoding is the Content-Encoding the registry applied, such as
	// "gzip", or "" when it sent the body as written.
	Encoding string
	// UncompressedBytes is the body size before Encoding; it equals Bytes
	// when Encoding is "".
	UncompressedBytes int64
	// TimedOut is true when the handler returned after its endpoint's
	// RequestPolicy.Timeout had passed.
	TimedOut bool
	// Panic is the recovered value, or nil. Stack is set for every panic
	// except http.ErrAbortHandler.
	Panic any
	Stack []byte
	// Err and Attrs are what SetLogError and AddLogAttrs recorded.
	Err   error
	Attrs []slog.Attr
}

type requestKey struct{}

type requestState struct {
	start    time.Time
	conn     *http.ResponseController // the server's writer, for deadlines
	body     *trackedBody             // nil when the request has none
	id       string
	clientIP netip.Addr
	matched  string
	policy   ResponsePolicy // the entered endpoint's, or the registry default
	entered  bool
	deadline time.Time // the entered endpoint's; zero for none
	// readDeadline is the connection read deadline set while part of the
	// body was unread, and readCleared whether it was cleared once the
	// body was finished.
	readDeadline time.Time
	readCleared  bool
	mu           sync.Mutex
	attrs        []slog.Attr
	err          error
}

func stateOf(ctx context.Context) *requestState {
	st, _ := ctx.Value(requestKey{}).(*requestState)
	return st
}

// RequestID returns the ID the registry assigned to the request, or "" for a
// context the registry did not create.
func RequestID(ctx context.Context) string {
	if st := stateOf(ctx); st != nil {
		return st.id
	}
	return ""
}

// AddLogAttrs adds attributes to the request's record. It is safe for
// concurrent use and does nothing for a context the registry did not create.
// Attributes added after the handler returns are lost.
func AddLogAttrs(ctx context.Context, attrs ...slog.Attr) {
	if st := stateOf(ctx); st != nil {
		st.mu.Lock()
		st.attrs = append(st.attrs, attrs...)
		st.mu.Unlock()
	}
}

// SetLogError records err as the request's error, replacing an earlier one,
// and returns err. A nil err changes nothing. It is safe for concurrent use
// and does nothing for a context the registry did not create.
func SetLogError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if st := stateOf(ctx); st != nil {
		st.mu.Lock()
		st.err = err
		st.mu.Unlock()
	}
	return err
}

// serveRequests wraps every request before the global stages: it assigns the
// request ID, wraps the response writer, recovers panics, and reports the
// finished request.
func (r *Registry[M]) serveRequests(next http.Handler) http.Handler {
	cfg := r.cfg
	timedOutResponse := cfg.TimedOut
	if timedOutResponse == nil {
		timedOutResponse = defaultTimedOut
	}
	recovered := cfg.Recovered
	if recovered == nil {
		recovered = func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		start := time.Now()
		id := ""
		if cfg.RequestID.TrustIncoming {
			if v := req.Header.Values(RequestIDHeader); len(v) == 1 && validRequestID(v[0]) {
				id = v[0]
			}
		}
		if id == "" {
			id = rand.Text()
		}
		w.Header().Set(RequestIDHeader, id)
		// A recovered panic's response drops headers the handler set, such
		// as a cookie from an operation that did not finish.
		headers := w.Header().Clone()
		st := &requestState{start: start, conn: http.NewResponseController(w), id: id, clientIP: cfg.ClientIP.clientIP(req), policy: cfg.Response}
		ctx := context.WithValue(req.Context(), requestKey{}, st)
		inner := req.WithContext(ctx)
		// ContentLength, unlike Body, is not hidden by a wrapper such as
		// http.MaxBytesHandler's: zero means there is no body to read.
		if req.ContentLength != 0 && req.Body != nil && req.Body != http.NoBody {
			st.body = &trackedBody{ReadCloser: req.Body, st: st}
			inner.Body = st.body
		}
		rw := &responseWriter{ResponseWriter: w, req: req, st: st, limit: cfg.ResponseBufferBytes}

		defer func() {
			p := recover()
			timedOut := st.timedOut()
			st.mu.Lock()
			entered := st.entered
			st.mu.Unlock()
			if !entered && !rw.hijacked {
				// No endpoint set deadlines, as for ServeMux's redirects:
				// the default bounds writing the response and discarding
				// an unread body. It is set only now, since before routing
				// it could cut short an endpoint with a longer timeout.
				st.connDeadlines(cfg.Request.Timeout)
			}
			// See readDeadlineMayHaveFired: the connection must not serve
			// another request. Set before an error response is written,
			// since a streaming one is sent at once.
			mustClose := st.readDeadlineMayHaveFired()
			closeConn := func() {
				if mustClose && req.ProtoMajor == 1 && !rw.sent && !rw.hijacked {
					w.Header().Set("Connection", "close")
				}
			}
			var stack []byte
			abort := false
			if p == nil && timedOut && rw.status == 0 && !rw.hijacked {
				// The handler gave up at its deadline without answering.
				// A response it did write stands, since the work may have
				// finished.
				resetHeaders(w.Header(), headers)
				closeConn()
				timedOutResponse(rw, req.WithContext(ctx))
				if rw.status == 0 {
					rw.WriteHeader(http.StatusServiceUnavailable)
				}
			}
			if p == http.ErrAbortHandler {
				abort = true
			} else if p != nil {
				stack = make([]byte, 16<<10)
				stack = stack[:runtime.Stack(stack, false)]
				if !rw.sent && !rw.hijacked {
					// Nothing reached the client, so the partial response
					// is replaced by a complete error response.
					rw.discard()
					resetHeaders(w.Header(), headers)
					closeConn()
					recovered(rw, req.WithContext(ctx))
					if rw.status == 0 {
						rw.WriteHeader(http.StatusInternalServerError)
					}
				} else {
					abort = true
				}
			}
			if !abort {
				closeConn()
				rw.finish()
			}
			status := 0
			if rw.sent {
				status = rw.status
			}
			st.mu.Lock()
			rec := RequestRecord{
				Request:           req,
				ID:                id,
				ClientIP:          st.clientIP,
				Route:             st.matched,
				Status:            status,
				Bytes:             rw.bytes,
				Duration:          time.Since(start),
				Hijacked:          rw.hijacked,
				Streamed:          rw.streamed,
				TimedOut:          timedOut,
				Encoding:          rw.encoding,
				UncompressedBytes: rw.uncompressedBytes(),
				Panic:             p,
				Stack:             stack,
				Err:               st.err,
				Attrs:             st.attrs,
			}
			st.mu.Unlock()
			switch {
			case cfg.Log != nil:
				cfg.Log.Write(ctx, rec)
			case stack != nil:
				// Without a log, a recovered panic still has to be reported,
				// where net/http would have reported it.
				slog.Default().LogAttrs(ctx, slog.LevelError,
					fmt.Sprintf("httpregistry: panic serving %s %s: %v", req.Method, req.URL.EscapedPath(), p),
					slog.String(RequestIDHeader, id), slog.String("stack", string(stack)))
			}
			if abort {
				// Abort the connection so a client never takes a truncated
				// response for a complete one. net/http does not log this.
				panic(http.ErrAbortHandler)
			}
		}()

		next.ServeHTTP(rw, inner)
	})
}

// resetHeaders drops headers a stage or handler set before an error response
// replaces theirs, such as a cookie from an operation that did not finish.
func resetHeaders(h, initial http.Header) {
	clear(h)
	maps.Copy(h, initial)
}

func validRequestID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-' || c == '_' || c == '.' || c == ':') {
			return false
		}
	}
	return true
}
