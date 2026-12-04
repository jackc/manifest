package httpregistry_test

import (
	"bufio"
	"context"
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"

	"github.com/jackc/manifest/httpregistry"
	"github.com/stretchr/testify/require"
)

// timeoutRegistry registers h at GET and POST /{rest...} with the given
// request and response policies.
func timeoutRegistry(cfg httpregistry.Config, req httpregistry.RequestPolicy, resp httpregistry.ResponsePolicy, h http.HandlerFunc) http.Handler {
	r := httpregistry.New(compiler, cfg)
	for _, m := range []string{"GET", "POST"} {
		r.Handle(httpregistry.Spec[metadata]{Method: m, Path: "/{rest...}", Metadata: metadata{Public: true}, Request: req, Response: resp}, httpregistry.Custom(h))
	}
	return r.Handler()
}

func TestTimeoutDeclarations(t *testing.T) {
	unmatched := &httpregistry.Unmatched{Name: "unmatched", Handle: func(http.ResponseWriter, *http.Request, []string) {}}
	r := httpregistry.New(compiler, httpregistry.Config{Unmatched: unmatched})
	ok := httpregistry.Custom(http.NotFoundHandler())
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/default"}, ok)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/short", Request: httpregistry.RequestPolicy{Timeout: 250 * time.Millisecond}}, ok)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/events", Request: httpregistry.RequestPolicy{Timeout: httpregistry.NoTimeout}}, ok)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/off", When: &httpregistry.Condition{Name: "off"}, Request: httpregistry.RequestPolicy{Timeout: time.Minute}}, ok)
	inv := r.Inventory()
	got := map[string]time.Duration{}
	for _, e := range inv.Endpoints {
		got[e.Path] = e.Request.Timeout
	}
	require.Equal(t, map[string]time.Duration{"/default": 30 * time.Second, "/short": 250 * time.Millisecond, "/events": httpregistry.NoTimeout, "/off": time.Minute}, got)
	require.Equal(t, 30*time.Second, inv.DefaultRequest.Timeout)
	require.Equal(t, 30*time.Second, inv.Unmatched.Request.Timeout)

	data, err := json.Marshal(inv)
	require.NoError(t, err)
	require.Contains(t, string(data), `"default_request":{"max_body_bytes":1048576,"cross_origin":"protect","rate_limits":["default"],"timeout":"30s"}`)
	require.Contains(t, string(data), `"timeout":"250ms"`)
	require.Contains(t, string(data), `"timeout":"none"`)
	require.Contains(t, string(data), `"timeout":"1m0s"`)

	// A registry default flows to endpoints and the unmatched handler.
	r = httpregistry.New(compiler, httpregistry.Config{Unmatched: unmatched, Request: httpregistry.RequestPolicy{Timeout: httpregistry.NoTimeout}})
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a"}, ok)
	inv = r.Inventory()
	require.Equal(t, httpregistry.NoTimeout, inv.DefaultRequest.Timeout)
	require.Equal(t, httpregistry.NoTimeout, inv.Unmatched.Request.Timeout)
	require.Equal(t, httpregistry.NoTimeout, inv.Endpoints[0].Request.Timeout)

	const invalid = "httpregistry: request timeout must be positive or NoTimeout"
	require.PanicsWithValue(t, invalid, func() {
		httpregistry.New(compiler, httpregistry.Config{Request: httpregistry.RequestPolicy{Timeout: -2}})
	})
	require.PanicsWithValue(t, invalid, func() {
		r := httpregistry.New(compiler, httpregistry.Config{})
		r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a", Request: httpregistry.RequestPolicy{Timeout: -time.Second}}, ok)
	})
}

func TestTimeoutSetsContextDeadlineFromArrival(t *testing.T) {
	var stageStart time.Time
	cfg := httpregistry.Config{Stages: []httpregistry.Stage{{Name: "slow", Wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			stageStart = time.Now()
			_, ok := r.Context().Deadline()
			require.False(t, ok, "global stages run before an endpoint is entered")
			next.ServeHTTP(w, r)
		})
	}}}}
	var deadline time.Time
	var hasDeadline bool
	h := timeoutRegistry(cfg, httpregistry.RequestPolicy{Timeout: time.Second}, httpregistry.ResponsePolicy{}, func(w http.ResponseWriter, r *http.Request) {
		deadline, hasDeadline = r.Context().Deadline()
	})
	// A recorder cannot set connection deadlines; the context's applies.
	require.Equal(t, 200, request(h, "GET", "/x", "").Code)
	require.True(t, hasDeadline)
	require.False(t, deadline.After(stageStart.Add(time.Second)), "counted from arrival, before the stages ran")
	require.True(t, deadline.After(stageStart.Add(900*time.Millisecond)))

	h = timeoutRegistry(cfg, httpregistry.RequestPolicy{Timeout: httpregistry.NoTimeout}, httpregistry.ResponsePolicy{}, func(w http.ResponseWriter, r *http.Request) {
		_, hasDeadline = r.Context().Deadline()
	})
	require.Equal(t, 200, request(h, "GET", "/x", "").Code)
	require.False(t, hasDeadline)
}

