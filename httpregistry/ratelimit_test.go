package httpregistry_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/jackc/manifest/httpregistry"
	"github.com/stretchr/testify/require"
)

func requestFrom(method, path, remote string) *http.Request {
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = remote
	return req
}

var okHandler = httpregistry.Custom(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(w, "ok")
}))

func TestRateLimitByClientIP(t *testing.T) {
	var rec httpregistry.RequestRecord
	r := httpregistry.New(compiler, httpregistry.Config{
		Log: &httpregistry.RequestLog{Name: "capture", Write: func(_ context.Context, r httpregistry.RequestRecord) { rec = r }},
		RateLimit: httpregistry.RateLimitConfig{Limits: []httpregistry.RateLimit{
			{Name: "login-ip", Key: httpregistry.KeyClientIP, Limit: 2, Per: time.Minute},
		}},
	})
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/login", Metadata: metadata{Public: true},
		Request: httpregistry.RequestPolicy{RateLimits: []string{"login-ip"}}}, okHandler)
	h := r.Handler()

	for range 2 {
		w := serve(h, requestFrom("POST", "/login", "192.0.2.1:1"))
		require.Equal(t, 200, w.Code)
		require.Empty(t, rec.RateLimited)
	}
	w := serve(h, requestFrom("POST", "/login", "192.0.2.1:2"))
	require.Equal(t, 429, w.Code)
	require.Equal(t, "30", w.Header().Get("Retry-After"), "one of 2 a minute refills in 30s")
	require.Equal(t, "Too Many Requests\n", w.Body.String())
	require.Equal(t, "login-ip", rec.RateLimited)
	require.Equal(t, 429, rec.Status)
	require.NoError(t, rec.Err)

	w = serve(h, requestFrom("POST", "/login", "192.0.2.2:1"))
	require.Equal(t, 200, w.Code, "another client has its own bucket")
}

func TestRateLimitClientIPGroupsIPv6ByNetwork(t *testing.T) {
	store := &bucketStore{}
	limit := func(prefix int) http.Handler {
		r := httpregistry.New(compiler, httpregistry.Config{
			RateLimit: httpregistry.RateLimitConfig{
				ClientIPv6Prefix: prefix,
				Limits:           []httpregistry.RateLimit{{Name: "ip", Key: httpregistry.KeyClientIP, Limit: 2, Per: time.Minute, Store: store}},
			},
		})
		r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/", Metadata: metadata{Public: true},
			Request: httpregistry.RequestPolicy{RateLimits: []string{"ip"}}}, okHandler)
		return r.Handler()
	}

	t.Run("one /64 shares a bucket", func(t *testing.T) {
		h := limit(0)
		require.Equal(t, 200, serve(h, requestFrom("GET", "/", "[2001:db8:1:2::1]:1")).Code)
		require.Equal(t, 200, serve(h, requestFrom("GET", "/", "[2001:db8:1:2:aaaa:bbbb:cccc:dddd]:1")).Code)
		require.Equal(t, 429, serve(h, requestFrom("GET", "/", "[2001:db8:1:2:ffff::9]:1")).Code, "another address in the /64 finds the bucket empty")
		require.Equal(t, "ip:2001:db8:1:2::/64", store.last())
		require.Equal(t, 200, serve(h, requestFrom("GET", "/", "[2001:db8:1:3::1]:1")).Code, "the neighboring /64 has its own bucket")
		require.Equal(t, "ip:2001:db8:1:3::/64", store.last())
	})

	t.Run("IPv4 and IPv4-mapped are keyed by address", func(t *testing.T) {
		h := limit(0)
		require.Equal(t, 200, serve(h, requestFrom("GET", "/", "198.51.100.1:1")).Code)
		require.Equal(t, "ip:198.51.100.1", store.last())
		require.Equal(t, 200, serve(h, requestFrom("GET", "/", "[::ffff:198.51.100.1]:1")).Code)
		require.Equal(t, "ip:198.51.100.1", store.last(), "a mapped address shares its IPv4 bucket")
		require.Equal(t, 429, serve(h, requestFrom("GET", "/", "198.51.100.1:2")).Code)
		require.Equal(t, 200, serve(h, requestFrom("GET", "/", "198.51.100.2:1")).Code, "a neighboring IPv4 address has its own bucket")
	})

	t.Run("no client IP is not metered", func(t *testing.T) {
		h := limit(0)
		before := store.count()
		for range 3 {
			require.Equal(t, 200, serve(h, requestFrom("GET", "/", "@")).Code)
		}
		require.Equal(t, before, store.count())
	})

	t.Run("configured prefix", func(t *testing.T) {
		h := limit(48)
		require.Equal(t, 200, serve(h, requestFrom("GET", "/", "[2001:db8:5:1::1]:1")).Code)
		require.Equal(t, 200, serve(h, requestFrom("GET", "/", "[2001:db8:5:ffff::1]:1")).Code)
		require.Equal(t, 429, serve(h, requestFrom("GET", "/", "[2001:db8:5:abcd::1]:1")).Code, "one /48 shares a bucket")
		require.Equal(t, "ip:2001:db8:5::/48", store.last())
		require.Equal(t, 200, serve(h, requestFrom("GET", "/", "[2001:db8:6::1]:1")).Code)

		h = limit(128)
		require.Equal(t, 200, serve(h, requestFrom("GET", "/", "[2001:db8:7::1]:1")).Code)
		require.Equal(t, "ip:2001:db8:7::1/128", store.last())
	})

	t.Run("ClientIP keeps the full address", func(t *testing.T) {
		var got netip.Addr
		r := httpregistry.New(compiler, httpregistry.Config{})
		r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/", Metadata: metadata{Public: true}},
			httpregistry.Custom(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = httpregistry.ClientIP(r.Context()) })))
		require.Equal(t, 200, serve(r.Handler(), requestFrom("GET", "/", "[2001:db8:1:2::77]:1")).Code)
		require.Equal(t, netip.MustParseAddr("2001:db8:1:2::77"), got)
	})

	t.Run("inventory", func(t *testing.T) {
		r := httpregistry.New(compiler, httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{ClientIPv6Prefix: 56}})
		require.Equal(t, 56, r.Inventory().RateLimit.ClientIPv6Prefix)
		data, err := json.Marshal(r.Inventory().RateLimit)
		require.NoError(t, err)
		require.Contains(t, string(data), `"client_ipv6_prefix":56`)
	})
}

