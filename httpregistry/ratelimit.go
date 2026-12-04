package httpregistry

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Rate limit names the library reserves.
const (
	// NoRateLimit, alone in RequestPolicy.RateLimits, declares an endpoint
	// that no rate limit meters.
	NoRateLimit = "none"
	// DefaultRateLimit names the library's limit: 1200 requests a minute per
	// client, keyed by KeyClientIP, with bursts of 300. It is the default for
	// RequestPolicy.RateLimits. A RateLimit in RateLimitConfig.Limits with
	// this name replaces it.
	DefaultRateLimit = "default"
)

// Rate limit keys the registry provides.
const (
	// KeyClientIP keys a limit by ClientIP. An IPv4 client is keyed by its
	// address. An IPv6 client is keyed by its network, the prefix of
	// RateLimitConfig.ClientIPv6Prefix bits (default 64), since one client
	// usually holds a whole /64 and can switch addresses within it. A request
	// without a client IP, such as one over a Unix socket, is not metered by
	// it.
	KeyClientIP = "client-ip"
	// KeyGlobal gives a limit one bucket that every request shares.
	KeyGlobal = "global"
)

// FailMode decides what a rate limit does when its store fails.
type FailMode string

const (
	// FailOpen admits the request. The store's error becomes the request's
	// log error unless the handler records another.
	FailOpen FailMode = "open"
	// FailClosed answers 503 Service Unavailable with the store's error as
	// the request's log error.
	FailClosed FailMode = "closed"
)

// RateLimitStore holds rate limit buckets. Its methods use only standard
// library types, so a package can implement it without importing
// httpregistry. It must be safe for concurrent use.
type RateLimitStore interface {
	// Allow takes one request from bucket, a token bucket that holds up to
	// burst requests and refills at limit requests per per. It returns zero
	// to admit the request, otherwise how long until the bucket admits one.
	// bucket is the limit's name, followed for keys other than KeyGlobal by
	// ":" and the key's value, such as "login:192.0.2.1" or
	// "login:2001:db8:1:2::/64" for KeyClientIP.
	Allow(ctx context.Context, bucket string, limit int, per time.Duration, burst int) (retryAfter time.Duration, err error)
}

// RateLimit is a named limit that endpoints select by name in
// RequestPolicy.RateLimits. Every endpoint naming it shares its buckets.
type RateLimit struct {
	// Name is 1 to 64 characters from [a-z0-9-], and not NoRateLimit.
	Name string
	// Key is KeyClientIP, KeyGlobal, or the name of a RateLimitKey.
	Key string
	// Limit requests are admitted each Per, a whole number of seconds. Burst
	// is the most admitted at once; zero means Limit.
	Limit int
	Per   time.Duration
	Burst int
	// OnError decides what happens when Store fails. Zero means FailOpen.
	OnError FailMode
	// Store holds the buckets. Nil keeps them in the registry's memory, which
	// is per process and forgets a bucket once it has refilled.
	Store RateLimitStore
}

// RateLimitKey names a function that picks a request's bucket, such as the
// signed-in user's ID. Rate limits run after the endpoint's stages, so Key
// sees the context they set. An empty result exempts the request from limits
// with this key.
type RateLimitKey struct {
	// Name is 1 to 64 characters from [a-z0-9-], and not KeyClientIP or
	// KeyGlobal.
	Name string
	Key  func(r *http.Request) string
}

// RateLimitConfig declares the limits endpoints may name.
type RateLimitConfig struct {
	Limits []RateLimit
	Keys   []RateLimitKey
	// ClientIPv6Prefix is the prefix length, 32 to 128, by which KeyClientIP
	// groups IPv6 clients into one bucket. Zero means 64, the network a
	// single subscriber usually holds; an ISP that delegates /56 or /48
	// networks calls for a shorter prefix. ClientIP still returns the full
	// address.
	ClientIPv6Prefix int
	// Rejected writes the response to a request a limit rejects, after the
	// registry sets Retry-After. Nil writes a plain-text 429. If it writes
	// nothing, the status is 429.
	Rejected func(w http.ResponseWriter, r *http.Request)
}

