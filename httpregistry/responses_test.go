package httpregistry_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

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
		var cfg httpregistry.Config
		rec := capture(&cfg)
		w := &readerFromRecorder{ResponseRecorder: httptest.NewRecorder()}
		registryWith(cfg, httpregistry.ResponsePolicy{Buffer: tc.buffer}, copyBody).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		require.Equal(t, "0123456789", w.Body.String(), tc.buffer)
		require.EqualValues(t, 10, rec.Bytes, tc.buffer)
		require.Equal(t, tc.used, w.used, "%s: sendfile is kept only when streaming", tc.buffer)
	}
}

func TestReadFromBeforeFirstByte(t *testing.T) {
	for _, mode := range []httpregistry.BufferMode{httpregistry.Buffered, httpregistry.Streaming} {
		for _, tc := range []struct {
			name   string
			src    io.Reader
			err    error
			status int
			body   string
		}{
			{"read error", errReader{}, errRead, http.StatusServiceUnavailable, "unavailable\n"},
			{"empty", struct{ io.Reader }{strings.NewReader("")}, nil, http.StatusNoContent, ""},
		} {
			t.Run(string(mode)+"/"+tc.name, func(t *testing.T) {
				var cfg httpregistry.Config
				rec := capture(&cfg)
				h := registryWith(cfg, httpregistry.ResponsePolicy{Buffer: mode}, func(rw http.ResponseWriter, r *http.Request) {
					n, err := io.Copy(rw, tc.src)
					require.Zero(t, n)
					require.ErrorIs(t, err, tc.err)
					rw.Header().Set("X-After-Copy", "yes")
					if err != nil {
						http.Error(rw, "unavailable", http.StatusServiceUnavailable)
						return
					}
					rw.WriteHeader(http.StatusNoContent)
				})
				w := &readerFromRecorder{ResponseRecorder: httptest.NewRecorder()}
				h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
				require.Equal(t, tc.status, w.Code)
				require.Equal(t, "yes", w.Result().Header.Get("X-After-Copy"))
				require.Equal(t, tc.body, w.Body.String())
				require.Equal(t, tc.status, rec.Status)
				require.EqualValues(t, len(tc.body), rec.Bytes)
			})
		}
	}
}

