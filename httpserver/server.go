// Package httpserver runs an http.Handler, usually an httpregistry
// Registry's, with safe server timeouts and graceful shutdown.
//
// See README.md for how the defaults fit httpregistry's per-endpoint
// timeouts.
package httpserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// NoTimeout disables a timeout in Config.
const NoTimeout time.Duration = -1

// Defaults applied by New to zero Config fields.
const (
	DefaultReadHeaderTimeout = 10 * time.Second
	DefaultReadTimeout       = 60 * time.Second
	DefaultWriteTimeout      = 60 * time.Second
	DefaultIdleTimeout       = 3 * time.Minute
	DefaultMaxHeaderBytes    = 64 << 10
	DefaultShutdownTimeout   = 30 * time.Second
)

// ErrShutdownIncomplete is returned by Run when in-flight requests did not
// finish within the shutdown grace period, or a second signal arrived, and
// their connections were closed. The returned error wraps it and says which.
var ErrShutdownIncomplete = errors.New("httpserver: connections still active at end of shutdown were closed")

// ErrRunCalled is returned by Run on every call after the first.
var ErrRunCalled = errors.New("httpserver: Run already called")

// Config configures a Server. Zero durations and sizes take the Default
// constants; a timeout may be NoTimeout instead. Any other negative value
// panics in New.
type Config struct {
	// Addr is the TCP address to listen on, such as "127.0.0.1:8080".
	// Exactly one of Addr and Listener is required.
	Addr string
	// Listener is an open listener to serve, for tests and socket
	// activation. Run closes it.
	Listener net.Listener

	// ReadHeaderTimeout bounds reading a request's headers, from the
	// first byte of the request.
	ReadHeaderTimeout time.Duration
	// ReadTimeout bounds reading the whole request, headers and body,
	// from the first byte of the request. It is what stops a client that
	// trickles the body: httpregistry's RequestPolicy.Timeout sets no read
	// deadline. An httpregistry endpoint declaring NoTimeout lifts it.
	ReadTimeout time.Duration
	// WriteTimeout bounds writing the response, from the end of reading
	// the request's headers. An httpregistry endpoint replaces it with its
	// own write deadline once the request is routed, so it governs
	// responses no endpoint enters: unmatched requests, redirects, and
	// rejections by global stages.
	WriteTimeout time.Duration
	// IdleTimeout bounds how long a keep-alive connection waits for its
	// next request. Keep it longer than the proxy's idle timeout for
	// upstream connections, so the proxy closes idle connections first.
	IdleTimeout time.Duration
	// MaxHeaderBytes bounds the size of a request's headers, including
	// the request line. Negative panics.
	MaxHeaderBytes int

	// ShutdownTimeout is the grace period in which in-flight requests may
	// finish after shutdown begins. NoTimeout waits until they all do, or
	// a second signal arrives.
	ShutdownTimeout time.Duration
	// IgnoreSignals stops Run from handling SIGINT and SIGTERM, so only
	// its context stops it.
	IgnoreSignals bool
	// OnShutdown, if set, is called on its own goroutine when shutdown
	// begins. Use it to end long-lived responses, such as event streams,
	// and hijacked connections, which shutdown does not wait for.
	OnShutdown func()
	// ErrorLog receives net/http's own errors, such as failed accepts and
	// malformed requests, at warn level. Nil uses slog.Default.
	ErrorLog *slog.Logger
}

// Server serves one handler until its Run's context is done or it receives
// a signal. Create one with New.
type Server struct {
	cfg     Config
	http    *http.Server
	running atomic.Bool
	// serve is http.Server.Serve, replaced by tests to order events that
	// net/http leaves to the scheduler.
	serve func(net.Listener) error
}

// New returns a Server for handler. It panics if handler is nil or cfg is
// invalid.
func New(handler http.Handler, cfg Config) *Server {
	if handler == nil {
		panic("httpserver: nil handler")
	}
	switch {
	case cfg.Addr == "" && cfg.Listener == nil:
		panic("httpserver: Addr or Listener is required")
	case cfg.Addr != "" && cfg.Listener != nil:
		panic("httpserver: Addr and Listener are mutually exclusive")
	}
	cfg.ReadHeaderTimeout = resolveTimeout("ReadHeaderTimeout", cfg.ReadHeaderTimeout, DefaultReadHeaderTimeout)
	cfg.ReadTimeout = resolveTimeout("ReadTimeout", cfg.ReadTimeout, DefaultReadTimeout)
	cfg.WriteTimeout = resolveTimeout("WriteTimeout", cfg.WriteTimeout, DefaultWriteTimeout)
	cfg.IdleTimeout = resolveTimeout("IdleTimeout", cfg.IdleTimeout, DefaultIdleTimeout)
	cfg.ShutdownTimeout = resolveTimeout("ShutdownTimeout", cfg.ShutdownTimeout, DefaultShutdownTimeout)
	switch {
	case cfg.MaxHeaderBytes == 0:
		cfg.MaxHeaderBytes = DefaultMaxHeaderBytes
	case cfg.MaxHeaderBytes < 0:
		panic("httpserver: negative MaxHeaderBytes")
	}
	logger := cfg.ErrorLog
	if logger == nil {
		logger = slog.Default()
	}
	// net/http treats a negative timeout as none and, unlike zero, does not
	// fall back to ReadTimeout, so NoTimeout passes through unchanged.
	s := &Server{cfg: cfg, http: &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    cfg.MaxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}}
	s.serve = s.http.Serve
	if cfg.OnShutdown != nil {
		s.http.RegisterOnShutdown(cfg.OnShutdown)
	}
	return s
}