// bucketStore is a memory store that records the buckets it is asked for.
type bucketStore struct {
	mu      sync.Mutex
	buckets []string
	used    map[string]int
}

func (s *bucketStore) Allow(_ context.Context, bucket string, limit int, _ time.Duration, _ int) (time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used == nil {
		s.used = map[string]int{}
	}
	s.buckets = append(s.buckets, bucket)
	if s.used[bucket] >= limit {
		return time.Minute, nil
	}
	s.used[bucket]++
	return 0, nil
}

func (s *bucketStore) last() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buckets[len(s.buckets)-1]
}

func (s *bucketStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.buckets)
}

func TestRateLimitsShareBucketsByName(t *testing.T) {
	r := httpregistry.New(compiler, httpregistry.Config{
		RateLimit: httpregistry.RateLimitConfig{Limits: []httpregistry.RateLimit{
			{Name: "auth-ip", Key: httpregistry.KeyClientIP, Limit: 10, Per: time.Minute},
			{Name: "auth-global", Key: httpregistry.KeyGlobal, Limit: 3, Per: time.Hour},
		}},
	})
	limits := httpregistry.RequestPolicy{RateLimits: []string{"auth-ip", "auth-global"}}
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/login", Metadata: metadata{Public: true}, Request: limits}, okHandler)
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/signup", Metadata: metadata{Public: true}, Request: limits}, okHandler)
	h := r.Handler()

	require.Equal(t, 200, serve(h, requestFrom("POST", "/login", "192.0.2.1:1")).Code)
	require.Equal(t, 200, serve(h, requestFrom("POST", "/signup", "192.0.2.2:1")).Code)
	require.Equal(t, 200, serve(h, requestFrom("POST", "/login", "192.0.2.3:1")).Code)
	w := serve(h, requestFrom("POST", "/signup", "192.0.2.4:1"))
	require.Equal(t, 429, w.Code, "the global bucket is shared by every client and endpoint")
	require.Equal(t, "1200", w.Header().Get("Retry-After"))
}

type userKey struct{}

