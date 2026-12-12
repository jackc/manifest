package httpserver_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/manifest/httpregistry"
	"github.com/jackc/manifest/httpserver"
	"github.com/jackc/manifest/internal/archtest"
	"github.com/stretchr/testify/require"
)

// Manifest packages are independent by default; see archtest.CheckImports
// for how an exception is approved. The tests may import httpregistry.
func TestImports(t *testing.T) {
	archtest.CheckImports(t, map[string]string{})
}

// running is a Server serving on a loopback listener.
type running struct {
	addr   string
	cancel context.CancelFunc
	done   chan error
}

func start(t *testing.T, h http.Handler, cfg httpserver.Config) *running {
	t.Helper()
	return startCtx(t, context.Background(), h, cfg)
}

func startCtx(t *testing.T, parent context.Context, h http.Handler, cfg httpserver.Config) *running {
	t.Helper()
	ln := cfg.Listener
	if ln == nil {
		var err error
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		cfg.Listener = ln
	}
	srv := httpserver.New(h, cfg)
	ctx, cancel := context.WithCancel(parent)
	r := &running{addr: ln.Addr().String(), cancel: cancel, done: make(chan error, 1)}
	go func() { r.done <- srv.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(5 * time.Second):
			t.Error("server did not stop")
		}
	})
	return r
}

func (r *running) url(path string) string { return "http://" + r.addr + path }

func (r *running) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.done:
		r.done <- err // for the cleanup
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

func (r *running) requireRunning(t *testing.T) {
	t.Helper()
	select {
	case err := <-r.done:
		r.done <- err
		t.Fatalf("Run returned early: %v", err)
	default:
	}
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	return conn
}

// requireClosed waits for the server to close conn, within limit.
func requireClosed(t *testing.T, conn net.Conn, limit time.Duration) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(limit)))
	_, err := io.ReadAll(conn)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("connection still open after %s", limit)
	}
}

var ok = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })

func TestDefaults(t *testing.T) {
	cfg := httpserver.New(ok, httpserver.Config{Addr: ":0"}).Config()
	require.Equal(t, 10*time.Second, cfg.ReadHeaderTimeout)
	require.Equal(t, 45*time.Second, cfg.ReadTimeout)
	require.Equal(t, 60*time.Second, cfg.WriteTimeout)
	require.Equal(t, 3*time.Minute, cfg.IdleTimeout)
	require.Equal(t, 64<<10, cfg.MaxHeaderBytes)
	require.Equal(t, 30*time.Second, cfg.ShutdownTimeout)

	cfg = httpserver.New(ok, httpserver.Config{
		Addr:              ":0",
		ReadHeaderTimeout: time.Second,
		ReadTimeout:       httpserver.NoTimeout,
		WriteTimeout:      httpserver.NoTimeout,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    1 << 10,
		ShutdownTimeout:   httpserver.NoTimeout,
	}).Config()
	require.Equal(t, time.Second, cfg.ReadHeaderTimeout)
	require.Equal(t, httpserver.NoTimeout, cfg.ReadTimeout)
	require.Equal(t, httpserver.NoTimeout, cfg.WriteTimeout)
	require.Equal(t, time.Minute, cfg.IdleTimeout)
	require.Equal(t, 1<<10, cfg.MaxHeaderBytes)
	require.Equal(t, httpserver.NoTimeout, cfg.ShutdownTimeout)
}

func TestInvalidConfig(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	require.PanicsWithValue(t, "httpserver: nil handler", func() { httpserver.New(nil, httpserver.Config{Addr: ":0"}) })
	require.PanicsWithValue(t, "httpserver: Addr or Listener is required", func() { httpserver.New(ok, httpserver.Config{}) })
	require.PanicsWithValue(t, "httpserver: Addr and Listener are mutually exclusive", func() {
		httpserver.New(ok, httpserver.Config{Addr: ":0", Listener: ln})
	})
	require.PanicsWithValue(t, "httpserver: negative ReadTimeout", func() {
		httpserver.New(ok, httpserver.Config{Addr: ":0", ReadTimeout: -2 * time.Second})
	})
	require.PanicsWithValue(t, "httpserver: negative ShutdownTimeout", func() {
		httpserver.New(ok, httpserver.Config{Addr: ":0", ShutdownTimeout: -time.Second})
	})
	require.PanicsWithValue(t, "httpserver: negative MaxHeaderBytes", func() {
		httpserver.New(ok, httpserver.Config{Addr: ":0", MaxHeaderBytes: -1})
	})
}

func TestRunAddr(t *testing.T) {
	srv := httpserver.New(ok, httpserver.Config{Addr: "127.0.0.1:0", IgnoreSignals: true})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, srv.Run(ctx))
	require.ErrorIs(t, srv.Run(ctx), httpserver.ErrRunCalled)
}

