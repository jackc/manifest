package httpregistry_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/manifest/httpregistry"
	"github.com/stretchr/testify/require"
)

func TestSecretParamsAreMaskedInRecords(t *testing.T) {
	var paths []string
	r := httpregistry.New(compiler, httpregistry.Config{Log: &httpregistry.RequestLog{Name: "capture", Write: func(_ context.Context, rec httpregistry.RequestRecord) {
		paths = append(paths, rec.Path)
	}}})
	ok := httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	r.Handle(httpregistry.Spec[metadata]{Metadata: metadata{Public: true}, Method: "GET", Path: "/feeds/{id}/{token}", SecretParams: []string{"token"}}, ok)
	r.Handle(httpregistry.Spec[metadata]{Metadata: metadata{Public: true}, Method: "GET", Path: "/files/{name...}", SecretParams: []string{"name"}}, ok)
	r.Handle(httpregistry.Spec[metadata]{Metadata: metadata{Public: true}, Method: "GET", Path: "/reset/{id}/{token}/", SecretParams: []string{"id", "token"}}, ok)
	r.Handle(httpregistry.Spec[metadata]{Metadata: metadata{Public: true}, Method: "GET", Path: "/items/{id}"}, ok)
	h := r.Handler()

	for _, tc := range []struct{ method, target, want string }{
		{"GET", "/feeds/7/abc123?x=1", "/feeds/7/{token}"},
		{"HEAD", "/feeds/7/abc123", "/feeds/7/{token}"},
		{"GET", "/feeds/7/ab%2Fc%20d", "/feeds/7/{token}"},
		{"GET", "/files/a/b%2Fc", "/files/{name...}"},
		{"GET", "/files/", "/files/{name...}"},
		{"GET", "/reset/9/xyz/", "/reset/{id}/{token}/"},
		{"GET", "/items/ab%2Fc", "/items/ab%2Fc"},
		{"GET", "/missing/abc123", "[redacted]"},
	} {
		paths = nil
		serve(h, httptest.NewRequest(tc.method, tc.target, nil))
		require.Equal(t, []string{tc.want}, paths, "%s %s", tc.method, tc.target)
	}
}

func TestUnmatchedPathPolicy(t *testing.T) {
	require.PanicsWithValue(t, `httpregistry: invalid unmatched path policy "unknown"`, func() {
		httpregistry.New(compiler, httpregistry.Config{UnmatchedPathPolicy: "unknown"})
	})
	for _, tc := range []struct {
		name     string
		policy   httpregistry.UnmatchedPathPolicy
		secret   bool
		resolved httpregistry.UnmatchedPathPolicy
	}{
		{"auto", httpregistry.UnmatchedPathAuto, false, httpregistry.UnmatchedPathLog},
		{"auto with secrets", httpregistry.UnmatchedPathAuto, true, httpregistry.UnmatchedPathRedact},
		{"log", httpregistry.UnmatchedPathLog, false, httpregistry.UnmatchedPathLog},
		{"log with secrets", httpregistry.UnmatchedPathLog, true, httpregistry.UnmatchedPathLog},
		{"redact", httpregistry.UnmatchedPathRedact, false, httpregistry.UnmatchedPathRedact},
		{"redact with secrets", httpregistry.UnmatchedPathRedact, true, httpregistry.UnmatchedPathRedact},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rec httpregistry.RequestRecord
			r := httpregistry.New(compiler, httpregistry.Config{
				UnmatchedPathPolicy: tc.policy,
				Log:                 &httpregistry.RequestLog{Name: "capture", Write: func(_ context.Context, got httpregistry.RequestRecord) { rec = got }},
				Stages: []httpregistry.Stage{{Name: "gate", Wrap: func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
						if req.Header.Get("Refuse") != "" {
							w.WriteHeader(404)
							return
						}
						next.ServeHTTP(w, req)
					})
				}}},
			})
			const route = "/feeds/{id}/{token}"
			const received = "/feeds/7/ab%2Fcd"
			spec := httpregistry.Spec[metadata]{Method: "GET", Path: route, Metadata: metadata{Public: true}}
			matched := received
			if tc.secret {
				spec.SecretParams = []string{"token"}
				matched = "/feeds/7/{token}"
			}
			r.Handle(spec, httpregistry.Custom(http.NotFoundHandler()))
			require.Equal(t, tc.resolved, r.Inventory().UnmatchedPathPolicy)
			h := r.Handler()
			check := func(method, path string, refuse bool, status int, wantRoute, wantPath string) {
				t.Helper()
				req := httptest.NewRequest(method, path+"?x=1", nil)
				if refuse {
					req.Header.Set("Refuse", "yes")
				}
				require.Equal(t, status, serve(h, req).Code)
				require.Same(t, req, rec.Request)
				require.Equal(t, path, rec.Request.URL.EscapedPath())
				require.Equal(t, wantRoute, rec.Route)
				require.Equal(t, wantPath, rec.Path)
			}
			// An endpoint, the mux, and a global stage can all return 404.
			check("GET", received, false, 404, route, matched)
			for _, miss := range []struct {
				method, path string
				status       int
			}{
				{"GET", "/missing/ab%2Fcd", 404},
				{"POST", received, 405},
				{"GET", "/feeds//7/ab%2Fcd", 307},
			} {
				want := miss.path
				if tc.resolved == httpregistry.UnmatchedPathRedact {
					want = "[redacted]"
				}
				check(miss.method, miss.path, false, miss.status, "", want)
			}
			early := received
			if tc.secret || tc.resolved == httpregistry.UnmatchedPathRedact {
				early = "[redacted]"
			}
			check("GET", received, true, 404, "", early)
		})
	}
}

