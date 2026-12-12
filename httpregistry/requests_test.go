package httpregistry_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/manifest/httpregistry"
	"github.com/stretchr/testify/require"
)

type logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logs) records(t *testing.T) []map[string]any {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]any
	for line := range strings.Lines(l.buf.String()) {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &m))
		out = append(out, m)
	}
	return out
}

func (l *logs) one(t *testing.T) map[string]any {
	t.Helper()
	records := l.records(t)
	require.Len(t, records, 1)
	return records[0]
}

func newLogger(level slog.Level) (*slog.Logger, *logs) {
	l := &logs{}
	return slog.New(slog.NewJSONHandler(l, &slog.HandlerOptions{Level: level})), l
}

// serveAll registers h for every path under GET and POST, so its route is
// "/{rest...}".
func serveAll(cfg httpregistry.Config, h http.Handler) http.Handler {
	r := httpregistry.New(compiler, cfg)
	for _, m := range []string{"GET", "POST"} {
		r.Handle(httpregistry.Spec[metadata]{Method: m, Path: "/{rest...}", Metadata: metadata{Public: true}}, httpregistry.Custom(h))
	}
	return r.Handler()
}

func slogConfig(level slog.Level) (httpregistry.Config, *logs) {
	logger, out := newLogger(level)
	return httpregistry.Config{Log: httpregistry.SlogLog(logger)}, out
}

func serve(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestSlogLogWritesOneRecordPerRequest(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	h := serveAll(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello")
	}))
	r := httptest.NewRequest("GET", "/items/7?token=secret", nil)
	r.RemoteAddr = "192.0.2.1:1234"
	r.Header.Set("User-Agent", "test-agent")
	w := serve(h, r)

	require.Equal(t, 200, w.Code)
	rec := out.one(t)
	require.Equal(t, "INFO", rec["level"])
	require.Equal(t, "GET", rec["http.request.method"])
	require.Equal(t, "/items/7", rec["url.path"])
	require.Equal(t, "/{rest...}", rec["http.route"])
	require.Equal(t, "192.0.2.1", rec["client.ip"])
	require.Equal(t, "test-agent", rec["user_agent.original"])
	require.EqualValues(t, 200, rec["http.response.status_code"])
	require.EqualValues(t, 5, rec["http.response.body.bytes"])
	require.Contains(t, rec, "event.duration")
	require.Equal(t, w.Header().Get(httpregistry.RequestIDHeader), rec["request_id"])
	require.True(t, strings.HasPrefix(rec["msg"].(string), "GET /items/7 => HTTP 200 ("), rec["msg"])
	require.NotContains(t, out.buf.String(), "secret", "the query string is never logged")
}

func TestSlogLogClientIPAndUnmatched(t *testing.T) {
	logger, out := newLogger(slog.LevelInfo)
	r := httpregistry.New(compiler, httpregistry.Config{
		Log:      httpregistry.SlogLog(logger),
		ClientIP: httpregistry.ClientIPConfig{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}},
	})
	h := r.Handler()
	req := httptest.NewRequest("GET", "/missing", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	serve(h, req)
	rec := out.one(t)
	require.Equal(t, "203.0.113.9", rec["client.ip"])
	require.EqualValues(t, 404, rec["http.response.status_code"])
	require.Equal(t, "WARN", rec["level"])
	require.NotContains(t, rec, "http.route", "unmatched requests have no route")
	require.Panics(t, func() { httpregistry.SlogLog(nil) })
}

func TestHandlerThatWritesNothingIs200(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	serve(serveAll(cfg, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})), httptest.NewRequest("GET", "/", nil))
	require.EqualValues(t, 200, out.one(t)["http.response.status_code"])
}