func TestRateLimitsRunAfterStagesWithAppKeys(t *testing.T) {
	signIn := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if u := r.Header.Get("User"); u != "" {
				r = r.WithContext(context.WithValue(r.Context(), userKey{}, u))
			}
			next.ServeHTTP(w, r)
		})
	}
	r := httpregistry.New(func(httpregistry.Spec[metadata]) ([]httpregistry.Stage, error) {
		return []httpregistry.Stage{{Name: "sign-in", Wrap: signIn}}, nil
	}, httpregistry.Config{
		RateLimit: httpregistry.RateLimitConfig{
			Keys: []httpregistry.RateLimitKey{{Name: "user", Key: func(r *http.Request) string {
				u, _ := r.Context().Value(userKey{}).(string)
				return u
			}}},
			Limits: []httpregistry.RateLimit{{Name: "mcp-user", Key: "user", Limit: 1, Per: time.Second}},
		},
	})
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/mcp", Request: httpregistry.RequestPolicy{RateLimits: []string{"mcp-user"}}}, okHandler)
	h := r.Handler()

	post := func(user string) int {
		req := requestFrom("POST", "/mcp", "192.0.2.1:1")
		if user != "" {
			req.Header.Set("User", user)
		}
		return serve(h, req).Code
	}
	require.Equal(t, 200, post("ann"))
	require.Equal(t, 429, post("ann"))
	require.Equal(t, 200, post("bob"))
	require.Equal(t, 200, post(""), "an empty key exempts the request")
	require.Equal(t, 200, post(""))
}

func TestRateLimitDefaults(t *testing.T) {
	inv := func(cfg httpregistry.Config, specs ...httpregistry.Spec[metadata]) httpregistry.Inventory[metadata] {
		r := httpregistry.New(compiler, cfg)
		for _, s := range specs {
			r.Handle(s, okHandler)
		}
		return r.Inventory()
	}

	t.Run("library default", func(t *testing.T) {
		i := inv(httpregistry.Config{}, httpregistry.Spec[metadata]{Method: "GET", Path: "/"})
		require.Equal(t, []string{httpregistry.DefaultRateLimit}, i.DefaultRequest.RateLimits)
		require.Equal(t, []string{httpregistry.DefaultRateLimit}, i.Endpoints[0].Request.RateLimits)
		require.Equal(t, httpregistry.RateLimitEntry{
			Limits: []httpregistry.RateLimitDefinition{
				{Name: "default", Key: "client-ip", Limit: 1200, PerSeconds: 60, Burst: 300, OnError: httpregistry.FailOpen, Store: "memory"},
			},
			Keys:             []string{},
			ClientIPv6Prefix: 64,
			Rejected:         "default",
		}, i.RateLimit)
	})

	t.Run("unmetered endpoint", func(t *testing.T) {
		i := inv(httpregistry.Config{}, httpregistry.Spec[metadata]{Method: "GET", Path: "/", Request: httpregistry.RequestPolicy{RateLimits: []string{httpregistry.NoRateLimit}}})
		require.Equal(t, []string{httpregistry.NoRateLimit}, i.Endpoints[0].Request.RateLimits)
	})

	t.Run("registry default", func(t *testing.T) {
		i := inv(httpregistry.Config{
			RateLimit: httpregistry.RateLimitConfig{Limits: []httpregistry.RateLimit{
				{Name: "default", Key: httpregistry.KeyGlobal, Limit: 5, Per: time.Hour, Burst: 2, OnError: httpregistry.FailClosed, Store: errStore{}},
				{Name: "api", Key: httpregistry.KeyClientIP, Limit: 5, Per: time.Second},
			}},
			Request:   httpregistry.RequestPolicy{RateLimits: []string{"api"}},
			Unmatched: &httpregistry.Unmatched{Name: "unmatched", Handle: func(http.ResponseWriter, *http.Request, []string) {}},
		}, httpregistry.Spec[metadata]{Method: "GET", Path: "/"})
		require.Equal(t, []string{"api"}, i.DefaultRequest.RateLimits)
		require.Equal(t, []string{"api"}, i.Endpoints[0].Request.RateLimits)
		require.Equal(t, []string{"api"}, i.Unmatched.Request.RateLimits)
		require.Equal(t, []httpregistry.RateLimitDefinition{
			{Name: "api", Key: "client-ip", Limit: 5, PerSeconds: 1, Burst: 5, OnError: httpregistry.FailOpen, Store: "memory"},
			{Name: "default", Key: "global", Limit: 5, PerSeconds: 3600, Burst: 2, OnError: httpregistry.FailClosed, Store: "custom"},
		}, i.RateLimit.Limits, "an app's default limit replaces the library's")
	})

	t.Run("registry default of none", func(t *testing.T) {
		i := inv(httpregistry.Config{Request: httpregistry.RequestPolicy{RateLimits: []string{httpregistry.NoRateLimit}}}, httpregistry.Spec[metadata]{Method: "GET", Path: "/"})
		require.Equal(t, []string{httpregistry.NoRateLimit}, i.DefaultRequest.RateLimits)
		require.Equal(t, []string{httpregistry.NoRateLimit}, i.Endpoints[0].Request.RateLimits)
	})

	t.Run("inventory is a copy", func(t *testing.T) {
		r := httpregistry.New(compiler, httpregistry.Config{})
		r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/"}, okHandler)
		i := r.Inventory()
		i.Endpoints[0].Request.RateLimits[0] = "changed"
		i.DefaultRequest.RateLimits[0] = "changed"
		i.RateLimit.Limits[0].Name = "changed"
		i = r.Inventory()
		require.Equal(t, "default", i.Endpoints[0].Request.RateLimits[0])
		require.Equal(t, "default", i.DefaultRequest.RateLimits[0])
		require.Equal(t, "default", i.RateLimit.Limits[0].Name)
	})
}