func TestStreamingReadFromDataAndError(t *testing.T) {
	for _, body := range []string{"x", "longer than one byte"} {
		var cfg httpregistry.Config
		rec := capture(&cfg)
		h := registryWith(cfg, httpregistry.ResponsePolicy{Buffer: httpregistry.Streaming}, func(rw http.ResponseWriter, r *http.Request) {
			// The source returns the error in the same read as the last byte.
			src := iotest.DataErrReader(io.MultiReader(strings.NewReader(body), errReader{}))
			n, err := io.Copy(rw, src)
			require.ErrorIs(t, err, errRead)
			require.EqualValues(t, len(body), n)
		})
		w := &readerFromRecorder{ResponseRecorder: httptest.NewRecorder()}
		h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		require.Equal(t, body, w.Body.String())
		require.Equal(t, http.StatusOK, rec.Status)
		require.EqualValues(t, len(body), rec.Bytes)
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
	gzip6 := httpregistry.Compression{Mode: httpregistry.CompressGzip, Level: 6}
	security := httpregistry.DefaultSecurityHeaders()
	require.Equal(t, httpregistry.ResponsePolicy{Buffer: httpregistry.Buffered, CacheControl: noStore, ETag: httpregistry.ETagContent, Compress: gzip6, SecurityHeaders: security}, inv.DefaultResponse,
		"Config fields left zero take the library defaults")
	require.Equal(t, inv.DefaultResponse, inv.Endpoints[0].Response)
	require.Equal(t, httpregistry.ResponsePolicy{Buffer: httpregistry.Streaming, CacheControl: noStore, ETag: httpregistry.ETagContent, Compress: gzip6, SecurityHeaders: security}, inv.Endpoints[1].Response,
		"fields are inherited one by one")
	require.EqualValues(t, 1<<20, inv.ResponseBufferBytes)

	zero := httpregistry.New(compiler, httpregistry.Config{}).Inventory()
	require.Equal(t, httpregistry.ResponsePolicy{
		Buffer:       httpregistry.Buffered,
		CacheControl: httpregistry.CacheControl{Mode: httpregistry.CacheDefault, Value: "private, no-cache"},
		ETag:         httpregistry.ETagContent,
		Compress:     httpregistry.Compression{Mode: httpregistry.CompressGzip, Level: 6},
		SecurityHeaders: httpregistry.SecurityHeaders{
			Mode:                      httpregistry.SecurityFixed,
			ContentTypeOptions:        "nosniff",
			ContentSecurityPolicy:     "default-src 'none'; frame-ancestors 'none'",
			ReferrerPolicy:            "no-referrer",
			CrossOriginResourcePolicy: "same-origin",
		},
	}, zero.DefaultResponse)
}

func TestResponsePolicyValidation(t *testing.T) {
	for policy, msg := range map[httpregistry.ResponsePolicy]string{
		{Buffer: "eventually"}: `httpregistry: unknown buffer mode "eventually"`,
		{ETag: "maybe"}:        `httpregistry: unknown etag mode "maybe"`,
		{Compress: httpregistry.Compression{Mode: "zip"}}:                                      `httpregistry: unknown compress mode "zip"`,
		{Compress: httpregistry.Compression{Mode: httpregistry.CompressGzip, Level: 10}}:       "httpregistry: gzip level 10 is outside 1 to 9",
		{Compress: httpregistry.Compression{Mode: httpregistry.CompressGzip, Level: -1}}:       "httpregistry: gzip level -1 is outside 1 to 9",
		{Compress: httpregistry.Compression{Level: 4}}:                                         "httpregistry: compression level requires a mode",
		{Compress: httpregistry.Compression{Mode: httpregistry.CompressOff, Level: 1}}:         "httpregistry: compress mode off takes no level",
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

func TestInvalidStatusRecovered(t *testing.T) {
	for _, mode := range []httpregistry.BufferMode{httpregistry.Buffered, httpregistry.Streaming} {
		for _, code := range []int{-1, 0, 99, 1000} {
			t.Run(string(mode)+"/"+strconv.Itoa(code), func(t *testing.T) {
				cfg, out := slogConfig(slog.LevelInfo)
				h := registryWith(cfg, httpregistry.ResponsePolicy{Buffer: mode}, func(rw http.ResponseWriter, r *http.Request) {
					rw.Header().Set("Set-Cookie", "half=done")
					rw.WriteHeader(code)
				})
				w := httptest.NewRecorder()
				require.NotPanics(t, func() { h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil)) })
				require.Equal(t, http.StatusInternalServerError, w.Code)
				require.Equal(t, "Internal Server Error\n", w.Body.String())
				require.Empty(t, w.Result().Header.Get("Set-Cookie"))
				rec := out.one(t)
				require.EqualValues(t, w.Code, rec["http.response.status_code"])
				require.Equal(t, "panic: invalid WriteHeader code "+strconv.Itoa(code), rec["error.message"])
				require.Contains(t, rec["error.stack_trace"], "TestInvalidStatusRecovered")
			})
		}
	}
}

func TestSecondStatusIgnored(t *testing.T) {
	for _, first := range []int{http.StatusCreated, 999} {
		h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
			rw.WriteHeader(first)
			rw.WriteHeader(500)
			rw.WriteHeader(1000)
			rw.WriteHeader(99)
			rw.WriteHeader(http.StatusEarlyHints)
		})
		require.Equal(t, first, serve(h, httptest.NewRequest("GET", "/", nil)).Code)
	}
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

var jsonBody = `{"items":[` + strings.Repeat(`"abcdefgh",`, 200) + `"end"]}`

func jsonHandler(rw http.ResponseWriter, r *http.Request) {
	rw.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(rw, jsonBody)
}

func gunzip(t *testing.T, b []byte) string {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	require.NoError(t, err)
	out, err := io.ReadAll(zr)
	require.NoError(t, err)
	return string(out)
}