// RateLimitEntry describes Config.RateLimit in the inventory.
type RateLimitEntry struct {
	// Limits are every limit endpoints may name, DefaultRateLimit
	// included, sorted by name.
	Limits []RateLimitDefinition `json:"limits"`
	// Keys are the RateLimitKey names, sorted.
	Keys []string `json:"keys"`
	// ClientIPv6Prefix is the prefix length by which KeyClientIP groups IPv6
	// clients. IPv4 clients are keyed by address.
	ClientIPv6Prefix int `json:"client_ipv6_prefix"`
	// Rejected is "default" for the plain-text 429, "custom" for
	// RateLimitConfig.Rejected.
	Rejected string `json:"rejected"`
}

// RateLimitDefinition describes a RateLimit in the inventory.
type RateLimitDefinition struct {
	Name       string   `json:"name"`
	Key        string   `json:"key"`
	Limit      int      `json:"limit"`
	PerSeconds int64    `json:"per_seconds"`
	Burst      int      `json:"burst"`
	OnError    FailMode `json:"on_error"`
	// Store is "memory" for the registry's memory, "custom" otherwise.
	Store string `json:"store"`
}

var defaultRateLimit = RateLimit{Name: DefaultRateLimit, Key: KeyClientIP, Limit: 1200, Per: time.Minute, Burst: 300}

// rateLimits is a validated RateLimitConfig.
type rateLimits struct {
	limits   map[string]rateLimit
	rejected func(w http.ResponseWriter, r *http.Request)
	entry    RateLimitEntry
}

type rateLimit struct {
	RateLimit
	key func(r *http.Request) string
}

func newRateLimits(c RateLimitConfig) rateLimits {
	v6Bits := c.ClientIPv6Prefix
	if v6Bits == 0 {
		v6Bits = 64
	}
	if v6Bits < 32 || v6Bits > 128 {
		panic(fmt.Sprintf("httpregistry: RateLimit.ClientIPv6Prefix %d must be 32 to 128", c.ClientIPv6Prefix))
	}
	keys := map[string]func(*http.Request) string{
		KeyClientIP: func(r *http.Request) string { return clientIPKey(ClientIP(r.Context()), v6Bits) },
		KeyGlobal:   nil,
	}
	rl := rateLimits{
		limits:   map[string]rateLimit{},
		rejected: c.Rejected,
		entry:    RateLimitEntry{Limits: []RateLimitDefinition{}, Keys: []string{}, ClientIPv6Prefix: v6Bits, Rejected: "custom"},
	}
	for i, k := range c.Keys {
		if !validRateLimitName(k.Name) {
			panic(fmt.Sprintf("httpregistry: RateLimit.Keys[%d] name %q must be 1 to 64 characters from [a-z0-9-]", i, k.Name))
		}
		if _, ok := keys[k.Name]; ok {
			panic(fmt.Sprintf("httpregistry: rate limit key %q is reserved or repeated", k.Name))
		}
		if k.Key == nil {
			panic(fmt.Sprintf("httpregistry: rate limit key %q has no function", k.Name))
		}
		keys[k.Name] = k.Key
		rl.entry.Keys = append(rl.entry.Keys, k.Name)
	}
	slices.Sort(rl.entry.Keys)
	var memory *memoryStore
	add := func(l RateLimit) {
		key, ok := keys[l.Key]
		if !ok {
			panic(fmt.Sprintf("httpregistry: rate limit %q has unknown key %q", l.Name, l.Key))
		}
		switch {
		case l.Limit <= 0:
			panic(fmt.Sprintf("httpregistry: rate limit %q limit must be positive", l.Name))
		case l.Per < time.Second || l.Per%time.Second != 0:
			panic(fmt.Sprintf("httpregistry: rate limit %q period must be a positive whole number of seconds", l.Name))
		case l.Burst < 0:
			panic(fmt.Sprintf("httpregistry: rate limit %q burst must not be negative", l.Name))
		}
		if l.Burst == 0 {
			l.Burst = l.Limit
		}
		// An empty bucket must refill within time.Duration's range, about
		// 292 years, so stores can compute when it is full.
		if float64(l.Burst)*float64(l.Per)/float64(l.Limit) >= math.MaxInt64 {
			panic(fmt.Sprintf("httpregistry: rate limit %q takes longer than time.Duration's range to refill its burst", l.Name))
		}
		if l.OnError == "" {
			l.OnError = FailOpen
		}
		switch l.OnError {
		case FailOpen, FailClosed:
		default:
			panic(fmt.Sprintf("httpregistry: rate limit %q has unknown fail mode %q", l.Name, l.OnError))
		}
		store := "custom"
		if l.Store == nil {
			if memory == nil {
				memory = newMemoryStore()
			}
			l.Store = memory
			store = "memory"
		}
		rl.limits[l.Name] = rateLimit{RateLimit: l, key: key}
		rl.entry.Limits = append(rl.entry.Limits, RateLimitDefinition{
			Name: l.Name, Key: l.Key, Limit: l.Limit, PerSeconds: int64(l.Per / time.Second),
			Burst: l.Burst, OnError: l.OnError, Store: store,
		})
	}
	names := map[string]bool{}
	for i, l := range c.Limits {
		if !validRateLimitName(l.Name) || l.Name == NoRateLimit {
			panic(fmt.Sprintf("httpregistry: RateLimit.Limits[%d] name %q must be 1 to 64 characters from [a-z0-9-] and not %q", i, l.Name, NoRateLimit))
		}
		if names[l.Name] {
			panic(fmt.Sprintf("httpregistry: rate limit %q is repeated", l.Name))
		}
		names[l.Name] = true
		add(l)
	}
	if !names[DefaultRateLimit] {
		add(defaultRateLimit)
	}
	slices.SortFunc(rl.entry.Limits, func(a, b RateLimitDefinition) int { return strings.Compare(a.Name, b.Name) })
	if rl.rejected == nil {
		rl.entry.Rejected = "default"
		rl.rejected = func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
		}
	}
	return rl
}