func resolveTimeout(name string, d, def time.Duration) time.Duration {
	switch {
	case d == 0:
		return def
	case d == NoTimeout:
		return d
	case d < 0:
		panic("httpserver: negative " + name)
	}
	return d
}

// Config returns the configuration with defaults resolved.
func (s *Server) Config() Config {
	return s.cfg
}

// Run listens, if Config.Addr is set, and serves until ctx is done or, unless
// Config.IgnoreSignals, the process receives SIGINT or SIGTERM. It then shuts
// down gracefully: it stops accepting connections, closes idle ones, and waits
// up to Config.ShutdownTimeout for in-flight requests to finish. The second
// signal received during Run ends the wait early; the first one does not,
// even when ctx started the shutdown, since a signal.NotifyContext passed as
// ctx sees the same signal. Connections still active then are closed, and
// the context of their requests is canceled.
//
// If serving fails, for example because the listener stops accepting, Run
// shuts down the same way, so connections already accepted do not go on
// serving after it returns.
//
// Run returns nil after a complete graceful shutdown. Otherwise it returns,
// joined, each of: an error wrapping ErrShutdownIncomplete if connections
// had to be closed, the error that stopped it listening or serving, and the
// error from closing the listener, whichever path closed it. It does not
// wait for handlers whose connections it closed to return.
//
// Requests' contexts carry ctx's values but are not canceled when ctx is,
// so cancelling ctx lets in-flight requests finish.
func (s *Server) Run(ctx context.Context) error {
	if s.running.Swap(true) {
		return ErrRunCalled
	}
	ln := s.cfg.Listener
	if ln == nil {
		var err error
		ln, err = net.Listen("tcp", s.cfg.Addr)
		if err != nil {
			return fmt.Errorf("httpserver: %w", err)
		}
	}
	// Shutdown, Close, and Serve's own cleanup each close the listener, and
	// each discards the error in some order of events, so record it once.
	cl := &closeOnce{Listener: ln}
	ln = cl

	var signals chan os.Signal
	if !s.cfg.IgnoreSignals {
		signals = make(chan os.Signal, 2)
		signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(signals)
	}

	base, cancelBase := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelBase()
	s.http.BaseContext = func(net.Listener) context.Context { return base }

	served := make(chan error, 1)
	go func() { served <- s.serve(ln) }()

	var serveErr error
	serveDone := false
	signalsSeen := 0
	select {
	case serveErr = <-served:
		serveDone = true
	case <-ctx.Done():
	case <-signals:
		signalsSeen = 1
	}
	shutdownErr := s.shutdown(signals, signalsSeen, cancelBase, cl)
	if !serveDone {
		// Serve may have failed on its own before Shutdown began, after
		// ctx or a signal won the select above.
		serveErr = <-served
	}
	// Shutdown makes Serve return the bare sentinel. A listener's own error
	// that wraps it is still a failure, and cl wraps a bare one.
	if serveErr == http.ErrServerClosed {
		serveErr = nil
	}
	if serveErr != nil {
		serveErr = fmt.Errorf("httpserver: serve: %w", serveErr)
	}
	var closeErr error
	if err := cl.Close(); err != nil {
		closeErr = fmt.Errorf("httpserver: close listener: %w", err.(*listenerCloseError).err)
	}
	return errors.Join(shutdownErr, serveErr, closeErr)
}

// closeOnce closes its listener once and returns that result, wrapped in a
// listenerCloseError, from every call, so Run can tell it apart from the
// context errors http.Server.Shutdown returns. It also wraps a bare
// http.ErrServerClosed from Accept, so Run can tell a listener that stopped
// on its own from the sentinel Shutdown makes Serve return.
type closeOnce struct {
	net.Listener
	once sync.Once
	err  error
}

func (l *closeOnce) Close() error {
	l.once.Do(func() {
		if err := l.Listener.Close(); err != nil {
			l.err = &listenerCloseError{err}
		}
	})
	return l.err
}

func (l *closeOnce) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == http.ErrServerClosed {
		err = fmt.Errorf("listener accept: %w", err)
	}
	return c, err
}

type listenerCloseError struct{ err error }

func (e *listenerCloseError) Error() string { return e.err.Error() }
func (e *listenerCloseError) Unwrap() error { return e.err }

// shutdown shuts the server down gracefully, closing what remains when the
// grace period expires or the second signal of the run arrives.
// Listener close errors are left to Run, which reads them from cl.
func (s *Server) shutdown(signals <-chan os.Signal, signalsSeen int, cancelBase context.CancelFunc, cl *closeOnce) error {
	grace, cancelGrace := context.Background(), context.CancelFunc(func() {})
	if s.cfg.ShutdownTimeout != NoTimeout {
		grace, cancelGrace = context.WithTimeout(grace, s.cfg.ShutdownTimeout)
	}
	grace, cancelSignal := context.WithCancelCause(grace)
	defer cancelGrace()
	defer cancelSignal(nil)
	go func() {
		for {
			select {
			case sig := <-signals:
				signalsSeen++
				if signalsSeen >= 2 {
					cancelSignal(fmt.Errorf("received a second signal, %s", sig))
					return
				}
			case <-grace.Done():
				return
			}
		}
	}()

	err := s.http.Shutdown(grace)
	// Shutdown returns the listener's close error, which cl wraps in its own
	// type, only once requests drained; any other error is grace's.
	if err == nil || err == cl.Close() {
		return nil
	}
	cancelBase()
	_ = s.http.Close()
	cause := context.Cause(grace)
	if errors.Is(cause, context.DeadlineExceeded) {
		return fmt.Errorf("%w: grace period of %s expired", ErrShutdownIncomplete, s.cfg.ShutdownTimeout)
	}
	return fmt.Errorf("%w: %w", ErrShutdownIncomplete, cause)
}