func gzipRequest(method string) *http.Request {
	req := httptest.NewRequest(method, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	return req
}

func TestGzip(t *testing.T) {
	var cfg httpregistry.Config
	rec := capture(&cfg)
	h := registryWith(cfg, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Length", strconv.Itoa(len(jsonBody)))
		rw.Header().Set("Accept-Ranges", "bytes")
		jsonHandler(rw, r)
	})

	plain := serve(h, httptest.NewRequest("GET", "/", nil))
	require.Equal(t, jsonBody, plain.Body.String())
	require.Empty(t, plain.Header().Get("Content-Encoding"))
	require.Equal(t, "Accept-Encoding", plain.Header().Get("Vary"), "an uncompressed response still varies")
	require.Equal(t, "bytes", plain.Header().Get("Accept-Ranges"))
	require.Empty(t, rec.Encoding)
	require.EqualValues(t, len(jsonBody), rec.UncompressedBytes)
	etag := plain.Header().Get("ETag")

	w := serve(h, gzipRequest("GET"))
	require.Equal(t, "gzip", w.Header().Get("Content-Encoding"))
	require.Equal(t, "application/json", w.Header().Get("Content-Type"))
	require.Equal(t, strconv.Itoa(w.Body.Len()), w.Header().Get("Content-Length"), "the handler's length is replaced")
	require.Less(t, w.Body.Len(), len(jsonBody))
	require.Equal(t, jsonBody, gunzip(t, w.Body.Bytes()))
	require.Equal(t, []string{"Accept-Encoding"}, w.Header().Values("Vary"))
	require.Empty(t, w.Header().Get("Accept-Ranges"))
	gzETag := "W/" + strings.TrimSuffix(etag, `"`) + `-gzip"`
	require.Equal(t, gzETag, w.Header().Get("ETag"))
	require.Equal(t, "gzip", rec.Encoding)
	require.EqualValues(t, w.Body.Len(), rec.Bytes)
	require.EqualValues(t, len(jsonBody), rec.UncompressedBytes)

	// Only the ETag of the representation chosen for this request
	// revalidates, so a 304 always confirms what the client holds.
	for _, tc := range []struct {
		inm  string
		gzip bool
		want int
	}{
		{gzETag, true, 304},
		{strings.TrimPrefix(gzETag, "W/"), true, 304}, // weak comparison
		{etag, false, 304},
		{etag, true, 200},
		{gzETag, false, 200},
	} {
		req := httptest.NewRequest("GET", "/", nil)
		if tc.gzip {
			req = gzipRequest("GET")
		}
		req.Header.Set("If-None-Match", tc.inm)
		w := serve(h, req)
		require.Equal(t, tc.want, w.Code, tc)
		require.Equal(t, "Accept-Encoding", w.Header().Get("Vary"), tc)
		wantETag := etag
		if tc.gzip {
			wantETag = gzETag
		}
		require.Equal(t, wantETag, w.Header().Get("ETag"), tc)
		if tc.want == 304 {
			require.Empty(t, w.Body.Bytes(), tc)
			require.Empty(t, w.Header().Get("Content-Encoding"), tc)
			require.Empty(t, rec.Encoding, tc)
		}
	}

	// HEAD gets the GET's headers.
	head := serve(h, gzipRequest("HEAD"))
	require.Equal(t, "gzip", head.Header().Get("Content-Encoding"))
	require.Equal(t, w.Header().Get("Content-Length"), head.Header().Get("Content-Length"))
	require.Equal(t, gzETag, head.Header().Get("ETag"))
}

func TestGzipETagForms(t *testing.T) {
	for _, tc := range []struct{ set, want string }{
		{`W/"v1"`, `W/"v1"`},
		{`"v1"`, `W/"v1-gzip"`},
	} {
		h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{ETag: httpregistry.ETagHandler}, func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("ETag", tc.set)
			jsonHandler(rw, r)
		})
		require.Equal(t, tc.want, serve(h, gzipRequest("GET")).Header().Get("ETag"))
	}
	h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{ETag: httpregistry.ETagHandler}, jsonHandler)
	_, present := serve(h, gzipRequest("GET")).Header()["Etag"]
	require.False(t, present, "no ETag is invented")
}