func TestRateLimitUnmatched(t *testing.T) {
	r := httpregistry.New(compiler, httpregistry.Config{
		RateLimit: httpregistry.RateLimitConfig{Limits: []httpregistry.RateLimit{{Name: "default", Key: httpregistry.KeyClientIP, Limit: 1, Per: time.Minute}}},
		Unmatched: &httpregistry.Unmatched{Name: "unmatched", Handle: func(w http.ResponseWriter, _ *http.Request, _ []string) { w.WriteHeader(404) }},
	})
	h := r.Handler()
	require.Equal(t, 404, serve(h, requestFrom("GET", "/nope", "192.0.2.1:1")).Code)
	require.Equal(t, 429, serve(h, requestFrom("GET", "/nope", "192.0.2.1:1")).Code)
}

func TestRateLimitRejected(t *testing.T) {
	var retryAfter string
	cfg := httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{
		Limits: []httpregistry.RateLimit{{Name: "default", Key: httpregistry.KeyGlobal, Limit: 1, Per: time.Minute}},
		Rejected: func(w http.ResponseWriter, _ *http.Request) {
			retryAfter = w.Header().Get("Retry-After")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(429)
			_, _ = io.WriteString(w, `{"error":"rate_limited"}`)
		},
	}}
	r := httpregistry.New(compiler, cfg)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/", Metadata: metadata{Public: true}}, okHandler)
	h := r.Handler()
	serve(h, requestFrom("GET", "/", "192.0.2.1:1"))
	w := serve(h, requestFrom("GET", "/", "192.0.2.1:1"))
	require.Equal(t, 429, w.Code)
	require.Equal(t, `{"error":"rate_limited"}`, w.Body.String())
	require.Equal(t, "60", retryAfter, "Retry-After is set before Rejected runs")
	require.Equal(t, "custom", r.Inventory().RateLimit.Rejected)

	cfg.RateLimit.Rejected = func(http.ResponseWriter, *http.Request) {}
	r = httpregistry.New(compiler, cfg)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/", Metadata: metadata{Public: true}}, okHandler)
	h = r.Handler()
	serve(h, requestFrom("GET", "/", "192.0.2.1:1"))
	require.Equal(t, 429, serve(h, requestFrom("GET", "/", "192.0.2.1:1")).Code, "a Rejected that writes nothing still sends 429")

	cfg.RateLimit.Rejected = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", "</style.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
	}
	r = httpregistry.New(compiler, cfg)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/", Metadata: metadata{Public: true}}, okHandler)
	srv := httptest.NewServer(r.Handler())
	defer srv.Close()
	for _, want := range []int{200, 429} {
		resp, err := srv.Client().Get(srv.URL)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, want, resp.StatusCode, "an informational response is not the final one")
	}
}

type errStore struct{}

