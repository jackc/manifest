//go:build unix

package httpserver_test

import (
	"io"
	"net/http"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/manifest/httpserver"
	"github.com/stretchr/testify/require"
)

// Signal tests send real signals to the test process. Run must have
// registered for them before the signal arrives, which it has once it
// serves a request.
func TestSignalShutsDown(t *testing.T) {
	r := start(t, ok, httpserver.Config{})
	resp, err := http.Get(r.url("/"))
	require.NoError(t, err)
	resp.Body.Close()

	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
	require.NoError(t, r.wait(t))
}

func TestSecondSignalForcesClose(t *testing.T) {
	entered := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
	})
	shutdown := make(chan struct{})
	r := start(t, h, httpserver.Config{ShutdownTimeout: httpserver.NoTimeout, OnShutdown: func() { close(shutdown) }})
	go http.Get(r.url("/"))
	<-entered

	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGINT))
	<-shutdown
	r.requireRunning(t)
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGINT))
	err := r.wait(t)
	require.ErrorIs(t, err, httpserver.ErrShutdownIncomplete)
	require.ErrorContains(t, err, "received a second signal, interrupt")
}

// A signal.NotifyContext passed to Run sees the same signal as Run, and Run
// may see the context done before its own copy of the signal arrives. That
// copy is not a second signal, so in-flight requests still drain. The test
// fixes the order: the context is done first, then the signal arrives.
func TestSignalAfterContextIsNotASecondSignal(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		io.WriteString(w, "drained")
	})
	shutdown := make(chan struct{})
	r := start(t, h, httpserver.Config{OnShutdown: func() { close(shutdown) }})
	got := make(chan error, 1)
	go func() {
		resp, err := http.Get(r.url("/"))
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		got <- err
	}()
	<-entered

	r.cancel()
	<-shutdown
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
	time.Sleep(100 * time.Millisecond) // let Run receive the signal
	r.requireRunning(t)
	close(release)
	require.NoError(t, <-got)
	require.NoError(t, r.wait(t))
}
