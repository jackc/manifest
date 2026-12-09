package httpregistry_test

import (
	"context"
	"encoding/json/v2"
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
		{"GET", "/missing/abc123", "/missing/abc123"},
	} {
		paths = nil
		serve(h, httptest.NewRequest(tc.method, tc.target, nil))
		require.Equal(t, []string{tc.want}, paths, "%s %s", tc.method, tc.target)
	}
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