// clientIPKey returns ip's KeyClientIP bucket: an IPv4 address as is, an
// IPv6 address as its network of v6Bits, and "" for no address.
func clientIPKey(ip netip.Addr, v6Bits int) string {
	ip = ip.Unmap()
	switch {
	case !ip.IsValid():
		return ""
	case ip.Is4():
		return ip.String()
	}
	p, _ := ip.WithZone("").Prefix(v6Bits)
	return p.String()
}

func validRateLimitName(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// resolveRateLimits applies the default to an empty list. NoRateLimit stays,
// so a resolved list is never empty and keeps its meaning when decoded.
func resolveRateLimits(names, defaults []string) []string {
	switch {
	case len(names) == 0:
		return slices.Clone(defaults)
	case slices.Contains(names, NoRateLimit):
		if len(names) != 1 {
			panic("httpregistry: rate limit " + NoRateLimit + " must be alone")
		}
		return []string{NoRateLimit}
	}
	names = slices.Clone(names)
	for i, n := range names {
		if slices.Contains(names[:i], n) {
			panic(fmt.Sprintf("httpregistry: rate limit %q is named twice", n))
		}
	}
	return names
}

// check panics unless every name is a declared limit.
func (rl rateLimits) check(names []string) {
	for _, n := range names {
		if _, ok := rl.limits[n]; !ok && n != NoRateLimit {
			panic(fmt.Sprintf("httpregistry: unknown rate limit %q", n))
		}
	}
}

// wrap meters requests to next with the named limits, in order. The first
// limit to reject a request answers it; limits before it have already
// counted the request.
func (rl rateLimits) wrap(names []string, next http.Handler) http.Handler {
	if len(names) == 0 || names[0] == NoRateLimit {
		return next
	}
	limits := make([]rateLimit, len(names))
	for i, n := range names {
		limits[i] = rl.limits[n]
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, l := range limits {
			bucket := l.Name
			if l.key != nil {
				k := l.key(r)
				if k == "" {
					continue
				}
				bucket += ":" + k
			}
			retry, err := l.Store.Allow(r.Context(), bucket, l.Limit, l.Per, l.Burst)
			if err != nil {
				SetLogError(r.Context(), fmt.Errorf("rate limit %s: %w", l.Name, err))
				if l.OnError == FailClosed {
					http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
					return
				}
				continue
			}
			if retry > 0 {
				if st := stateOf(r.Context()); st != nil {
					st.mu.Lock()
					st.rateLimited = l.Name
					st.mu.Unlock()
				}
				w.Header().Set("Retry-After", strconv.FormatInt(int64(math.Ceil(max(retry, time.Second).Seconds())), 10))
				tw := &trackingWriter{ResponseWriter: w}
				rl.rejected(tw, r)
				if !tw.wrote {
					w.WriteHeader(http.StatusTooManyRequests)
				}
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// trackingWriter notes whether a response was started.
type trackingWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *trackingWriter) WriteHeader(code int) {
	// An informational response such as 103 Early Hints precedes the
	// final one; 101 Switching Protocols ends the response.
	if code >= 200 || code == http.StatusSwitchingProtocols {
		w.wrote = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *trackingWriter) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

func (w *trackingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