func TestGzipETagWithoutRevalidation(t *testing.T) {
	for _, tc := range []struct {
		method    string
		status    int
		tag, want string
	}{
		{"POST", 200, `"v1"`, `W/"v1-gzip"`},
		{"GET", 203, `"v1"`, `W/"v1-gzip"`},
		{"GET", 404, `W/"v1"`, `W/"v1"`},
		{"POST", 200, "", ""},
		{"GET", 203, "", ""},
	} {
		h := serveAll(httpregistry.Config{}, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if tc.tag != "" {
				rw.Header().Set("ETag", tc.tag)
			}
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(tc.status)
			_, _ = io.WriteString(rw, jsonBody)
		}))
		req := gzipRequest(tc.method)
		req.Header.Set("If-None-Match", "*")
		w := serve(h, req)
		require.Equal(t, tc.status, w.Code, tc)
		require.Equal(t, "gzip", w.Header().Get("Content-Encoding"), tc)
		require.Equal(t, tc.want, w.Header().Get("ETag"), tc)
		require.Equal(t, jsonBody, gunzip(t, w.Body.Bytes()), tc)

		plain := serve(h, httptest.NewRequest(tc.method, "/", nil))
		require.Equal(t, tc.tag, plain.Header().Get("ETag"), tc)
	}
}

func TestCompressOffPreservesCreatedResourceETag(t *testing.T) {
	var cfg httpregistry.Config
	cfg.Response.Compress.Mode = httpregistry.CompressOff
	h := serveAll(cfg, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Location", "/items/1")
		rw.Header().Set("ETag", `"resource-v1"`)
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(rw, jsonBody)
	}))
	w := serve(h, gzipRequest("POST"))
	require.Equal(t, http.StatusCreated, w.Code)
	require.Empty(t, w.Header().Get("Content-Encoding"))
	require.Equal(t, `"resource-v1"`, w.Header().Get("ETag"))
	require.Equal(t, jsonBody, w.Body.String())
}

func TestGzipSniffsContentType(t *testing.T) {
	page := "<!DOCTYPE html><html><body>" + strings.Repeat("<p>hello</p>", 200) + "</body></html>"
	h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(rw, page)
	})
	w := serve(h, gzipRequest("GET"))
	require.Equal(t, "gzip", w.Header().Get("Content-Encoding"))
	require.Equal(t, "text/html; charset=utf-8", w.Header().Get("Content-Type"), "the type describes the uncompressed body")
	require.Equal(t, page, gunzip(t, w.Body.Bytes()))
}