func TestTimedOutHandlerThatWroteNothingGets503(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	var ctxErr error
	h := timeoutRegistry(cfg, httpregistry.RequestPolicy{Timeout: 20 * time.Millisecond}, httpregistry.ResponsePolicy{}, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "half=done")
		<-r.Context().Done()
		ctxErr = r.Context().Err()
	})
	w := request(h, "GET", "/x", "")
	require.ErrorIs(t, ctxErr, context.DeadlineExceeded)
	require.Equal(t, 503, w.Code)
	require.Equal(t, "Service Unavailable\n", w.Body.String())
	require.Empty(t, w.Header().Get("Set-Cookie"), "headers from the unfinished handler are dropped")
	require.NotEmpty(t, w.Header().Get(httpregistry.RequestIDHeader))
	require.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"), "the endpoint's security headers apply")
	require.Empty(t, w.Header().Get("Connection"), "no read deadline was set, so the connection is kept")
	rec := out.one(t)
	require.Equal(t, "ERROR", rec["level"])
	require.EqualValues(t, 503, rec["http.response.status_code"])
	require.Equal(t, true, rec["http.request.timed_out"])
	require.NotContains(t, rec, "http.request.canceled")
}

func TestTimedOutResponseTheHandlerWroteStands(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	h := timeoutRegistry(cfg, httpregistry.RequestPolicy{Timeout: 20 * time.Millisecond}, httpregistry.ResponsePolicy{}, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		w.WriteHeader(201)
		_, _ = io.WriteString(w, "created")
	})
	w := request(h, "POST", "/x", "")
	require.Equal(t, 201, w.Code)
	require.Equal(t, "created", w.Body.String())
	rec := out.one(t)
	require.Equal(t, "WARN", rec["level"], "a late success is still worth a look")
	require.Equal(t, true, rec["http.request.timed_out"])
}

func TestHandlerThatWritesNothingBeforeItsDeadlineIs200(t *testing.T) {
	var cfg httpregistry.Config
	rec := capture(&cfg)
	h := timeoutRegistry(cfg, httpregistry.RequestPolicy{Timeout: time.Second}, httpregistry.ResponsePolicy{}, func(http.ResponseWriter, *http.Request) {})
	require.Equal(t, 200, request(h, "GET", "/x", "").Code)
	require.False(t, rec.TimedOut)
}

func TestCustomTimedOut(t *testing.T) {
	var cfg httpregistry.Config
	rec := capture(&cfg)
	cfg.TimedOut = func(w http.ResponseWriter, r *http.Request) {
		require.NotEmpty(t, httpregistry.RequestID(r.Context()))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(504)
		_, _ = io.WriteString(w, `{"error":"timeout"}`)
	}
	wait := func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	w := request(timeoutRegistry(cfg, httpregistry.RequestPolicy{Timeout: 10 * time.Millisecond}, httpregistry.ResponsePolicy{}, wait), "GET", "/x", "")
	require.Equal(t, 504, w.Code)
	require.Equal(t, `{"error":"timeout"}`, w.Body.String())
	require.True(t, rec.TimedOut)
	require.Equal(t, 504, rec.Status)

	cfg.TimedOut = func(http.ResponseWriter, *http.Request) {}
	w = request(timeoutRegistry(cfg, httpregistry.RequestPolicy{Timeout: 10 * time.Millisecond}, httpregistry.ResponsePolicy{}, wait), "GET", "/x", "")
	require.Equal(t, 503, w.Code, "a TimedOut that writes nothing still answers 503")
}

func TestTimedOutPanicIsRecovered(t *testing.T) {
	var cfg httpregistry.Config
	rec := capture(&cfg)
	h := timeoutRegistry(cfg, httpregistry.RequestPolicy{Timeout: 10 * time.Millisecond}, httpregistry.ResponsePolicy{}, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		panic("late")
	})
	require.Equal(t, 500, request(h, "GET", "/x", "").Code)
	require.True(t, rec.TimedOut)
	require.Equal(t, "late", rec.Panic)
}