func (errStore) Allow(context.Context, string, int, time.Duration, int) (time.Duration, error) {
	return 0, errors.New("store down")
}

type recordingStore struct {
	mu    sync.Mutex
	calls []string
}

func (s *recordingStore) Allow(_ context.Context, bucket string, limit int, per time.Duration, burst int) (time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, bucket)
	if limit != 7 || per != time.Hour || burst != 3 {
		return 0, errors.New("unexpected parameters")
	}
	return 0, nil
}

func TestRateLimitStores(t *testing.T) {
	var rec httpregistry.RequestRecord
	store := &recordingStore{}
	r := httpregistry.New(compiler, httpregistry.Config{
		Log: &httpregistry.RequestLog{Name: "capture", Write: func(_ context.Context, r httpregistry.RequestRecord) { rec = r }},
		RateLimit: httpregistry.RateLimitConfig{Limits: []httpregistry.RateLimit{
			{Name: "open", Key: httpregistry.KeyGlobal, Limit: 1, Per: time.Minute, Store: errStore{}},
			{Name: "closed", Key: httpregistry.KeyGlobal, Limit: 1, Per: time.Minute, Store: errStore{}, OnError: httpregistry.FailClosed},
			{Name: "quota-ip", Key: httpregistry.KeyClientIP, Limit: 7, Per: time.Hour, Burst: 3, Store: store},
			{Name: "quota", Key: httpregistry.KeyGlobal, Limit: 7, Per: time.Hour, Burst: 3, Store: store},
		}},
	})
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/open", Metadata: metadata{Public: true}, Request: httpregistry.RequestPolicy{RateLimits: []string{"open"}}}, okHandler)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/closed", Metadata: metadata{Public: true}, Request: httpregistry.RequestPolicy{RateLimits: []string{"closed"}}}, okHandler)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/quota", Metadata: metadata{Public: true}, Request: httpregistry.RequestPolicy{RateLimits: []string{"quota-ip", "quota"}}}, okHandler)
	h := r.Handler()

	require.Equal(t, 200, serve(h, requestFrom("GET", "/open", "192.0.2.1:1")).Code)
	require.EqualError(t, rec.Err, "rate limit open: store down")

	require.Equal(t, 503, serve(h, requestFrom("GET", "/closed", "192.0.2.1:1")).Code)
	require.EqualError(t, rec.Err, "rate limit closed: store down")
	require.Empty(t, rec.RateLimited)

	require.Equal(t, 200, serve(h, requestFrom("GET", "/quota", "[2001:db8::1]:1")).Code)
	require.NoError(t, rec.Err)
	require.Equal(t, []string{"quota-ip:2001:db8::/64", "quota"}, store.calls)
}