func TestDisabledSecretAffectsUnmatchedPathsAcrossZones(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	cfg.Zone = hostZones()
	cfg.Unmatched = &httpregistry.Unmatched{Name: "custom", Handle: func(w http.ResponseWriter, _ *http.Request, _ []string) {
		w.WriteHeader(418)
	}}
	r := httpregistry.New(compiler, cfg)
	require.Equal(t, httpregistry.UnmatchedPathLog, r.Inventory().UnmatchedPathPolicy)
	spec := zoned("GET", "/feeds/{token}", "staff")
	spec.SecretParams = []string{"token"}
	spec.When = &httpregistry.Condition{Name: "off"}
	r.Handle(spec, httpregistry.Custom(http.NotFoundHandler()))
	require.Equal(t, 418, hostRequest(r.Handler(), "GET", "a.shop.test", "/feeds/abc123").Code)
	require.Equal(t, httpregistry.UnmatchedPathRedact, r.Inventory().UnmatchedPathPolicy)
	rec := out.one(t)
	require.Equal(t, "[redacted]", rec["url.path"])
	require.Contains(t, rec["msg"], "GET [redacted] => HTTP 418")
	require.NotContains(t, rec, "http.route")
	require.NotContains(t, out.buf.String(), "abc123")
}

func TestSecretBeforeRoutingWithUnmatchedPathLog(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	cfg.UnmatchedPathPolicy = httpregistry.UnmatchedPathLog
	cfg.Zone = hostZones()
	cfg.Zone.Resolve = func(req *http.Request) (string, *http.Request, error) {
		if req.Host == "panic.test" {
			panic("boom")
		}
		return "", nil, errors.New("unavailable")
	}
	spec := zoned("GET", "/feeds/{token}", "staff")
	spec.SecretParams = []string{"token"}
	r := httpregistry.New(compiler, cfg)
	r.Handle(spec, httpregistry.Custom(http.NotFoundHandler()))
	require.Equal(t, 500, hostRequest(r.Handler(), "GET", "staff.test", "/feeds/abc123").Code)
	require.Equal(t, "[redacted]", out.one(t)["url.path"])
	require.NotContains(t, out.buf.String(), "abc123")

	previous := slog.Default()
	logger, fallback := newLogger(slog.LevelInfo)
	slog.SetDefault(logger)
	defer slog.SetDefault(previous)
	cfg.Log = nil
	r = httpregistry.New(compiler, cfg)
	r.Handle(spec, httpregistry.Custom(http.NotFoundHandler()))
	require.Equal(t, 500, hostRequest(r.Handler(), "GET", "panic.test", "/feeds/abc123").Code)
	require.Equal(t, "httpregistry: panic serving GET [redacted]: boom", fallback.one(t)["msg"])
	require.NotContains(t, fallback.buf.String(), "abc123")
}