func TestRecordContents(t *testing.T) {
	var got httpregistry.RequestRecord
	var gotCtx context.Context
	cfg := httpregistry.Config{Log: &httpregistry.RequestLog{Name: "capture", Write: func(ctx context.Context, rec httpregistry.RequestRecord) {
		got, gotCtx = rec, ctx
	}}}
	failure := errors.New("bad input")
	h := serveAll(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpregistry.AddLogAttrs(r.Context(), slog.String("user_id", "u1"))
		httpregistry.SetLogError(r.Context(), failure)
		w.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(w, "abc")
	}))
	req := httptest.NewRequest("POST", "/items/7", nil)
	w := serve(h, req)
	require.Same(t, req, got.Request, "the record carries the request as received")
	require.Equal(t, w.Header().Get(httpregistry.RequestIDHeader), got.ID)
	require.Equal(t, got.ID, httpregistry.RequestID(gotCtx), "Write can read the registry's request state")
	require.Equal(t, "/{rest...}", got.Route)
	require.Equal(t, http.StatusTeapot, got.Status)
	require.EqualValues(t, 3, got.Bytes)
	require.Positive(t, got.Duration)
	require.False(t, got.Hijacked)
	require.Nil(t, got.Panic)
	require.Nil(t, got.Stack)
	require.Same(t, failure, got.Err)
	require.Equal(t, []slog.Attr{slog.String("user_id", "u1")}, got.Attrs)
}

func TestRequestLogContext(t *testing.T) {
	type traceKey struct{}
	deadline := time.Now().Add(time.Hour)
	incoming, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	incoming = context.WithValue(incoming, traceKey{}, "incoming")
	stage := httpregistry.Stage{Name: "trace", Wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := context.WithValue(r.Context(), traceKey{}, "stage")
			httpregistry.AddLogAttrs(ctx, slog.String("tenant", ctx.Value(tenantKey{}).(string)))
			if r.URL.Path == "/refused" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}}
	var statuses []int
	log := &httpregistry.RequestLog{Name: "capture", Write: func(ctx context.Context, rec httpregistry.RequestRecord) {
		statuses = append(statuses, rec.Status)
		require.Equal(t, "incoming", ctx.Value(traceKey{}))
		require.Nil(t, ctx.Value(tenantKey{}))
		got, _ := ctx.Deadline()
		require.Equal(t, deadline, got)
		require.Equal(t, incoming.Err(), ctx.Err())
		require.Equal(t, rec.ID, httpregistry.RequestID(ctx))
		require.Equal(t, rec.ClientIP, httpregistry.ClientIP(ctx))
		require.Equal(t, "shop", rec.Zone)
		require.Equal(t, []slog.Attr{slog.String("tenant", "a.shop.test")}, rec.Attrs)
	}}
	reg := httpregistry.New(compiler, httpregistry.Config{Zone: hostZones(), Stages: []httpregistry.Stage{stage}, Log: log})
	reg.Handle(zoned("GET", "/", "shop"), httpregistry.Custom(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "stage", r.Context().Value(traceKey{}))
		require.Equal(t, "a.shop.test", r.Context().Value(tenantKey{}))
		endpointDeadline, hasDeadline := r.Context().Deadline()
		require.True(t, hasDeadline)
		require.True(t, endpointDeadline.Before(deadline))
		w.WriteHeader(http.StatusNoContent)
	})))
	h := reg.Handler()
	serve(h, httptest.NewRequestWithContext(incoming, "GET", "http://a.shop.test/", nil))
	cancel()
	serve(h, httptest.NewRequestWithContext(incoming, "GET", "http://a.shop.test/refused", nil))
	require.Equal(t, []int{http.StatusNoContent, http.StatusForbidden}, statuses)
}