func TestGzipSkipped(t *testing.T) {
	big := strings.Repeat("a", 2048)
	write := func(header map[string]string, status int, body string) http.HandlerFunc {
		return func(rw http.ResponseWriter, r *http.Request) {
			for k, v := range header {
				rw.Header().Set(k, v)
			}
			rw.WriteHeader(status)
			_, _ = io.WriteString(rw, body)
		}
	}
	text := map[string]string{"Content-Type": "text/plain"}
	for _, tc := range []struct {
		name     string
		policy   httpregistry.ResponsePolicy
		accept   string
		handler  http.HandlerFunc
		wantVary bool
	}{
		{"small", httpregistry.ResponsePolicy{}, "gzip", write(text, 200, "short"), true},
		{"1023 bytes", httpregistry.ResponsePolicy{}, "gzip", write(text, 200, big[:1023]), true},
		{"image", httpregistry.ResponsePolicy{}, "gzip", write(map[string]string{"Content-Type": "image/png"}, 200, big), true},
		{"bad type", httpregistry.ResponsePolicy{}, "gzip", write(map[string]string{"Content-Type": "text/"}, 200, big), true},
		{"already encoded", httpregistry.ResponsePolicy{}, "gzip", write(map[string]string{"Content-Type": "text/plain", "Content-Encoding": "br"}, 200, big), true},
		{"partial", httpregistry.ResponsePolicy{}, "gzip", write(text, 206, big), true},
		{"content range", httpregistry.ResponsePolicy{}, "gzip", write(map[string]string{"Content-Type": "text/plain", "Content-Range": "bytes 0-2047/4096"}, 200, big), true},
		{"no content", httpregistry.ResponsePolicy{}, "gzip", write(text, 204, ""), true},
		{"not accepted", httpregistry.ResponsePolicy{}, "br", write(text, 200, big), true},
		{"gzip q=0", httpregistry.ResponsePolicy{}, "gzip;q=0, *", write(text, 200, big), true},
		{"star q=0", httpregistry.ResponsePolicy{}, "*;q=0", write(text, 200, big), true},
		{"bad q", httpregistry.ResponsePolicy{}, "gzip;q=lots", write(text, 200, big), true},
		{"off", httpregistry.ResponsePolicy{Compress: httpregistry.Compression{Mode: httpregistry.CompressOff}}, "gzip", write(text, 200, big), false},
		{"streaming", httpregistry.ResponsePolicy{Buffer: httpregistry.Streaming}, "gzip", write(text, 200, big), false},
		{"flushed", httpregistry.ResponsePolicy{}, "gzip", func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(rw, big)
			rw.(http.Flusher).Flush()
		}, true},
	} {
		var cfg httpregistry.Config
		rec := capture(&cfg)
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("Accept-Encoding", tc.accept)
		w := serve(registryWith(cfg, tc.policy, tc.handler), req)
		require.NotEqual(t, "gzip", w.Header().Get("Content-Encoding"), tc.name)
		require.NotEqual(t, "gzip", rec.Encoding, tc.name)
		require.Equal(t, tc.wantVary, w.Header().Get("Vary") == "Accept-Encoding", tc.name)
	}
}

func TestAcceptEncoding(t *testing.T) {
	for _, accept := range [][]string{
		{"gzip"}, {"GZIP;q=0.5"}, {"x-gzip"}, {"*"}, {"br;q=1, gzip;q=0.1"},
		{"*, gzip;q=1"}, {"br", "gzip"}, {" gzip ; Q=1 "}, {"*;q=0.5, br"}, {"gzip, x-gzip;q=0"},
	} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header["Accept-Encoding"] = accept
		w := serve(registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, jsonHandler), req)
		require.Equal(t, "gzip", w.Header().Get("Content-Encoding"), accept)
	}
	for _, accept := range [][]string{
		{}, {""}, {"identity"}, {"gzip;q=0"}, {"gzip;q=0.0, *"}, {"*, gzip;q=0"}, {"gzip;q=0", "*"}, {"gzipx"}, {"gzip;Q=0"},
	} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header["Accept-Encoding"] = accept
		w := serve(registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, jsonHandler), req)
		require.Empty(t, w.Header().Get("Content-Encoding"), accept)
	}
}

func TestVaryNotRepeated(t *testing.T) {
	for _, vary := range []string{"accept-encoding", "Origin, Accept-Encoding", "*"} {
		h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Vary", vary)
			jsonHandler(rw, r)
		})
		require.Equal(t, []string{vary}, serve(h, gzipRequest("GET")).Header().Values("Vary"))
	}
	h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Vary", "Origin")
		jsonHandler(rw, r)
	})
	require.Equal(t, []string{"Origin", "Accept-Encoding"}, serve(h, gzipRequest("GET")).Header().Values("Vary"))
}

func TestGzipCompressibleTypes(t *testing.T) {
	for ct, want := range map[string]bool{
		"text/plain; charset=utf-8": true, "application/json": true, "application/problem+json": true,
		"application/xml": true, "application/atom+xml": true, "image/svg+xml": true,
		"text/javascript": true, "application/javascript": true, "application/wasm": true,
		"image/png": false, "application/octet-stream": false, "application/zip": false, "video/mp4": false,
	} {
		h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Content-Type", ct)
			_, _ = io.WriteString(rw, strings.Repeat("a", 2048))
		})
		require.Equal(t, want, serve(h, gzipRequest("GET")).Header().Get("Content-Encoding") == "gzip", ct)
	}
}