func TestRateLimitConfigPanics(t *testing.T) {
	key := func(*http.Request) string { return "" }
	for _, tc := range []struct {
		name string
		cfg  httpregistry.Config
		want string
	}{
		{"bad limit name", httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{Limits: []httpregistry.RateLimit{{Name: "Login", Key: "global", Limit: 1, Per: time.Second}}}},
			`httpregistry: RateLimit.Limits[0] name "Login" must be 1 to 64 characters from [a-z0-9-] and not "none"`},
		{"limit named none", httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{Limits: []httpregistry.RateLimit{{Name: "none", Key: "global", Limit: 1, Per: time.Second}}}},
			`httpregistry: RateLimit.Limits[0] name "none" must be 1 to 64 characters from [a-z0-9-] and not "none"`},
		{"repeated limit", httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{Limits: []httpregistry.RateLimit{{Name: "a", Key: "global", Limit: 1, Per: time.Second}, {Name: "a", Key: "global", Limit: 1, Per: time.Second}}}},
			`httpregistry: rate limit "a" is repeated`},
		{"unknown key", httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{Limits: []httpregistry.RateLimit{{Name: "a", Key: "user", Limit: 1, Per: time.Second}}}},
			`httpregistry: rate limit "a" has unknown key "user"`},
		{"zero limit", httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{Limits: []httpregistry.RateLimit{{Name: "a", Key: "global", Per: time.Second}}}},
			`httpregistry: rate limit "a" limit must be positive`},
		{"fractional period", httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{Limits: []httpregistry.RateLimit{{Name: "a", Key: "global", Limit: 1, Per: 1500 * time.Millisecond}}}},
			`httpregistry: rate limit "a" period must be a positive whole number of seconds`},
		{"negative burst", httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{Limits: []httpregistry.RateLimit{{Name: "a", Key: "global", Limit: 1, Per: time.Second, Burst: -1}}}},
			`httpregistry: rate limit "a" burst must not be negative`},
		{"refill beyond Duration's range", httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{Limits: []httpregistry.RateLimit{{Name: "a", Key: "global", Limit: 1, Per: 100 * 365 * 24 * time.Hour, Burst: 3}}}},
			`httpregistry: rate limit "a" takes longer than time.Duration's range to refill its burst`},
		{"bad fail mode", httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{Limits: []httpregistry.RateLimit{{Name: "a", Key: "global", Limit: 1, Per: time.Second, OnError: "maybe"}}}},
			`httpregistry: rate limit "a" has unknown fail mode "maybe"`},
		{"reserved key", httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{Keys: []httpregistry.RateLimitKey{{Name: "global", Key: key}}}},
			`httpregistry: rate limit key "global" is reserved or repeated`},
		{"bad key name", httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{Keys: []httpregistry.RateLimitKey{{Name: "", Key: key}}}},
			`httpregistry: RateLimit.Keys[0] name "" must be 1 to 64 characters from [a-z0-9-]`},
		{"key without function", httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{Keys: []httpregistry.RateLimitKey{{Name: "user"}}}},
			`httpregistry: rate limit key "user" has no function`},
		{"IPv6 prefix too short", httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{ClientIPv6Prefix: 31}},
			`httpregistry: RateLimit.ClientIPv6Prefix 31 must be 32 to 128`},
		{"IPv6 prefix too long", httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{ClientIPv6Prefix: 129}},
			`httpregistry: RateLimit.ClientIPv6Prefix 129 must be 32 to 128`},
		{"negative IPv6 prefix", httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{ClientIPv6Prefix: -1}},
			`httpregistry: RateLimit.ClientIPv6Prefix -1 must be 32 to 128`},
		{"unknown default", httpregistry.Config{Request: httpregistry.RequestPolicy{RateLimits: []string{"api"}}},
			`httpregistry: unknown rate limit "api"`},
		{"none with others", httpregistry.Config{Request: httpregistry.RequestPolicy{RateLimits: []string{"none", "default"}}},
			`httpregistry: rate limit none must be alone`},
		{"named twice", httpregistry.Config{Request: httpregistry.RequestPolicy{RateLimits: []string{"default", "default"}}},
			`httpregistry: rate limit "default" is named twice`},
		{"unknown unmatched", httpregistry.Config{Unmatched: &httpregistry.Unmatched{Name: "u", Handle: func(http.ResponseWriter, *http.Request, []string) {}, Request: httpregistry.RequestPolicy{RateLimits: []string{"api"}}}},
			`httpregistry: unknown rate limit "api"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.PanicsWithValue(t, tc.want, func() { httpregistry.New(compiler, tc.cfg) })
		})
	}

	r := httpregistry.New(compiler, httpregistry.Config{})
	require.PanicsWithValue(t, `httpregistry: unknown rate limit "api"`, func() {
		r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/", Request: httpregistry.RequestPolicy{RateLimits: []string{"api"}}}, okHandler)
	})
}

func TestRateLimitNamesAreCopiedForTheCompiler(t *testing.T) {
	r := httpregistry.New(func(spec httpregistry.Spec[metadata]) ([]httpregistry.Stage, error) {
		spec.Request.RateLimits[0] = "undeclared"
		return nil, nil
	}, httpregistry.Config{RateLimit: httpregistry.RateLimitConfig{
		Limits: []httpregistry.RateLimit{{Name: "once", Key: httpregistry.KeyGlobal, Limit: 1, Per: time.Hour}},
	}})
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a", Request: httpregistry.RequestPolicy{RateLimits: []string{"once"}}},
		httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	h := r.Handler()
	require.Equal(t, 200, request(h, "GET", "/a", "").Code)
	require.Equal(t, 429, request(h, "GET", "/a", "").Code, "the declared limit still meters the endpoint")
	require.Equal(t, []string{"once"}, r.Inventory().Endpoints[0].Request.RateLimits)
}