func TestRequestID(t *testing.T) {
	var inStage, inHandler string
	stage := httpregistry.Stage{Name: "see-id", Wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			inStage = httpregistry.RequestID(r.Context())
			next.ServeHTTP(w, r)
		})
	}}
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { inHandler = httpregistry.RequestID(r.Context()) })

	t.Run("generated without any configuration", func(t *testing.T) {
		h := serveAll(httpregistry.Config{Stages: []httpregistry.Stage{stage}}, inner)
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set(httpregistry.RequestIDHeader, "from-client")
		first := serve(h, r).Header().Get(httpregistry.RequestIDHeader)
		require.NotEmpty(t, first)
		require.NotEqual(t, "from-client", first, "an incoming ID is ignored by default")
		require.Equal(t, first, inStage, "global stages see the ID")
		require.Equal(t, first, inHandler)
		require.NotEqual(t, first, serve(h, httptest.NewRequest("GET", "/", nil)).Header().Get(httpregistry.RequestIDHeader))
	})

	t.Run("trusted incoming", func(t *testing.T) {
		h := serveAll(httpregistry.Config{RequestID: httpregistry.RequestIDConfig{TrustIncoming: true}}, inner)
		for id, accepted := range map[string]bool{
			"abc-123_x.y:z":         true,
			"":                      false,
			strings.Repeat("a", 64): true,
			strings.Repeat("a", 65): false,
			"has space":             false,
			"line\nbreak":           false,
			"ünicode":               false,
		} {
			r := httptest.NewRequest("GET", "/", nil)
			if id != "" {
				r.Header[httpregistry.RequestIDHeader] = []string{id}
			}
			got := serve(h, r).Header().Get(httpregistry.RequestIDHeader)
			require.Equal(t, accepted, got == id, "id %q", id)
			require.NotEmpty(t, got)
		}
		r := httptest.NewRequest("GET", "/", nil)
		r.Header[httpregistry.RequestIDHeader] = []string{"one", "two"}
		got := serve(h, r).Header().Get(httpregistry.RequestIDHeader)
		require.NotContains(t, []string{"one", "two"}, got, "a repeated header is not trusted")
	})

	require.Empty(t, httpregistry.RequestID(t.Context()))
}

func TestAddLogAttrsAndSetLogError(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	h := serveAll(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpregistry.AddLogAttrs(r.Context(), slog.String("user_id", "u1"))
		var wg sync.WaitGroup
		for i := range 10 {
			wg.Go(func() { httpregistry.AddLogAttrs(r.Context(), slog.Int(fmt.Sprintf("worker_%d", i), i)) })
		}
		wg.Wait()
		require.Nil(t, httpregistry.SetLogError(r.Context(), nil))
		httpregistry.SetLogError(r.Context(), errors.New("first"))
		err := errors.New("bad input")
		require.Same(t, err, httpregistry.SetLogError(r.Context(), err))
		w.WriteHeader(http.StatusBadRequest)
	}))
	serve(h, httptest.NewRequest("POST", "/", nil))
	rec := out.one(t)
	require.Equal(t, "u1", rec["user_id"])
	for i := range 10 {
		require.EqualValues(t, i, rec[fmt.Sprintf("worker_%d", i)])
	}
	require.Equal(t, "bad input", rec["error"], "the last SetLogError wins")
	require.Equal(t, "WARN", rec["level"])

	// Outside the registry both are no-ops.
	httpregistry.AddLogAttrs(t.Context(), slog.String("k", "v"))
	err := errors.New("x")
	require.Same(t, err, httpregistry.SetLogError(t.Context(), err))
}

func TestSlogLevels(t *testing.T) {
	for status, level := range map[int]string{
		200: "INFO", 302: "INFO", 404: "WARN", 429: "INFO", 500: "ERROR", 503: "ERROR",
	} {
		cfg, out := slogConfig(slog.LevelDebug)
		serve(serveAll(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) })), httptest.NewRequest("GET", "/", nil))
		require.Equal(t, level, out.one(t)["level"], "status %d", status)
	}
	cfg, out := slogConfig(slog.LevelWarn)
	serve(serveAll(cfg, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})), httptest.NewRequest("GET", "/", nil))
	require.Empty(t, out.records(t), "the logger's level filters records")
}

