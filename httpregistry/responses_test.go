package httpregistry_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/manifest/httpregistry"
	"github.com/stretchr/testify/require"
)

// capture records the last RequestRecord.
func capture(cfg *httpregistry.Config) *httpregistry.RequestRecord {
	var rec httpregistry.RequestRecord
	cfg.Log = &httpregistry.RequestLog{Name: "capture", Write: func(_ context.Context, r httpregistry.RequestRecord) { rec = r }}
	return &rec
}

// registryWith registers h at GET /{rest...} with the given response policy.
func registryWith(cfg httpregistry.Config, policy httpregistry.ResponsePolicy, h http.HandlerFunc) http.Handler {
	r := httpregistry.New(compiler, cfg)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/{rest...}", Metadata: metadata{Public: true}, Response: policy}, httpregistry.Custom(h))
	return r.Handler()
}

func TestBufferedResponseIsSentWhole(t *testing.T) {
	var cfg httpregistry.Config
	rec := capture(&cfg)
	w := httptest.NewRecorder()
	h := registryWith(cfg, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(rw, "hello")
		require.Zero(t, w.Body.Len(), "nothing reaches the client before the handler returns")
		rw.Header().Set("Set-Cookie", "late=yes") // still applies
	})
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	require.Equal(t, "hello", w.Body.String())
	require.Equal(t, "5", w.Header().Get("Content-Length"))
	require.Equal(t, "late=yes", w.Header().Get("Set-Cookie"))
	require.False(t, rec.Streamed)
	require.EqualValues(t, 5, rec.Bytes)

	// Statuses without a body get no Content-Length.
	h = registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) { rw.WriteHeader(204) })
	w = serve(h, httptest.NewRequest("GET", "/", nil))
	require.Equal(t, 204, w.Code)
	require.Empty(t, w.Header().Get("Content-Length"))
}