func TestUnmatchedHandlerHasItsTimeout(t *testing.T) {
	var cfg httpregistry.Config
	rec := capture(&cfg)
	cfg.Unmatched = &httpregistry.Unmatched{
		Name:    "unmatched",
		Request: httpregistry.RequestPolicy{Timeout: 10 * time.Millisecond},
		Handle:  func(w http.ResponseWriter, r *http.Request, _ []string) { <-r.Context().Done() },
	}
	r := httpregistry.New(compiler, cfg)
	require.Equal(t, 503, request(r.Handler(), "GET", "/nowhere", "").Code)
	require.True(t, rec.TimedOut)
}

// The tests below need a real connection, since a recorder cannot set
// deadlines.

func TestTimeoutResponseOutlastsServerWriteTimeout(t *testing.T) {
	cfg, out := slogConfig(slog.LevelInfo)
	done := make(chan struct{})
	srv := httptest.NewUnstartedServer(signalDone(timeoutRegistry(cfg, httpregistry.RequestPolicy{Timeout: 200 * time.Millisecond}, httpregistry.ResponsePolicy{}, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		require.ErrorIs(t, r.Context().Err(), context.DeadlineExceeded)
		// Past the server's WriteTimeout, before the registry's write
		// deadline (deadline + 200ms).
		time.Sleep(100 * time.Millisecond)
	}), done))
	srv.Config.WriteTimeout = 200 * time.Millisecond
	srv.Start()
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, 503, resp.StatusCode)
	require.Equal(t, "Service Unavailable\n", string(body))
	<-done
	rec := out.one(t)
	require.Equal(t, true, rec["http.request.timed_out"])
	require.NotContains(t, rec, "http.request.canceled")
}

func TestTimeoutDoesNotBoundReadingTheBody(t *testing.T) {
	// A slow body is the server's ReadTimeout's to bound; NoTimeout lifts it.
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		readErr bool
	}{
		{name: "timeout", timeout: time.Second, readErr: true},
		{name: "NoTimeout", timeout: httpregistry.NoTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(timeoutRegistry(httpregistry.Config{}, httpregistry.RequestPolicy{Timeout: tc.timeout}, httpregistry.ResponsePolicy{}, func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, "slow body", http.StatusRequestTimeout)
					return
				}
				_, _ = w.Write(b)
			}))
			srv.Config.ReadTimeout = 100 * time.Millisecond
			srv.Start()
			defer srv.Close()

			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			require.NoError(t, err)
			defer conn.Close()
			_, err = io.WriteString(conn, "POST /upload HTTP/1.1\r\nHost: test\r\nContent-Length: 8\r\n\r\nslow")
			require.NoError(t, err)
			// Past the server's ReadTimeout, within the endpoint's timeout.
			time.Sleep(200 * time.Millisecond)
			_, _ = io.WriteString(conn, "body")
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if tc.readErr {
				// The server's ReadTimeout cut the body off.
				require.NoError(t, err)
				require.Equal(t, http.StatusRequestTimeout, resp.StatusCode)
				return
			}
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, "slowbody", string(body))
		})
	}
}

func TestNoTimeoutOverridesServerWriteTimeout(t *testing.T) {
	srv := httptest.NewUnstartedServer(timeoutRegistry(httpregistry.Config{}, httpregistry.RequestPolicy{Timeout: httpregistry.NoTimeout}, httpregistry.ResponsePolicy{}, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = io.WriteString(w, "late but allowed")
	}))
	srv.Config.WriteTimeout = 50 * time.Millisecond
	srv.Start()
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, "late but allowed", string(body))
}

func TestStreamingWritesFailAfterTheWriteDeadline(t *testing.T) {
	done := make(chan struct{})
	var early, late error
	srv := httptest.NewServer(signalDone(timeoutRegistry(httpregistry.Config{}, httpregistry.RequestPolicy{Timeout: 100 * time.Millisecond}, httpregistry.ResponsePolicy{Buffer: httpregistry.Streaming}, func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		<-r.Context().Done()
		// Writing may go on for a further Timeout after the deadline.
		_, _ = io.WriteString(w, "on time\n")
		early = rc.Flush()
		time.Sleep(150 * time.Millisecond)
		_, _ = io.WriteString(w, strings.Repeat("too late\n", 1<<16))
		late = rc.Flush()
	}), done))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	require.NoError(t, err)
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "on time\n", line)
	<-done
	_ = resp.Body.Close()
	require.NoError(t, early)
	var netErr net.Error
	require.ErrorAs(t, late, &netErr)
	require.True(t, netErr.Timeout())
}

