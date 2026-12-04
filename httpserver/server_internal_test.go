package httpserver

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// Serve can fail on its own after ctx has already won Run's select. Run
// reports that failure rather than discarding it as the expected
// http.ErrServerClosed. The stand-in for Serve fails only once shutdown has
// begun, fixing an order that net/http leaves to the scheduler.
func TestServeFailureAfterContextIsReported(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	shutdownBegan := make(chan struct{})
	srv := New(http.NotFoundHandler(), Config{Listener: ln, IgnoreSignals: true, OnShutdown: func() { close(shutdownBegan) }})
	srv.serve = func(ln net.Listener) error {
		<-shutdownBegan
		ln.Close()
		return errors.New("accept failed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = srv.Run(ctx)
	require.ErrorContains(t, err, "httpserver: serve: accept failed")
}