func TestCompressionResolution(t *testing.T) {
	gz := func(level int) httpregistry.Compression {
		return httpregistry.Compression{Mode: httpregistry.CompressGzip, Level: level}
	}
	off := httpregistry.Compression{Mode: httpregistry.CompressOff}
	for _, tc := range []struct {
		name               string
		registry, endpoint httpregistry.Compression
		want               httpregistry.Compression
	}{
		{"library default", httpregistry.Compression{}, httpregistry.Compression{}, gz(6)},
		{"registry's whole", gz(1), httpregistry.Compression{}, gz(1)},
		{"zero level is 6, not the registry's", gz(1), httpregistry.Compression{Mode: httpregistry.CompressGzip}, gz(6)},
		{"own level", gz(1), gz(9), gz(9)},
		{"off below gzip", gz(1), off, off},
		{"registry off", off, httpregistry.Compression{}, off},
		{"gzip below off", off, httpregistry.Compression{Mode: httpregistry.CompressGzip}, gz(6)},
		{"gzip below off with level", off, gz(3), gz(3)},
	} {
		r := httpregistry.New(compiler, httpregistry.Config{Response: httpregistry.ResponsePolicy{Compress: tc.registry}})
		r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/", Response: httpregistry.ResponsePolicy{Compress: tc.endpoint}}, httpregistry.Custom(http.NotFoundHandler()))
		require.Equal(t, tc.want, r.Inventory().Endpoints[0].Response.Compress, tc.name)
	}

	data, err := json.Marshal(httpregistry.New(compiler, httpregistry.Config{}).Inventory())
	require.NoError(t, err)
	require.Contains(t, string(data), `"compress":{"mode":"gzip","level":6}`)
	data, err = json.Marshal(httpregistry.New(compiler, httpregistry.Config{Response: httpregistry.ResponsePolicy{Compress: off}}).Inventory())
	require.NoError(t, err)
	require.Contains(t, string(data), `"compress":{"mode":"off"}`)
}

func TestGzipLevel(t *testing.T) {
	reference := func(level int) []byte {
		var b bytes.Buffer
		zw, err := gzip.NewWriterLevel(&b, level)
		require.NoError(t, err)
		_, _ = io.WriteString(zw, jsonBody)
		require.NoError(t, zw.Close())
		return b.Bytes()
	}
	require.NotEqual(t, reference(1), reference(9), "the levels must give different output for this test to mean anything")

	r := httpregistry.New(compiler, httpregistry.Config{Response: httpregistry.ResponsePolicy{Compress: httpregistry.Compression{Mode: httpregistry.CompressGzip, Level: 1}}})
	for _, level := range []int{1, 6, 9} {
		path := "/level" + strconv.Itoa(level)
		policy := httpregistry.ResponsePolicy{}
		if level != 1 {
			policy.Compress = httpregistry.Compression{Mode: httpregistry.CompressGzip, Level: level}
		}
		r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: path, Metadata: metadata{Public: true}, Response: policy}, httpregistry.Custom(http.HandlerFunc(jsonHandler)))
	}
	h := r.Handler()
	for range 2 { // the second round reuses pooled writers
		for _, level := range []int{1, 6, 9} {
			req := gzipRequest("GET")
			req.URL.Path = "/level" + strconv.Itoa(level)
			require.Equal(t, reference(level), serve(h, req).Body.Bytes(), level)
		}
	}
}

// chunkRecorder records each Write the registry makes to it.
type chunkRecorder struct {
	*httptest.ResponseRecorder
	chunks []int
}

func (c *chunkRecorder) Write(p []byte) (int, error) {
	c.chunks = append(c.chunks, len(p))
	return c.ResponseRecorder.Write(p)
}

func TestLargeWritePassesThrough(t *testing.T) {
	big := strings.Repeat("x", 100)
	h := registryWith(httpregistry.Config{ResponseBufferBytes: 10}, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(rw, "head")
		n, err := io.WriteString(rw, big)
		require.NoError(t, err)
		require.Equal(t, 100, n)
		_, _ = io.WriteString(rw, "tail")
	})
	w := &chunkRecorder{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	require.Equal(t, "head"+big+"tail", w.Body.String())
	require.Equal(t, []int{4, 100, 4}, w.chunks, "the large write is not copied into the buffer")
}