func TestDeadlinesDoNotOutliveTheRequest(t *testing.T) {
	h := timeoutRegistry(httpregistry.Config{}, httpregistry.RequestPolicy{Timeout: 50 * time.Millisecond}, httpregistry.ResponsePolicy{}, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	get := func() bool {
		var reused bool
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }})
		req, err := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
		require.NoError(t, err)
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, err)
		require.Equal(t, "ok", string(body))
		return reused
	}
	get()
	// Past the first request's write deadline.
	time.Sleep(200 * time.Millisecond)
	require.True(t, get(), "the idle connection is reused and serves the next request")
}

func TestTimeoutWithoutDeadlineSupport(t *testing.T) {
	// A writer that hides ResponseController's methods: the context's
	// deadline still applies.
	var ctxErr error
	h := timeoutRegistry(httpregistry.Config{}, httpregistry.RequestPolicy{Timeout: 10 * time.Millisecond}, httpregistry.ResponsePolicy{}, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		ctxErr = r.Context().Err()
	})
	w := httptest.NewRecorder()
	h.ServeHTTP(struct{ http.ResponseWriter }{w}, httptest.NewRequest("GET", "/x", nil))
	require.True(t, errors.Is(ctxErr, context.DeadlineExceeded))
	require.Equal(t, 503, w.Code)
}

// getReused sends a request with the client and reports the response body and
// whether the client reused a connection.
func getReused(t *testing.T, client *http.Client, method, url, body string) (string, bool) {
	t.Helper()
	var reused bool
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }})
	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	require.NoError(t, err)
	if body == "" {
		req.Body = http.NoBody
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	return string(got), reused
}

func TestTimeoutDoesNotCancelTheConnectionsNextRequest(t *testing.T) {
	// A stage that reads the body before the endpoint is entered.
	readFirst := httpregistry.Stage{Name: "read-first", Wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Read-First") != "" {
				b, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(strings.NewReader(string(b)))
			}
			next.ServeHTTP(w, r)
		})
	}}
	h := timeoutRegistry(httpregistry.Config{Stages: []httpregistry.Stage{readFirst}}, httpregistry.RequestPolicy{Timeout: 200 * time.Millisecond}, httpregistry.ResponsePolicy{}, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if r.URL.Path == "/next" {
			_, _ = io.WriteString(w, fmt.Sprint(r.Context().Err()))
			return
		}
		<-r.Context().Done()
		// Still running at 300ms, where a read deadline the registry once
		// set (deadline + 100ms) fired during net/http's background read and
		// canceled the connection's context; back before the write deadline
		// (deadline + 200ms).
		time.Sleep(150 * time.Millisecond)
	})
	// Wrappers outside the registry.
	maxBytes := func(h http.Handler) http.Handler { return http.MaxBytesHandler(h, 1<<20) }
	readOutside := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(strings.NewReader(string(b)))
			h.ServeHTTP(w, r)
		})
	}
	for _, tc := range []struct {
		name, method, body string
		readFirst          bool
		outer              func(http.Handler) http.Handler
	}{
		{name: "no body", method: "GET"},
		{name: "body read by the handler", method: "POST", body: "data"},
		{name: "body read before the endpoint", method: "POST", body: "data", readFirst: true},
		{name: "no body under MaxBytesHandler", method: "GET", outer: maxBytes},
		{name: "body under MaxBytesHandler", method: "POST", body: "data", outer: maxBytes},
		{name: "body read outside the registry", method: "POST", body: "data", outer: readOutside},
	} {
		t.Run(tc.name, func(t *testing.T) {
			served := h
			if tc.outer != nil {
				served = tc.outer(h)
			}
			srv := httptest.NewServer(served)
			defer srv.Close()
			client := srv.Client()
			if tc.readFirst {
				client = &http.Client{Transport: headerTransport{client.Transport, "Read-First"}}
			}
			body, _ := getReused(t, client, tc.method, srv.URL+"/slow", tc.body)
			require.Equal(t, "Service Unavailable\n", body)
			body, reused := getReused(t, client, "GET", srv.URL+"/next", "")
			require.True(t, reused)
			require.Equal(t, "<nil>", body, "the next request's context is live")
		})
	}
}

type headerTransport struct {
	http.RoundTripper
	header string
}

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(t.header, "1")
	return t.RoundTripper.RoundTrip(r)
}