func TestPanicPartWayThroughBufferedResponse(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	h := serveAll(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[1,2,`)
		panic("boom")
	}))
	w := serve(h, httptest.NewRequest("GET", "/", nil))
	require.Equal(t, 500, w.Code)
	require.Equal(t, "Internal Server Error\n", w.Body.String(), "the partial body is discarded")
	rec := out.one(t)
	require.EqualValues(t, 500, rec["http.response.status_code"])
	require.Equal(t, "panic: boom", rec["error.message"])
}

func TestBufferedResponseSentEarly(t *testing.T) {
	t.Run("flush", func(t *testing.T) {
		var cfg httpregistry.Config
		rec := capture(&cfg)
		w := httptest.NewRecorder()
		h := registryWith(cfg, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(rw, "first ")
			rw.(http.Flusher).Flush()
			require.Equal(t, "first ", w.Body.String(), "a flush sends what was written")
			_, _ = io.WriteString(rw, "second")
		})
		h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		require.Equal(t, "first second", w.Body.String())
		require.Empty(t, w.Header().Get("Content-Length"))
		require.Equal(t, "private, no-cache", w.Header().Get("Cache-Control"), "the policy applies when sent early")
		require.True(t, rec.Streamed)
		require.EqualValues(t, 12, rec.Bytes)
	})

	t.Run("buffer limit", func(t *testing.T) {
		cfg := httpregistry.Config{ResponseBufferBytes: 4}
		rec := capture(&cfg)
		w := httptest.NewRecorder()
		h := registryWith(cfg, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(rw, "0123")
			require.Zero(t, w.Body.Len(), "up to the limit stays buffered")
			_, _ = io.WriteString(rw, "4")
			require.Equal(t, "01234", w.Body.String())
			_, _ = io.WriteString(rw, "56789")
		})
		h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		require.Equal(t, "0123456789", w.Body.String())
		require.Empty(t, w.Header().Get("Content-Length"))
		require.True(t, rec.Streamed)
	})
}

func TestStreamingEndpoint(t *testing.T) {
	var cfg httpregistry.Config
	rec := capture(&cfg)
	w := httptest.NewRecorder()
	h := registryWith(cfg, httpregistry.ResponsePolicy{Buffer: httpregistry.Streaming}, func(rw http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(rw, "now")
		require.Equal(t, "now", w.Body.String(), "a streaming response is written through")
	})
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	require.Empty(t, w.Header().Get("Content-Length"))
	require.Equal(t, "private, no-cache", w.Header().Get("Cache-Control"))
	require.True(t, rec.Streamed)

	// A panic after a streaming response started aborts the connection.
	h = registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{Buffer: httpregistry.Streaming}, func(rw http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(rw, "partial")
		panic("boom")
	})
	require.PanicsWithValue(t, http.ErrAbortHandler, func() { h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil)) })
}

// readerFromRecorder reports whether the registry handed ReadFrom through.
type readerFromRecorder struct {
	*httptest.ResponseRecorder
	used bool
}

func (r *readerFromRecorder) ReadFrom(src io.Reader) (int64, error) {
	r.used = true
	return io.Copy(r.ResponseRecorder, src)
}

func TestReadFrom(t *testing.T) {
	copyBody := func(rw http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(rw, struct{ io.Reader }{strings.NewReader("0123456789")}) // hides WriteTo
		require.NoError(t, err)
		require.EqualValues(t, 10, n)
	}
	for _, tc := range []struct {
		buffer httpregistry.BufferMode
		used   bool
	}{{httpregistry.Streaming, true}, {httpregistry.Buffered, false}} {
		w := &readerFromRecorder{ResponseRecorder: httptest.NewRecorder()}
		registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{Buffer: tc.buffer}, copyBody).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		require.Equal(t, "0123456789", w.Body.String(), tc.buffer)
		require.Equal(t, tc.used, w.used, "%s: sendfile is kept only when streaming", tc.buffer)
	}
}

func TestHijackAfterBufferedWrite(t *testing.T) {
	h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(rw, "x")
		_, _, err := http.NewResponseController(rw).Hijack()
		require.ErrorContains(t, err, "cannot hijack after writing a buffered response")
	})
	require.Equal(t, "x", serve(h, httptest.NewRequest("GET", "/", nil)).Body.String())
}

func TestCacheControl(t *testing.T) {
	fixed := httpregistry.ResponsePolicy{CacheControl: httpregistry.CacheControl{Mode: httpregistry.CacheFixed, Value: "no-store"}}
	handlerMode := httpregistry.ResponsePolicy{CacheControl: httpregistry.CacheControl{Mode: httpregistry.CacheHandler}}
	silent := func(http.ResponseWriter, *http.Request) {}
	sets := func(rw http.ResponseWriter, r *http.Request) { rw.Header().Set("Cache-Control", "max-age=60") }
	for _, tc := range []struct {
		name    string
		policy  httpregistry.ResponsePolicy
		handler http.HandlerFunc
		want    string
	}{
		{"default fills in", httpregistry.ResponsePolicy{}, silent, "private, no-cache"},
		{"default keeps the handler's", httpregistry.ResponsePolicy{}, sets, "max-age=60"},
		{"fixed replaces the handler's", fixed, sets, "no-store"},
		{"handler sets nothing", handlerMode, silent, ""},
		{"handler keeps the handler's", handlerMode, sets, "max-age=60"},
	} {
		w := serve(registryWith(httpregistry.Config{}, tc.policy, tc.handler), httptest.NewRequest("GET", "/", nil))
		require.Equal(t, tc.want, w.Header().Get("Cache-Control"), tc.name)
	}

	// A recovered panic's response gets the endpoint's policy.
	w := serve(registryWith(httpregistry.Config{}, fixed, func(http.ResponseWriter, *http.Request) { panic("boom") }), httptest.NewRequest("GET", "/", nil))
	require.Equal(t, 500, w.Code)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))

	// Responses no endpoint declared, such as ServeMux's 404, get the registry default.
	cfg := httpregistry.Config{Response: httpregistry.ResponsePolicy{CacheControl: httpregistry.CacheControl{Mode: httpregistry.CacheFixed, Value: "no-store"}}}
	r := httpregistry.New(compiler, cfg)
	w = serve(r.Handler(), httptest.NewRequest("GET", "/missing", nil))
	require.Equal(t, 404, w.Code)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
}

func TestResponsePolicyResolution(t *testing.T) {
	cfg := httpregistry.Config{Response: httpregistry.ResponsePolicy{CacheControl: httpregistry.CacheControl{Mode: httpregistry.CacheFixed, Value: "no-store"}}}
	r := httpregistry.New(compiler, cfg)
	ok := httpregistry.Custom(http.NotFoundHandler())
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/inherits"}, ok)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/streams", Response: httpregistry.ResponsePolicy{Buffer: httpregistry.Streaming}}, ok)
	inv := r.Inventory()

	noStore := httpregistry.CacheControl{Mode: httpregistry.CacheFixed, Value: "no-store"}
	require.Equal(t, httpregistry.ResponsePolicy{Buffer: httpregistry.Buffered, CacheControl: noStore, ETag: httpregistry.ETagContent}, inv.DefaultResponse,
		"Config fields left zero take the library defaults")
	require.Equal(t, inv.DefaultResponse, inv.Endpoints[0].Response)
	require.Equal(t, httpregistry.ResponsePolicy{Buffer: httpregistry.Streaming, CacheControl: noStore, ETag: httpregistry.ETagContent}, inv.Endpoints[1].Response,
		"fields are inherited one by one")
	require.EqualValues(t, 1<<20, inv.ResponseBufferBytes)

	zero := httpregistry.New(compiler, httpregistry.Config{}).Inventory()
	require.Equal(t, httpregistry.ResponsePolicy{
		Buffer:       httpregistry.Buffered,
		CacheControl: httpregistry.CacheControl{Mode: httpregistry.CacheDefault, Value: "private, no-cache"},
		ETag:         httpregistry.ETagContent,
	}, zero.DefaultResponse)
}

func TestResponsePolicyValidation(t *testing.T) {
	for policy, msg := range map[httpregistry.ResponsePolicy]string{
		{Buffer: "eventually"}: `httpregistry: unknown buffer mode "eventually"`,
		{ETag: "maybe"}:        `httpregistry: unknown etag mode "maybe"`,
		{CacheControl: httpregistry.CacheControl{Mode: "sometimes", Value: "x"}}:               `httpregistry: unknown cache control mode "sometimes"`,
		{CacheControl: httpregistry.CacheControl{Mode: httpregistry.CacheFixed}}:               "httpregistry: cache control mode fixed requires a value",
		{CacheControl: httpregistry.CacheControl{Mode: httpregistry.CacheDefault}}:             "httpregistry: cache control mode default requires a value",
		{CacheControl: httpregistry.CacheControl{Mode: httpregistry.CacheHandler, Value: "x"}}: "httpregistry: cache control mode handler takes no value",
		{CacheControl: httpregistry.CacheControl{Value: "no-store"}}:                           "httpregistry: cache control value requires a mode",
	} {
		require.PanicsWithValue(t, msg, func() {
			httpregistry.New(compiler, httpregistry.Config{}).Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/", Response: policy}, httpregistry.Custom(http.NotFoundHandler()))
		})
		require.PanicsWithValue(t, msg, func() { httpregistry.New(compiler, httpregistry.Config{Response: policy}) })
	}
	require.PanicsWithValue(t, "httpregistry: negative response buffer size", func() {
		httpregistry.New(compiler, httpregistry.Config{ResponseBufferBytes: -1})
	})
}

func TestSecondStatusIgnored(t *testing.T) {
	h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(201)
		rw.WriteHeader(500)
	})
	require.Equal(t, 201, serve(h, httptest.NewRequest("GET", "/", nil)).Code)
}

func TestContentETag(t *testing.T) {
	var cfg httpregistry.Config
	rec := capture(&cfg)
	h := registryWith(cfg, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		rw.Header().Set("Set-Cookie", "seen=yes")
		_, _ = io.WriteString(rw, `{"n":1}`)
	})
	w := serve(h, httptest.NewRequest("GET", "/", nil))
	etag := w.Header().Get("ETag")
	require.Regexp(t, `^"[A-Za-z0-9_-]{43}"$`, etag, "a strong SHA-256 ETag")
	require.Equal(t, etag, serve(h, httptest.NewRequest("GET", "/", nil)).Header().Get("ETag"), "the same body gives the same ETag")

	for _, inm := range []string{etag, "W/" + etag, `"other", ` + etag, "*", `"a" , W/"b",` + etag} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("If-None-Match", inm)
		w := serve(h, req)
		require.Equal(t, 304, w.Code, inm)
		require.Empty(t, w.Body.String(), inm)
		require.Equal(t, etag, w.Header().Get("ETag"), inm)
		require.Equal(t, "private, no-cache", w.Header().Get("Cache-Control"), inm)
		require.Equal(t, "seen=yes", w.Header().Get("Set-Cookie"), inm)
		require.Empty(t, w.Header().Get("Content-Type"), inm)
		require.Empty(t, w.Header().Get("Content-Length"), inm)
		require.EqualValues(t, 304, rec.Status, inm)
		require.Zero(t, rec.Bytes, inm)
	}

	// Several field lines are one list.
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Add("If-None-Match", `"other"`)
	req.Header.Add("If-None-Match", etag)
	require.Equal(t, 304, serve(h, req).Code)

	// A malformed element ends the whole list, across field lines.
	req = httptest.NewRequest("GET", "/", nil)
	req.Header.Add("If-None-Match", `"a b"`)
	req.Header.Add("If-None-Match", etag)
	require.Equal(t, 200, serve(h, req).Code)

	for _, inm := range []string{`"other"`, `W/"other"`, strings.Trim(etag, `"`), "junk " + etag, `"unterminated`, `"a b", ` + etag} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("If-None-Match", inm)
		w := serve(h, req)
		require.Equal(t, 200, w.Code, inm)
		require.Equal(t, `{"n":1}`, w.Body.String(), inm)
	}
}

func TestContentETagOnlyForWholeGETOK(t *testing.T) {
	body := func(status int) http.HandlerFunc {
		return func(rw http.ResponseWriter, r *http.Request) {
			rw.WriteHeader(status)
			_, _ = io.WriteString(rw, "body")
		}
	}
	for _, tc := range []struct {
		name    string
		policy  httpregistry.ResponsePolicy
		method  string
		handler http.HandlerFunc
	}{
		{"not 200", httpregistry.ResponsePolicy{}, "GET", body(201)},
		{"error", httpregistry.ResponsePolicy{}, "GET", body(404)},
		{"POST", httpregistry.ResponsePolicy{}, "POST", body(200)},
		{"streaming", httpregistry.ResponsePolicy{Buffer: httpregistry.Streaming}, "GET", body(200)},
		{"flushed", httpregistry.ResponsePolicy{}, "GET", func(rw http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(rw, "body")
			rw.(http.Flusher).Flush()
		}},
	} {
		r := httpregistry.New(compiler, httpregistry.Config{})
		var ran bool
		handler := func(rw http.ResponseWriter, r *http.Request) { ran = true; tc.handler(rw, r) }
		r.Handle(httpregistry.Spec[metadata]{Method: tc.method, Path: "/", Metadata: metadata{Public: true}, Response: tc.policy}, httpregistry.Custom(http.HandlerFunc(handler)))
		req := httptest.NewRequest(tc.method, "/", nil)
		req.Header.Set("If-None-Match", "*")
		w := serve(r.Handler(), req)
		require.True(t, ran, tc.name)
		require.Empty(t, w.Header().Get("ETag"), tc.name)
		require.NotEqual(t, 304, w.Code, tc.name)
	}

	// Handler mode adds no ETag; "*" still matches a 200, as RFC 9110 says.
	h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{ETag: httpregistry.ETagHandler}, body(200))
	w := serve(h, httptest.NewRequest("GET", "/", nil))
	require.Equal(t, 200, w.Code)
	require.Empty(t, w.Header().Get("ETag"))
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("If-None-Match", "*")
	require.Equal(t, 304, serve(h, req).Code)

	// A HEAD whose handler writes nothing gets no ETag or Content-Length.
	h = registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, func(http.ResponseWriter, *http.Request) {})
	w = serve(h, httptest.NewRequest("HEAD", "/", nil))
	require.Empty(t, w.Header().Get("ETag"))
	require.Empty(t, w.Header().Get("Content-Length"))

	// A HEAD whose handler writes the GET body gets the GET's ETag.
	h = registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, body(200))
	require.Equal(t,
		serve(h, httptest.NewRequest("GET", "/", nil)).Header().Get("ETag"),
		serve(h, httptest.NewRequest("HEAD", "/", nil)).Header().Get("ETag"))
}

func TestHandlerETag(t *testing.T) {
	for _, mode := range []httpregistry.ETagMode{httpregistry.ETagContent, httpregistry.ETagHandler} {
		h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{ETag: mode}, func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("ETag", `W/"v7"`)
			_, _ = io.WriteString(rw, "body")
		})
		w := serve(h, httptest.NewRequest("GET", "/", nil))
		require.Equal(t, `W/"v7"`, w.Header().Get("ETag"), "%s: the handler's ETag is kept", mode)

		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("If-None-Match", `"v7"`)
		require.Equal(t, 304, serve(h, req).Code, "%s: weak comparison", mode)
	}
}