func TestPanicBeforeResponse(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	h := serveAll(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "half=done")
		w.Header().Set("Content-Type", "application/json")
		panic("boom")
	}))
	w := serve(h, httptest.NewRequest("GET", "/", nil))

	require.Equal(t, 500, w.Code)
	require.Equal(t, "Internal Server Error\n", w.Body.String())
	require.Empty(t, w.Header().Get("Set-Cookie"), "headers the handler set are dropped")
	require.Equal(t, "text/plain; charset=utf-8", w.Header().Get("Content-Type"))
	require.NotEmpty(t, w.Header().Get(httpregistry.RequestIDHeader), "the request ID survives")
	rec := out.one(t)
	require.Equal(t, "ERROR", rec["level"])
	require.EqualValues(t, 500, rec["http.response.status_code"])
	require.Equal(t, "panic: boom", rec["error.message"])
	require.Contains(t, rec["error.stack_trace"], "httpregistry_test.TestPanicBeforeResponse")
}

func TestPanicInGlobalStageIsRecovered(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	cfg.Stages = []httpregistry.Stage{{Name: "broken", Wrap: func(http.Handler) http.Handler {
		return http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("stage") })
	}}}
	w := serve(httpregistry.New(compiler, cfg).Handler(), httptest.NewRequest("GET", "/missing", nil))
	require.Equal(t, 500, w.Code)
	require.Equal(t, "panic: stage", out.one(t)["error.message"])
}

