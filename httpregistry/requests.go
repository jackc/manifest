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
	// Write is called after the request finishes. Its context is the
	// incoming request's context with the registry's request state added
	// before zone resolution. It excludes the endpoint deadline and values
	// added by the resolver or stages. Use AddLogAttrs to include those
	// values in rec.Attrs. Write must not retain rec.Request's body.
	Write func(ctx context.Context, rec RequestRecord)
}

// RequestRecord describes one finished request.
type RequestRecord struct {
	// Request is the request as the registry received it.
	Request *http.Request
	ID      string
	// ClientIP is the client address, as ClientIP returns it.
	ClientIP netip.Addr
	// Path is the request's escaped path, never its query, with the values
	// of the endpoint's Spec.SecretParams replaced by their placeholders,
	// such as "/feeds/7/{token}". Log it rather than Request.URL. When a
	// global stage rewrote the path before routing, an endpoint with secret
	// params reports its declared path instead. When no endpoint matches,
	// Config.UnmatchedPathPolicy determines whether Path is "[redacted]".
	Path string
	// Zone is the request's zone, as ZoneOf returns it: "" without
	// Config.Zone, or when its resolver failed.
	Zone string
	// Route is the declared path of the endpoint that served the request,
	// or "" when no endpoint matched. With zones, Zone tells apart endpoints
	// that share a path.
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
	// RateLimited names the rate limit that rejected the request, or is ""
	// when none did.
	RateLimited string
	// Panic is the recovered value, or nil. Stack is set for every panic
	// except http.ErrAbortHandler. A panic the registry recovers takes
	// precedence over one the application reported with SetLogPanic.
	Panic any
	Stack []byte
	// Err and Attrs are what SetLogError and AddLogAttrs recorded.
	Err   error
	Attrs []slog.Attr
}

type requestKey struct{}

type requestState struct {
	start       time.Time
	conn        *http.ResponseController // the server's writer, for deadlines
	id          string
	clientIP    netip.Addr
	zone        string // guarded by mu; set before the global stages run
	routed      bool   // reached the mux, even if no endpoint matched
	matched     string
	path        string         // received escaped path, masked on entry to a secret route
	policy      ResponsePolicy // the entered endpoint's, or the registry default
	deadline    time.Time      // the entered endpoint's; zero for none
	rateLimited string
	mu          sync.Mutex
	attrs       []slog.Attr
	err         error
	panic       any
	panicStack  []byte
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

// SetLogPanic records a panic the application recovered itself, such as one
// it answers with its own error response, as the request's Panic and Stack.
// Call it from the deferred function that recovered value, with that
// goroutine's stack (runtime/debug.Stack). It replaces an earlier report; a
// nil value changes nothing. It is safe for concurrent use and does nothing
// for a context the registry did not create.
func SetLogPanic(ctx context.Context, value any, stack []byte) {
	if value == nil {
		return
	}
	if st := stateOf(ctx); st != nil {
		st.mu.Lock()
		st.panic, st.panicStack = value, stack
		st.mu.Unlock()
	}
}

// serveRequests wraps every request before the global stages: it assigns the
// request ID, wraps the response writer, recovers panics, resolves the zone,
// and reports the finished request.
func (r *Registry[M]) serveRequests(next http.Handler) http.Handler {
	cfg := r.cfg
	redactUnmatched := r.unmatchedPathPolicy() == UnmatchedPathRedact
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
		st := &requestState{start: start, conn: http.NewResponseController(w), id: id, clientIP: cfg.ClientIP.clientIP(req), path: req.URL.EscapedPath(), policy: cfg.Response}
		ctx := context.WithValue(req.Context(), requestKey{}, st)
		rw := &responseWriter{ResponseWriter: w, req: req, st: st, limit: cfg.ResponseBufferBytes}

		defer func() {
			p := recover()
			timedOut := st.timedOut()
			var stack []byte
			abort := false
			if p == nil && timedOut && rw.status == 0 && !rw.hijacked {
				// The handler gave up at its deadline without answering.
				// A response it did write stands, since the work may have
				// finished.
				resetHeaders(w.Header(), headers)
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
					recovered(rw, req.WithContext(ctx))
					if rw.status == 0 {
						rw.WriteHeader(http.StatusInternalServerError)
					}
				} else {
					abort = true
				}
			}
			if !abort {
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
				Path:              st.path,
				Zone:              st.zone,
				Route:             st.matched,
				Status:            status,
				Bytes:             rw.bytes,
				Duration:          time.Since(start),
				Hijacked:          rw.hijacked,
				Streamed:          rw.streamed,
				TimedOut:          timedOut,
				Encoding:          rw.encoding,
				UncompressedBytes: rw.uncompressedBytes(),
				RateLimited:       st.rateLimited,
				Panic:             p,
				Stack:             stack,
				Err:               st.err,
				Attrs:             st.attrs,
			}
			// A resolver or global stage can refuse even a valid secret
			// URL before the mux has a chance to identify its placeholders.
			if rec.Route == "" && (redactUnmatched || !st.routed && r.hasSecretParams) {
				rec.Path = "[redacted]"
			}
			if p == nil && st.panic != nil {
				rec.Panic, rec.Stack = st.panic, st.panicStack
			}
			st.mu.Unlock()
			switch {
			case cfg.Log != nil:
				cfg.Log.Write(ctx, rec)
			case rec.Stack != nil:
				// Without a log, a recovered panic still has to be reported,
				// where net/http would have reported it.
				slog.Default().LogAttrs(ctx, slog.LevelError,
					fmt.Sprintf("httpregistry: panic serving %s %s: %v", req.Method, rec.Path, rec.Panic),
					slog.String(RequestIDHeader, id), slog.String("stack", string(rec.Stack)))
			}
			if abort {
				// Abort the connection so a client never takes a truncated
				// response for a complete one. net/http does not log this.
				panic(http.ErrAbortHandler)
			}
		}()

		served := req.WithContext(ctx)
		if cfg.Zone != nil {
			var ok bool
			if served, ok = cfg.Zone.resolveZone(rw, served, st); !ok {
				return
			}
		}
		next.ServeHTTP(rw, served)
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