func TestSecretParamsInSlogLogAndPanics(t *testing.T) {
	logger, out := newLogger(slog.LevelInfo)
	r := httpregistry.New(compiler, httpregistry.Config{Log: httpregistry.SlogLog(logger)})
	r.Handle(httpregistry.Spec[metadata]{Metadata: metadata{Public: true}, Method: "GET", Path: "/feeds/{id}/{token}", SecretParams: []string{"token"}}, httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	})))
	serve(r.Handler(), httptest.NewRequest("GET", "/feeds/7/abc123", nil))
	rec := out.one(t)
	require.Equal(t, "/feeds/7/{token}", rec["url.path"])
	require.True(t, strings.HasPrefix(rec["msg"].(string), "GET /feeds/7/{token} => HTTP 500 ("), rec["msg"])
	require.NotContains(t, out.buf.String(), "abc123")

	// Without a log, the panic's default report masks it too.
	previous := slog.Default()
	defaultLogger, defaultOut := newLogger(slog.LevelInfo)
	slog.SetDefault(defaultLogger)
	defer slog.SetDefault(previous)
	r = httpregistry.New(compiler, httpregistry.Config{})
	r.Handle(httpregistry.Spec[metadata]{Metadata: metadata{Public: true}, Method: "GET", Path: "/feeds/{id}/{token}", SecretParams: []string{"token"}}, httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	})))
	serve(r.Handler(), httptest.NewRequest("GET", "/feeds/7/abc123", nil))
	require.Equal(t, "httpregistry: panic serving GET /feeds/7/{token}: boom", defaultOut.one(t)["msg"])
}

func TestSecretParamsAfterPathRewrite(t *testing.T) {
	var path string
	r := httpregistry.New(compiler, httpregistry.Config{
		Stages: []httpregistry.Stage{{Name: "strip-prefix", Wrap: func(next http.Handler) http.Handler {
			return http.StripPrefix("/v1", next)
		}}},
		Log: &httpregistry.RequestLog{Name: "capture", Write: func(_ context.Context, rec httpregistry.RequestRecord) { path = rec.Path }},
	})
	r.Handle(httpregistry.Spec[metadata]{Metadata: metadata{Public: true}, Method: "GET", Path: "/feeds/{id}/{token}", SecretParams: []string{"token"}}, httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	w := serve(r.Handler(), httptest.NewRequest("GET", "/v1/feeds/7/abc123", nil))
	require.Equal(t, 200, w.Code)
	require.Equal(t, "/feeds/{id}/{token}", path, "a rewritten path cannot be aligned, so the declared path is reported")
}

func TestSecretParamsValidationAndInventory(t *testing.T) {
	ok := httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	r := httpregistry.New(compiler, httpregistry.Config{})
	require.PanicsWithValue(t, `httpregistry: secret param "token" is not a placeholder in /feeds/{id}`, func() {
		r.Handle(httpregistry.Spec[metadata]{Metadata: metadata{Public: true}, Method: "GET", Path: "/feeds/{id}", SecretParams: []string{"token"}}, ok)
	})
	require.PanicsWithValue(t, `httpregistry: repeated secret param "id"`, func() {
		r.Handle(httpregistry.Spec[metadata]{Metadata: metadata{Public: true}, Method: "GET", Path: "/feeds/{id}", SecretParams: []string{"id", "id"}}, ok)
	})
	require.Panics(t, func() {
		r.Handle(httpregistry.Spec[metadata]{Metadata: metadata{Public: true}, Method: "GET", Path: "/off/{id}", SecretParams: []string{"token"}, When: &httpregistry.Condition{Name: "off"}}, ok)
	}, "disabled declarations are validated too")

	secrets := []string{"token"}
	r.Handle(httpregistry.Spec[metadata]{Metadata: metadata{Public: true}, Method: "GET", Path: "/feeds/{id}/{token}", SecretParams: secrets}, ok)
	secrets[0] = "id"
	inv := r.Inventory()
	require.Equal(t, []string{"token"}, inv.Endpoints[0].SecretParams, "registration copies SecretParams")
	data, err := json.Marshal(inv)
	require.NoError(t, err)
	require.Contains(t, string(data), `"path":"/feeds/{id}/{token}"`)
	require.Contains(t, string(data), `"secret_params":["token"]`)
}