func TestCustomRecovered(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	cfg.Recovered = func(w http.ResponseWriter, r *http.Request) {
		require.NotEmpty(t, httpregistry.RequestID(r.Context()))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"internal"}`)
	}
	panics := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })
	w := serve(serveAll(cfg, panics), httptest.NewRequest("GET", "/", nil))
	require.Equal(t, 503, w.Code)
	require.Equal(t, `{"error":"internal"}`, w.Body.String())
	require.EqualValues(t, 503, out.one(t)["http.response.status_code"])

	// A Recovered that writes nothing still produces a 500.
	cfg, out = slogConfig(slog.LevelInfo)
	cfg.Recovered = func(http.ResponseWriter, *http.Request) {}
	require.Equal(t, 500, serve(serveAll(cfg, panics), httptest.NewRequest("GET", "/", nil)).Code)
	require.EqualValues(t, 500, out.one(t)["http.response.status_code"])
}

func TestPanicWithoutLogGoesToDefaultLogger(t *testing.T) {
	logger, out := newLogger(slog.LevelInfo)
	previous := slog.Default()
	slog.SetDefault(logger)
	defer slog.SetDefault(previous)

	h := serveAll(httpregistry.Config{}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/panic" {
			panic("boom")
		}
	}))
	serve(h, httptest.NewRequest("GET", "/fine", nil))
	require.Empty(t, out.records(t), "without a log, ordinary requests are not logged")
	w := serve(h, httptest.NewRequest("GET", "/panic", nil))
	require.Equal(t, 500, w.Code)
	rec := out.one(t)
	require.Equal(t, "ERROR", rec["level"])
	require.Equal(t, "httpregistry: panic serving GET /panic: boom", rec["msg"])
	require.Equal(t, w.Header().Get(httpregistry.RequestIDHeader), rec[httpregistry.RequestIDHeader])
	require.Contains(t, rec["stack"], "TestPanicWithoutLogGoesToDefaultLogger")
}

func TestPanicAfterResponseStartedAborts(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	h := serveAll(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "partial")
		w.(http.Flusher).Flush() // sends the buffered response
		panic("boom")
	}))
	w := httptest.NewRecorder()
	require.PanicsWithValue(t, http.ErrAbortHandler, func() { h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil)) })
	require.Equal(t, "partial", w.Body.String())
	rec := out.one(t)
	require.Equal(t, "ERROR", rec["level"])
	require.EqualValues(t, 200, rec["http.response.status_code"])
	require.Equal(t, "panic: boom", rec["error.message"])
	require.Contains(t, rec, "error.stack_trace")
}

func TestAbortHandlerPanicPassesThrough(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	h := serveAll(cfg, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	w := httptest.NewRecorder()
	require.PanicsWithValue(t, http.ErrAbortHandler, func() { h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil)) })
	require.Empty(t, w.Body.String(), "no response is written")
	rec := out.one(t)
	require.Equal(t, "WARN", rec["level"])
	require.EqualValues(t, 0, rec["http.response.status_code"])
	require.NotContains(t, rec, "error.stack_trace")
}

func TestWriterKeepsOptionalInterfaces(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	h := serveAll(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, ok := w.(io.ReaderFrom)
		require.True(t, ok)
		n, err := io.Copy(w, strings.NewReader("0123456789"))
		require.NoError(t, err)
		require.EqualValues(t, 10, n)
		w.(http.Flusher).Flush()
		require.NoError(t, http.NewResponseController(w).Flush())
	}))
	w := serve(h, httptest.NewRequest("GET", "/", nil))
	require.True(t, w.Flushed)
	require.Equal(t, "0123456789", w.Body.String())
	require.EqualValues(t, 10, out.one(t)["http.response.body.bytes"])
}

func TestInformationalStatusIsNotFinal(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	serve(serveAll(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusCreated)
	})), httptest.NewRequest("POST", "/", nil))
	require.EqualValues(t, 201, out.one(t)["http.response.status_code"])
}

// signalDone closes done once h returns, even by panicking. srv.Close does not
// wait for handlers of hijacked connections.
func signalDone(h http.Handler, done chan struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		h.ServeHTTP(w, r)
	})
}

func TestHijackedConnection(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	done := make(chan struct{})
	srv := httptest.NewServer(signalDone(serveAll(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		require.NoError(t, err)
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
		require.NoError(t, buf.Flush())
	})), done))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, 204, resp.StatusCode)
	<-done
	rec := out.one(t)
	require.Equal(t, true, rec["http.hijacked"])
	require.EqualValues(t, 0, rec["http.response.status_code"])
}

func TestPanicAfterHijackAborts(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	var recovered atomic.Bool
	cfg.Recovered = func(http.ResponseWriter, *http.Request) { recovered.Store(true) }
	done := make(chan struct{})
	srv := httptest.NewServer(signalDone(serveAll(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		require.NoError(t, err)
		defer conn.Close()
		panic("boom")
	})), done))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	if err == nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err, "the client sees no response")
	<-done
	rec := out.one(t)
	require.Equal(t, "ERROR", rec["level"])
	require.Equal(t, "panic: boom", rec["error.message"])
	require.Equal(t, true, rec["http.hijacked"])
	require.False(t, recovered.Load(), "no recovery response is written to a hijacked connection")
}

func TestRequestConfigInventoryAndValidation(t *testing.T) {
	data, err := json.Marshal(httpregistry.New(compiler, httpregistry.Config{}).Inventory())
	require.NoError(t, err)
	require.Contains(t, string(data), `"recovered":"default","timed_out":"default","request_id":{"trust_incoming":false},"client_ip":{"trusted_proxies":[]},"cross_origin":{"trusted_origins":[],"denied":"default"}`)
	require.NotContains(t, string(data), "request_log")

	cfg, _ := slogConfig(slog.LevelInfo)
	cfg.Recovered = func(http.ResponseWriter, *http.Request) {}
	cfg.TimedOut = func(http.ResponseWriter, *http.Request) {}
	cfg.RequestID.TrustIncoming = true
	data, err = json.Marshal(httpregistry.New(compiler, cfg).Inventory())
	require.NoError(t, err)
	require.Contains(t, string(data), `"request_log":"slog","unmatched_path_policy":"log","recovered":"custom","timed_out":"custom","request_id":{"trust_incoming":true}`)

	write := func(context.Context, httpregistry.RequestRecord) {}
	require.PanicsWithValue(t, "httpregistry: request log name and function are required", func() {
		httpregistry.New(compiler, httpregistry.Config{Log: &httpregistry.RequestLog{Write: write}})
	})
	require.PanicsWithValue(t, "httpregistry: request log name and function are required", func() {
		httpregistry.New(compiler, httpregistry.Config{Log: &httpregistry.RequestLog{Name: "x"}})
	})
	log := &httpregistry.RequestLog{Name: "mine", Write: write}
	r := httpregistry.New(compiler, httpregistry.Config{Log: log})
	log.Name = "changed after New"
	require.Equal(t, "mine", r.Inventory().RequestLog, "New keeps its own copy")
}