func TestRunListenError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	srv := httpserver.New(ok, httpserver.Config{Addr: ln.Addr().String(), IgnoreSignals: true})
	err = srv.Run(context.Background())
	require.ErrorContains(t, err, "httpserver: listen tcp")
}

func TestRunServeError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ln.Close()
	srv := httpserver.New(ok, httpserver.Config{Listener: ln, IgnoreSignals: true})
	err = srv.Run(context.Background())
	require.ErrorContains(t, err, "httpserver: serve:")
	require.ErrorIs(t, err, net.ErrClosed)
}

// failingListener accepts one connection, then fails permanently when
// told to.
type failingListener struct {
	net.Listener
	fail     chan struct{}
	accepted bool
}

func (l *failingListener) Accept() (net.Conn, error) {
	if !l.accepted {
		l.accepted = true
		return l.Listener.Accept()
	}
	<-l.fail
	return nil, errors.New("accept failed")
}

// When serving fails, Run drains and closes the connections already
// accepted before returning, so none serves a request afterwards.
func TestServeFailureClosesAcceptedConnections(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ln := &failingListener{Listener: inner, fail: make(chan struct{})}
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			entered <- struct{}{}
			<-release
		}
		io.WriteString(w, "ok")
	})
	r := start(t, h, httpserver.Config{IgnoreSignals: true, Listener: ln})

	conn := dial(t, r.addr)
	br := bufio.NewReader(conn)
	_, err = io.WriteString(conn, "GET /slow HTTP/1.1\r\nHost: x\r\n\r\n")
	require.NoError(t, err)
	<-entered
	close(ln.fail)
	r.requireRunning(t) // the in-flight request drains first
	close(release)
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	resp.Body.Close()

	err = r.wait(t)
	require.ErrorContains(t, err, "httpserver: serve: accept failed")
	require.NotErrorIs(t, err, httpserver.ErrShutdownIncomplete)

	// The keep-alive connection is closed, not left serving.
	_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	if err == nil {
		_, err = http.ReadResponse(br, nil)
	}
	require.Error(t, err)
}

// closeErrListener fails to close with err.
type closeErrListener struct {
	net.Listener
	err error
}

func (l closeErrListener) Close() error {
	l.Listener.Close()
	return l.err
}

// A listener that fails to close after requests drained is reported as
// such, even when its error wraps a context error.
func TestListenerCloseError(t *testing.T) {
	for _, closeErr := range []error{
		errors.New("close failed"),
		fmt.Errorf("close failed: %w", context.Canceled),
		fmt.Errorf("close failed: %w", context.DeadlineExceeded),
	} {
		t.Run(closeErr.Error(), func(t *testing.T) {
			inner, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			r := start(t, ok, httpserver.Config{IgnoreSignals: true, Listener: closeErrListener{inner, closeErr}})
			resp, err := http.Get(r.url("/")) // Serve is running
			require.NoError(t, err)
			resp.Body.Close()

			r.cancel()
			err = r.wait(t)
			require.ErrorIs(t, err, closeErr)
			require.ErrorContains(t, err, "httpserver: close listener: close failed")
			require.NotErrorIs(t, err, httpserver.ErrShutdownIncomplete)
		})
	}
}

// With ctx already done, Shutdown may finish before Serve takes the
// listener, and Serve then closes it itself and returns ErrServerClosed.
// The close error is reported whichever path closed the listener.
func TestListenerCloseErrorAtStartup(t *testing.T) {
	for range 20 {
		inner, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		srv := httpserver.New(ok, httpserver.Config{IgnoreSignals: true, Listener: closeErrListener{inner, errors.New("close failed")}})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err = srv.Run(ctx)
		require.ErrorContains(t, err, "httpserver: close listener: close failed")
		require.NotErrorIs(t, err, httpserver.ErrShutdownIncomplete)
	}
}

// slowCloseListener takes longer than the grace period to close, and fails
// with a bare context error.
type slowCloseListener struct {
	net.Listener
	delay time.Duration
}

func (l slowCloseListener) Close() error {
	time.Sleep(l.delay)
	l.Listener.Close()
	return context.DeadlineExceeded
}

// A listener close that outlasts the grace period, with no request in
// flight, is a close error, not an incomplete drain, even though its error
// equals the grace context's.
func TestSlowListenerCloseIsNotIncompleteDrain(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ln := slowCloseListener{inner, 150 * time.Millisecond}
	r := start(t, ok, httpserver.Config{IgnoreSignals: true, Listener: ln, ShutdownTimeout: 50 * time.Millisecond})
	resp, err := http.Get(r.url("/")) // Serve is running
	require.NoError(t, err)
	resp.Body.Close()

	r.cancel()
	err = r.wait(t)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "httpserver: close listener:")
	require.NotErrorIs(t, err, httpserver.ErrShutdownIncomplete)
}