func TestNoTimeoutEndpointOutlastsTheDefaultInGlobalStages(t *testing.T) {
	slow := httpregistry.Stage{Name: "slow", Wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(170 * time.Millisecond)
			next.ServeHTTP(w, r)
		})
	}}
	cfg := httpregistry.Config{Stages: []httpregistry.Stage{slow}, Request: httpregistry.RequestPolicy{Timeout: 50 * time.Millisecond}}
	h := timeoutRegistry(cfg, httpregistry.RequestPolicy{Timeout: httpregistry.NoTimeout}, httpregistry.ResponsePolicy{}, func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		_, _ = fmt.Fprintf(w, "%s %v %v", b, err, r.Context().Err())
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	body, _ := getReused(t, srv.Client(), "GET", srv.URL+"/a", "")
	require.Equal(t, " <nil> <nil>", body)
	body, _ = getReused(t, srv.Client(), "POST", srv.URL+"/a", "data")
	require.Equal(t, "data <nil> <nil>", body)
}

func TestRequestPolicyJSONRoundTrip(t *testing.T) {
	for _, p := range []httpregistry.RequestPolicy{
		{MaxBodyBytes: 8, CrossOrigin: httpregistry.CrossOriginAllow, Timeout: httpregistry.NoTimeout},
		{RateLimits: []string{httpregistry.NoRateLimit}},
		{RateLimits: []string{"login-ip", "login-global"}},
		{MaxBodyBytes: httpregistry.NoBodyLimit, CrossOrigin: httpregistry.CrossOriginProtect, Timeout: 1500 * time.Millisecond},
		{},
	} {
		data, err := json.Marshal(p)
		require.NoError(t, err)
		var got httpregistry.RequestPolicy
		require.NoError(t, json.Unmarshal(data, &got), "%s", data)
		require.Equal(t, p, got, "%s", data)
		data, err = jsonv1.Marshal(p)
		require.NoError(t, err)
		got = httpregistry.RequestPolicy{}
		require.NoError(t, jsonv1.Unmarshal(data, &got), "%s", data)
		require.Equal(t, p, got, "%s", data)
	}

	var got httpregistry.RequestPolicy
	require.NoError(t, json.Unmarshal([]byte(`{"max_body_bytes":4}`), &got))
	require.Equal(t, httpregistry.RequestPolicy{MaxBodyBytes: 4}, got, "a missing timeout takes the default")
	require.ErrorContains(t, json.Unmarshal([]byte(`{"timeout":"soon"}`), &got), "httpregistry: request timeout")
	require.ErrorContains(t, json.Unmarshal([]byte(`{"timeout":"-1s"}`), &got), "negative")

	// Decoding changes only the fields present, as for a plain struct.
	got = httpregistry.RequestPolicy{MaxBodyBytes: 4096, Timeout: time.Second}
	require.NoError(t, json.Unmarshal([]byte(`{"cross_origin":"allow"}`), &got))
	require.Equal(t, httpregistry.RequestPolicy{MaxBodyBytes: 4096, CrossOrigin: httpregistry.CrossOriginAllow, Timeout: time.Second}, got)
	got = httpregistry.RequestPolicy{MaxBodyBytes: 4096}
	require.NoError(t, jsonv1.Unmarshal([]byte(`{"timeout":"none"}`), &got))
	require.Equal(t, httpregistry.RequestPolicy{MaxBodyBytes: 4096, Timeout: httpregistry.NoTimeout}, got)

	// The caller's options apply to the policy's fields.
	require.Error(t, json.Unmarshal([]byte(`{"max_body_byte":4}`), &got, json.RejectUnknownMembers(true)))
	require.NoError(t, json.Unmarshal([]byte(`{"MAX_BODY_BYTES":4}`), &got, json.MatchCaseInsensitiveNames(true)))
	require.Equal(t, int64(4), got.MaxBodyBytes)
	dec := jsonv1.NewDecoder(strings.NewReader(`{"max_body_byte":4}`))
	dec.DisallowUnknownFields()
	require.Error(t, dec.Decode(&got))

	// A whole inventory decodes with its timeouts.
	r := httpregistry.New(compiler, httpregistry.Config{})
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/events", Request: httpregistry.RequestPolicy{Timeout: httpregistry.NoTimeout}}, httpregistry.Custom(http.NotFoundHandler()))
	data, err := json.Marshal(r.Inventory())
	require.NoError(t, err)
	var inv httpregistry.Inventory[metadata]
	require.NoError(t, json.Unmarshal(data, &inv))
	require.Equal(t, httpregistry.NoTimeout, inv.Endpoints[0].Request.Timeout)
	require.Equal(t, 30*time.Second, inv.DefaultRequest.Timeout)
}
