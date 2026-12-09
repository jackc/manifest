package httpregistry_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"testing"

	"github.com/jackc/manifest/httpregistry"
	"github.com/stretchr/testify/require"
)

// recoverAs503 recovers a panic itself, as a protocol adapter that answers
// with its own error response does, and reports it to the request log.
func recoverAs503(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if p := recover(); p != nil {
				httpregistry.SetLogPanic(r.Context(), p, debug.Stack())
				http.Error(w, "interrupted", http.StatusServiceUnavailable)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func panickingInRecoverAs503(t *testing.T, cfg httpregistry.Config) http.Handler {
	t.Helper()
	return serveAll(cfg, recoverAs503(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	})))
}

func TestSetLogPanicReportsApplicationRecoveredPanic(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	w := serve(panickingInRecoverAs503(t, cfg), httptest.NewRequest("GET", "/x", nil))
	require.Equal(t, 503, w.Code, "the application's response stands")
	rec := out.one(t)
	require.Equal(t, "ERROR", rec["level"])
	require.EqualValues(t, 503, rec["http.response.status_code"])
	require.Equal(t, "panic: boom", rec["error.message"])
	require.Contains(t, rec["error.stack_trace"], "TestSetLogPanicReportsApplicationRecoveredPanic")

	// Without a log, it is reported where a registry-recovered panic is.
	logger, defaultOut := newLogger(slog.LevelInfo)
	previous := slog.Default()
	slog.SetDefault(logger)
	defer slog.SetDefault(previous)
	serve(panickingInRecoverAs503(t, httpregistry.Config{}), httptest.NewRequest("GET", "/x", nil))
	require.Equal(t, "httpregistry: panic serving GET /x: boom", defaultOut.one(t)["msg"])

	// A nil value, or a context the registry did not create, changes nothing.
	httpregistry.SetLogPanic(t.Context(), "ignored", nil)
	cfg, out = slogConfig(slog.LevelInfo)
	serve(serveAll(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpregistry.SetLogPanic(r.Context(), nil, []byte("stack"))
	})), httptest.NewRequest("GET", "/x", nil))
	require.Equal(t, "INFO", out.one(t)["level"])
}

func TestRegistryPanicTakesPrecedenceOverSetLogPanic(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	serve(serveAll(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpregistry.SetLogPanic(r.Context(), "reported", []byte("stack"))
		panic("unrecovered")
	})), httptest.NewRequest("GET", "/x", nil))
	require.Equal(t, "panic: unrecovered", out.one(t)["error.message"])
}