// wrappedClosedListener fails Accept with an error that wraps
// http.ErrServerClosed, before any shutdown.
type wrappedClosedListener struct{ net.Listener }

func (l wrappedClosedListener) Accept() (net.Conn, error) {
	return nil, fmt.Errorf("socket gone: %w", http.ErrServerClosed)
}

// Only the bare http.ErrServerClosed that Shutdown causes is expected; a
// listener error that wraps it is still reported.
func TestWrappedServerClosedIsReported(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := httpserver.New(ok, httpserver.Config{IgnoreSignals: true, Listener: wrappedClosedListener{inner}})
	err = srv.Run(context.Background())
	require.ErrorContains(t, err, "httpserver: serve: socket gone")
}

// bareClosedListener fails Accept with http.ErrServerClosed itself.
type bareClosedListener struct{ net.Listener }

func (l bareClosedListener) Accept() (net.Conn, error) { return nil, http.ErrServerClosed }

// A listener that stops on its own with the bare sentinel, before any
// shutdown, is still a serve failure, not a clean shutdown.
func TestBareServerClosedFromListenerIsReported(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := httpserver.New(ok, httpserver.Config{IgnoreSignals: true, Listener: bareClosedListener{inner}})
	err = srv.Run(context.Background())
	require.ErrorContains(t, err, "httpserver: serve: listener accept:")
	require.ErrorIs(t, err, http.ErrServerClosed)
}

func TestShutdownDrainsInFlightRequests(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var reqErr error
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		reqErr = r.Context().Err()
		io.WriteString(w, "drained")
	})
	shutdown := make(chan struct{})
	r := start(t, h, httpserver.Config{IgnoreSignals: true, OnShutdown: func() { close(shutdown) }})

	type result struct {
		body string
		err  error
	}
	got := make(chan result, 1)
	go func() {
		resp, err := http.Get(r.url("/"))
		if err != nil {
			got <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		got <- result{string(b), err}
	}()
	<-entered

	r.cancel()
	<-shutdown
	// Shutdown closed the listener: new connections are refused.
	require.Eventually(t, func() bool {
		c, err := net.Dial("tcp", r.addr)
		if err == nil {
			c.Close()
		}
		return err != nil
	}, 2*time.Second, 10*time.Millisecond)
	r.requireRunning(t)

	close(release)
	res := <-got
	require.NoError(t, res.err)
	require.Equal(t, "drained", res.body)
	require.NoError(t, reqErr, "cancelling Run's context does not cancel in-flight requests")
	require.NoError(t, r.wait(t))
}

func TestShutdownGraceExpires(t *testing.T) {
	entered := make(chan struct{})
	canceled := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		close(canceled)
	})
	r := start(t, h, httpserver.Config{IgnoreSignals: true, ShutdownTimeout: 200 * time.Millisecond})
	go http.Get(r.url("/"))
	<-entered

	began := time.Now()
	r.cancel()
	err := r.wait(t)
	require.ErrorIs(t, err, httpserver.ErrShutdownIncomplete)
	require.ErrorContains(t, err, "grace period of 200ms expired")
	require.GreaterOrEqual(t, time.Since(began), 200*time.Millisecond)
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("request context was not canceled when its connection was closed")
	}
}

func TestShutdownClosesIdleConnections(t *testing.T) {
	r := start(t, ok, httpserver.Config{IgnoreSignals: true})
	conn := dial(t, r.addr)
	_, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	resp.Body.Close()

	r.cancel()
	require.NoError(t, r.wait(t))
	requireClosed(t, conn, time.Second)
}

func TestReadHeaderTimeout(t *testing.T) {
	r := start(t, ok, httpserver.Config{IgnoreSignals: true, ReadHeaderTimeout: 200 * time.Millisecond})
	conn := dial(t, r.addr)
	_, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\n")
	require.NoError(t, err)
	requireClosed(t, conn, 2*time.Second)
}

func TestReadTimeoutStopsTricklingBody(t *testing.T) {
	readErr := make(chan error, 1)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		readErr <- err
	})
	r := start(t, h, httpserver.Config{IgnoreSignals: true, ReadTimeout: 300 * time.Millisecond})
	conn := dial(t, r.addr)
	_, err := io.WriteString(conn, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\npart")
	require.NoError(t, err)

	select {
	case err := <-readErr:
		var ne net.Error
		require.ErrorAs(t, err, &ne)
		require.True(t, ne.Timeout())
	case <-time.After(2 * time.Second):
		t.Fatal("body read was not cut off")
	}
}