func TestWriteErrorsMatchNetHTTP(t *testing.T) {
	h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Length", "5")
		n, err := io.WriteString(rw, "abc")
		require.NoError(t, err)
		require.Equal(t, 3, n)
		n, err = io.WriteString(rw, "def")
		require.ErrorIs(t, err, http.ErrContentLength)
		require.Zero(t, n)
		_, err = io.WriteString(rw, "de")
		require.NoError(t, err, "up to the declared length is still accepted")
	})
	w := serve(h, httptest.NewRequest("GET", "/", nil))
	require.Equal(t, "abcde", w.Body.String())

	for _, status := range []int{204, 304} {
		h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
			rw.WriteHeader(status)
			n, err := io.WriteString(rw, "body")
			require.True(t, errors.Is(err, http.ErrBodyNotAllowed), status)
			require.Zero(t, n)
		})
		require.Equal(t, status, serve(h, httptest.NewRequest("GET", "/", nil)).Code)
	}
}

func TestTrailers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix bool
		length bool
		gzip   bool
		flush  bool
		mode   httpregistry.BufferMode
	}{
		{name: "declared"},
		{name: "prefix", prefix: true},
		{name: "gzip", gzip: true},
		{name: "declared with length", length: true},
		{name: "prefix with length", prefix: true, length: true},
		{name: "gzip with prefix", prefix: true, gzip: true},
		{name: "gzip with length", gzip: true, length: true},
		{name: "flushed with length", flush: true, length: true},
		{name: "streaming with length", mode: httpregistry.Streaming, length: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{Buffer: tc.mode}, func(rw http.ResponseWriter, r *http.Request) {
				if !tc.prefix {
					rw.Header().Set("Trailer", "X-Checksum")
				}
				if tc.length {
					rw.Header().Set("Content-Length", strconv.Itoa(len(jsonBody)))
				}
				rw.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rw, jsonBody)
				if tc.flush {
					rw.(http.Flusher).Flush()
				}
				if tc.prefix {
					rw.Header().Set(http.TrailerPrefix+"X-Checksum", "abc")
					rw.Header().Set(http.TrailerPrefix+"etag", `"v1"`)
				} else {
					rw.Header().Set("X-Checksum", "abc")
				}
			}))
			defer srv.Close()
			req, err := http.NewRequest("GET", srv.URL, nil)
			require.NoError(t, err)
			req.Header.Set("Accept-Encoding", "identity")
			if tc.gzip {
				req.Header.Set("Accept-Encoding", "gzip")
			}
			resp, err := srv.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.EqualValues(t, -1, resp.ContentLength)
			require.Equal(t, []string{"chunked"}, resp.TransferEncoding)
			require.Empty(t, resp.Header.Values("X-Checksum"))
			require.Equal(t, []string{"abc"}, resp.Trailer.Values("X-Checksum"))
			if tc.prefix {
				tag := `"v1"`
				if tc.gzip {
					tag = `W/"v1-gzip"`
				}
				require.Empty(t, resp.Header.Values("ETag"))
				require.Equal(t, []string{tag}, resp.Trailer.Values("ETag"))
			}
			if tc.gzip {
				require.Equal(t, "gzip", resp.Header.Get("Content-Encoding"))
				require.Equal(t, jsonBody, gunzip(t, body))
			} else {
				require.Equal(t, jsonBody, string(body))
			}
		})
	}
}

func TestBufferedTrailerFields(t *testing.T) {
	h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Add("Trailer", "x-checksum, ETag")
		// A mistaken declaration must not strip the response policy.
		rw.Header().Add("Trailer", "X-Content-Type-Options, Cache-Control, Content-Encoding")
		jsonHandler(rw, r)
		rw.Header().Add("X-Checksum", "one")
		rw.Header().Add("X-Checksum", "two")
		rw.Header().Set("ETag", `"v1"`)
	})
	resp := serve(h, gzipRequest("GET")).Result()
	require.Empty(t, resp.Header.Values("X-Checksum"))
	require.Equal(t, []string{"one", "two"}, resp.Trailer.Values("X-Checksum"))
	require.Empty(t, resp.Header.Get("ETag"))
	require.Equal(t, `W/"v1-gzip"`, resp.Trailer.Get("ETag"))
	require.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
	require.Equal(t, "private, no-cache", resp.Header.Get("Cache-Control"))
	require.Equal(t, "gzip", resp.Header.Get("Content-Encoding"))
}

func TestPrefixedTrailerETag(t *testing.T) {
	t.Run("header takes precedence", func(t *testing.T) {
		h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("ETag", `"header"`)
			jsonHandler(w, r)
			w.Header().Set(http.TrailerPrefix+"ETag", `"trailer"`)
		})
		resp := serve(h, gzipRequest("GET")).Result()
		require.Equal(t, []string{`W/"header-gzip"`}, resp.Header.Values("ETag"))
		require.Empty(t, resp.Trailer.Values("ETag"))
	})

	for _, mode := range []httpregistry.ETagMode{httpregistry.ETagContent, httpregistry.ETagHandler} {
		t.Run(string(mode), func(t *testing.T) {
			h := registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{ETag: mode}, func(w http.ResponseWriter, r *http.Request) {
				jsonHandler(w, r)
				w.Header().Set(http.TrailerPrefix+"ETag", `"v1"`)
			})
			const plain, compressed = `"v1"`, `W/"v1-gzip"`
			for _, tc := range []struct {
				encoding, tag, other string
			}{
				{"identity", plain, compressed},
				{"gzip", compressed, plain},
			} {
				get := func(method, inm string) *http.Response {
					req := httptest.NewRequest(method, "/", nil)
					req.Header.Set("Accept-Encoding", tc.encoding)
					req.Header.Set("If-None-Match", inm)
					return serve(h, req).Result()
				}
				resp := get("GET", tc.other)
				require.Equal(t, 200, resp.StatusCode)
				require.Empty(t, resp.Header.Get("ETag"))
				require.Equal(t, []string{tc.tag}, resp.Trailer.Values("ETag"))
				require.Empty(t, resp.Header.Get("Content-Length"))

				// HEAD and 304 have no body to carry trailers.
				for _, method := range []string{"GET", "HEAD"} {
					resp = get(method, tc.tag)
					require.Equal(t, 304, resp.StatusCode)
					require.Equal(t, tc.tag, resp.Header.Get("ETag"))
					require.Empty(t, resp.Trailer.Get("ETag"))
				}
				head := get("HEAD", tc.other)
				require.Equal(t, 200, head.StatusCode)
				require.Equal(t, tc.tag, head.Header.Get("ETag"))
			}
		})
	}
}

func TestHEADSendsNoBodyBytes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		policy   httpregistry.ResponsePolicy
		gzip     bool
		encoding string
	}{
		{"buffered", httpregistry.ResponsePolicy{}, false, ""},
		{"gzip", httpregistry.ResponsePolicy{}, true, "gzip"},
		{"streaming", httpregistry.ResponsePolicy{Buffer: httpregistry.Streaming}, false, ""},
	} {
		var cfg httpregistry.Config
		rec := capture(&cfg)
		srv := httptest.NewServer(registryWith(cfg, tc.policy, jsonHandler))
		req, err := http.NewRequest("HEAD", srv.URL, nil)
		require.NoError(t, err)
		if tc.gzip {
			req.Header.Set("Accept-Encoding", "gzip")
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		srv.Close()
		require.Equal(t, tc.encoding, resp.Header.Get("Content-Encoding"), tc.name)
		require.Zero(t, rec.Bytes, tc.name)
		require.Zero(t, rec.UncompressedBytes, tc.name)
		require.Equal(t, tc.encoding, rec.Encoding, tc.name)
		if tc.name == "buffered" {
			require.EqualValues(t, len(jsonBody), resp.ContentLength, "HEAD keeps the GET's Content-Length")
		}
	}
}