func TestRegistryBodyReadTimeoutResponse(t *testing.T) {
	reg := httpregistry.New(func(httpregistry.Spec[struct{}]) ([]httpregistry.Stage, error) { return nil, nil }, httpregistry.Config{})
	// Keep the default relationship between the server's read timeout
	// and the registry's write deadline without waiting tens of seconds.
	const scale = 100
	timeout := reg.Inventory().DefaultRequest.Timeout / scale
	spec := httpregistry.Spec[struct{}]{Method: "POST", Path: "/", Request: httpregistry.RequestPolicy{Timeout: timeout}}
	reg.Handle(spec, httpregistry.Custom(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Errorf("body read returned %v, want a timeout", err)
			return
		}
		// Allow for some work between the failed read and the response.
		time.Sleep(20 * time.Millisecond)
		http.Error(w, "body timeout", http.StatusRequestTimeout)
	})))
	r := start(t, reg.Handler(), httpserver.Config{IgnoreSignals: true, ReadTimeout: httpserver.DefaultReadTimeout / scale})
	conn := dial(t, r.addr)
	require.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
	_, err := io.WriteString(conn, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nab")
	require.NoError(t, err)

	// A write can succeed in net/http's buffer but fail at the final flush.
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusRequestTimeout, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "body timeout\n", string(body))
}

// The registry's per-endpoint timeouts and the server's defaults work
// together: a default endpoint's request runs under ReadTimeout, while one
// declaring NoTimeout reads a body for longer than ReadTimeout.
func TestRegistryNoTimeoutLiftsReadTimeout(t *testing.T) {
	type meta struct{}
	reg := httpregistry.New(func(httpregistry.Spec[meta]) ([]httpregistry.Stage, error) { return nil, nil }, httpregistry.Config{})
	read := func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Write(b)
	}
	reg.Handle(httpregistry.Spec[meta]{Method: "POST", Path: "/upload", Request: httpregistry.RequestPolicy{Timeout: httpregistry.NoTimeout, CrossOrigin: httpregistry.CrossOriginAllow}}, httpregistry.Custom(http.HandlerFunc(read)))
	reg.Handle(httpregistry.Spec[meta]{Method: "POST", Path: "/default", Request: httpregistry.RequestPolicy{CrossOrigin: httpregistry.CrossOriginAllow}}, httpregistry.Custom(http.HandlerFunc(read)))
	r := start(t, reg.Handler(), httpserver.Config{IgnoreSignals: true, ReadTimeout: 200 * time.Millisecond})

	post := func(path string) (string, error) {
		pr, pw := io.Pipe()
		go func() {
			pw.Write([]byte("slow "))
			time.Sleep(400 * time.Millisecond)
			pw.Write([]byte("body"))
			pw.Close()
		}()
		req, err := http.NewRequest("POST", r.url(path), pr)
		if err != nil {
			return "", err
		}
		req.ContentLength = 9
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return string(b), err
	}

	body, err := post("/upload")
	require.NoError(t, err)
	require.Equal(t, "slow body", body)

	// The body read fails with a timeout, and the handler's answer still
	// reaches the client.
	body, err = post("/default")
	require.NoError(t, err)
	require.Contains(t, body, "i/o timeout")
}

func TestWriteTimeout(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		io.WriteString(w, "late")
	})
	r := start(t, h, httpserver.Config{IgnoreSignals: true, WriteTimeout: 100 * time.Millisecond})
	resp, err := http.Get(r.url("/"))
	if err == nil {
		defer resp.Body.Close()
		_, err = io.ReadAll(resp.Body)
	}
	require.Error(t, err, "a response written after WriteTimeout does not arrive")
}

func TestIdleTimeout(t *testing.T) {
	r := start(t, ok, httpserver.Config{IgnoreSignals: true, IdleTimeout: 200 * time.Millisecond})
	conn := dial(t, r.addr)
	_, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	require.NoError(t, err)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	resp.Body.Close()
	requireClosed(t, conn, 2*time.Second)
}

func TestMaxHeaderBytes(t *testing.T) {
	r := start(t, ok, httpserver.Config{IgnoreSignals: true, MaxHeaderBytes: 1 << 10})
	req, err := http.NewRequest("GET", r.url("/"), nil)
	require.NoError(t, err)
	req.Header.Set("X-Big", strings.Repeat("a", 8<<10))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusRequestHeaderFieldsTooLarge, resp.StatusCode)

	resp, err = http.Get(r.url("/"))
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestRequestContextKeepsRunValues(t *testing.T) {
	type key struct{}
	got := make(chan any, 1)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got <- r.Context().Value(key{}) })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := httpserver.New(h, httpserver.Config{Listener: ln, IgnoreSignals: true})
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, "v"))
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	resp, err := http.Get("http://" + ln.Addr().String())
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, "v", <-got)
	cancel()
	require.NoError(t, <-done)
}
