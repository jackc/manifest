// Package httpregistry registers HTTP endpoints and inventories the same
// declarations used to serve requests. Metadata has application-defined meaning.
// Construction is single-threaded; Handler freezes registration before serving.
package httpregistry

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Stage couples an installed wrapper to its name. The name is a declaration,
// not proof of the wrapper's behavior. The first stage is outermost.
type Stage struct {
	Name string
	Wrap func(http.Handler) http.Handler
}

// Compiler interprets application metadata for every endpoint, including
// disabled declarations. It must not perform I/O or mutate metadata.
type Compiler[M any] func(Spec[M]) ([]Stage, error)

type Condition struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

type Spec[M any] struct {
	Method string `json:"method"` // a GET endpoint also serves HEAD
	Path   string `json:"path"`
	// Zones lists the zones the endpoint answers in. It is required, and
	// only allowed, when Config.Zone is set, and each must be one the
	// resolver declares. There is no wildcard: an endpoint that answers
	// everywhere lists every zone, so the inventory shows where each
	// endpoint answers and a new zone inherits none.
	Zones    []string   `json:"zones,omitempty"`
	Metadata M          `json:"metadata"`
	When     *Condition `json:"when,omitzero"`
	// Request and Response override the registry's Config.Request and
	// Config.Response field by field. Registration fills their zero fields,
	// so the compiler, the installed handler, and the inventory all see the
	// values that apply.
	Request  RequestPolicy  `json:"request"`
	Response ResponsePolicy `json:"response"`
	// SecretParams names placeholders whose values are credentials, such as
	// a token in a feed URL. When this endpoint matches, RequestRecord.Path
	// shows each secret's placeholder in place of its value. See also
	// Config.UnmatchedPathPolicy.
	SecretParams []string `json:"secret_params,omitempty"`
}

// clone copies the registry-owned parts of a declaration for the compiler
// and inventory readers. Application metadata is copied by value.
func (s Spec[M]) clone() Spec[M] {
	s.Zones = slices.Clone(s.Zones)
	s.SecretParams = slices.Clone(s.SecretParams)
	s.Request = s.Request.clone()
	if s.When != nil {
		c := *s.When
		s.When = &c
	}
	return s
}

type Description struct {
	Kind    string              `json:"kind"`
	Binding *BindingDescription `json:"binding,omitzero"`
	Gaps    []string            `json:"gaps,omitempty"`
}

type Entry[M any] struct {
	Spec[M]
	Description
	Enabled bool     `json:"enabled"`
	Stages  []string `json:"stages"`
}

type Inventory[M any] struct {
	SchemaVersion int `json:"schema_version"`
	// DefaultRequest and DefaultResponse are the registry's resolved
	// defaults. DefaultResponse also applies to responses no endpoint or
	// unmatched handler declared, such as ServeMux's redirects.
	DefaultRequest      RequestPolicy  `json:"default_request"`
	DefaultResponse     ResponsePolicy `json:"default_response"`
	ResponseBufferBytes int64          `json:"response_buffer_bytes"`
	// RequestLog names Config.Log; empty when requests are not logged.
	RequestLog string `json:"request_log,omitempty"`
	// UnmatchedPathPolicy is resolved to "log" or "redact".
	UnmatchedPathPolicy UnmatchedPathPolicy `json:"unmatched_path_policy"`
	// Recovered is "default" for the plain-text 500, "custom" for
	// Config.Recovered.
	Recovered string `json:"recovered"`
	// TimedOut is "default" for the plain-text 503, "custom" for
	// Config.TimedOut.
	TimedOut    string           `json:"timed_out"`
	RequestID   RequestIDConfig  `json:"request_id"`
	ClientIP    ClientIPConfig   `json:"client_ip"`
	CrossOrigin CrossOriginEntry `json:"cross_origin"`
	RateLimit   RateLimitEntry   `json:"rate_limit"`
	Zone        *ZoneEntry       `json:"zone,omitzero"`      // nil: a single zone
	Unmatched   *UnmatchedEntry  `json:"unmatched,omitzero"` // nil: ServeMux's plain 404 and 405
	Endpoints   []Entry[M]       `json:"endpoints"`
}

// Config holds everything about a registry that is not an endpoint. The zero
// value is valid.
type Config struct {
	// Stages wrap every request, matched or not, the first outermost. They
	// run inside the registry's own request handling, so they see the
	// request ID and their panics are recovered.
	Stages []Stage
	// Zone, when set, routes each request among its zone's endpoints: see
	// ZoneResolver. Nil keeps a single zone.
	Zone *ZoneResolver
	// Unmatched, when set, handles requests that no enabled endpoint
	// matches. Nil keeps ServeMux's plain 404 and 405.
	Unmatched *Unmatched
	// Log receives one record per finished request. Nil logs nothing; a
	// recovered panic is then logged to slog.Default.
	Log *RequestLog
	// UnmatchedPathPolicy controls the path in request records and default
	// panic reports when no endpoint matches. The zero value is
	// UnmatchedPathAuto. If any declaration has SecretParams, responses
	// before routing always redact the path, even with UnmatchedPathLog.
	UnmatchedPathPolicy UnmatchedPathPolicy
	// Recovered writes the response to a panic that happens before the
	// response starts. Nil writes a plain-text 500. If it writes nothing,
	// the status is 500.
	Recovered func(w http.ResponseWriter, r *http.Request)
	// TimedOut writes the response when a handler returns after its
	// RequestPolicy.Timeout has passed without having written anything.
	// Nil writes a plain-text 503. If it writes nothing, the status is 503.
	TimedOut func(w http.ResponseWriter, r *http.Request)
	// RequestID configures the ID assigned to every request.
	RequestID RequestIDConfig
	// ClientIP decides which address is the client's: see ClientIP.
	ClientIP ClientIPConfig
	// CrossOrigin configures the rejection of cross-origin requests at
	// endpoints whose RequestPolicy.CrossOrigin is CrossOriginProtect.
	CrossOrigin CrossOriginConfig
	// RateLimit declares the limits that RequestPolicy.RateLimits names.
	RateLimit RateLimitConfig
	// Request and Response are the defaults for every endpoint and the
	// unmatched handler. Zero fields take the library's defaults: a 1 MiB
	// request body limit, cross-origin protection, a 30-second timeout,
	// DefaultRateLimit, buffered responses, Cache-Control "private,
	// no-cache" unless the handler sets its own, and fixed API security
	// headers (see SecurityHeaders).
	Request  RequestPolicy
	Response ResponsePolicy
	// ResponseBufferBytes is the most a buffered response holds before it
	// is sent early and the rest streamed. Zero means 1 MiB.
	ResponseBufferBytes int64
}

// RequestIDConfig configures request IDs. The zero value generates a new ID
// for every request.
type RequestIDConfig struct {
	// TrustIncoming keeps a request's RequestIDHeader when it sends exactly
	// one, of 1 to 64 characters from [A-Za-z0-9._:-]. Enable it only behind
	// a proxy that sets or strips the header.
	TrustIncoming bool `json:"trust_incoming"`
}

// UnmatchedEntry describes the named handler for requests that match no
// enabled endpoint and the global stages that wrap it.
type UnmatchedEntry struct {
	Name     string         `json:"name"`
	Stages   []string       `json:"stages"`
	Request  RequestPolicy  `json:"request"`
	Response ResponsePolicy `json:"response"`
}

// Unmatched answers requests that match no enabled endpoint in their zone.
// Allowed lists the methods enabled at the request's path in that zone, in a
// fixed order (GET, HEAD,
// POST, PUT, PATCH, DELETE, CONNECT, OPTIONS, TRACE), HEAD included wherever
// GET is: empty means no endpoint has that path, otherwise the method is
// unsupported or unknown.
// The application chooses the status and body. Disabled endpoints are not
// installed, so requests for them are unmatched too.
type Unmatched struct {
	Name   string
	Handle func(w http.ResponseWriter, r *http.Request, allowed []string)
	// Request and Response override the registry's defaults, as on Spec.
	Request  RequestPolicy
	Response ResponsePolicy
}

// Endpoint is constructed by Custom, CustomFactory, or Bind. Its executable and
// descriptive parts cannot be changed independently by registration callers.
type Endpoint struct {
	// factory builds the handler; registration calls it only for enabled
	// endpoints. Custom and Bind wrap a handler they already hold.
	factory     func() (http.Handler, error)
	description Description
	pathParams  []string
}

// Custom makes no claim about action calls, request decoding, or responses.
func Custom(handler http.Handler) Endpoint {
	if handler == nil {
		panic("httpregistry: nil handler")
	}
	return Endpoint{
		factory: func() (http.Handler, error) { return handler, nil },
		description: Description{
			Kind: "custom",
			Gaps: []string{"handler internals and transitive action calls are not inspected"},
		},
	}
}

// CustomFactory describes an opaque handler without constructing it yet.
// Registration calls the factory once for each enabled endpoint and never for
// disabled endpoints. A factory error panics with the route, like a metadata
// compiler error. Like Custom, this makes no claims about handler internals.
func CustomFactory(factory func() (http.Handler, error)) Endpoint {
	if factory == nil {
		panic("httpregistry: nil handler factory")
	}
	return Endpoint{
		factory: factory,
		description: Description{
			Kind: "custom",
			Gaps: []string{"handler internals and transitive action calls are not inspected"},
		},
	}
}

type Registry[M any] struct {
	compiler Compiler[M]
	cfg      Config
	cross    crossOrigin
	limits   rateLimits
	// routes holds each zone's endpoints, under "" without Config.Zone.
	routes          map[string]*zoneRoutes
	entries         []Entry[M]
	handler         http.Handler
	hasSecretParams bool
}

// New requires an explicit metadata compiler, even when metadata is descriptive
// only (in that case return no stages). Invalid configuration panics.
func New[M any](compiler Compiler[M], cfg Config) *Registry[M] {
	if compiler == nil {
		panic("httpregistry: metadata compiler is required")
	}
	switch cfg.UnmatchedPathPolicy {
	case UnmatchedPathAuto, UnmatchedPathLog, UnmatchedPathRedact:
	default:
		panic(fmt.Sprintf("httpregistry: invalid unmatched path policy %q", cfg.UnmatchedPathPolicy))
	}
	validateStages(cfg.Stages)
	cfg.Stages = slices.Clone(cfg.Stages)
	cfg.ClientIP = resolveClientIP(cfg.ClientIP)
	cross := newCrossOrigin(cfg.CrossOrigin)
	cfg.CrossOrigin = CrossOriginConfig{}
	limits := newRateLimits(cfg.RateLimit)
	cfg.RateLimit = RateLimitConfig{}
	cfg.Request = resolveRequest(cfg.Request, defaultRequest)
	limits.check(cfg.Request.RateLimits)
	cfg.Response = resolveResponse(cfg.Response, defaultResponse)
	switch {
	case cfg.ResponseBufferBytes == 0:
		cfg.ResponseBufferBytes = defaultResponseBufferBytes
	case cfg.ResponseBufferBytes < 0:
		panic("httpregistry: negative response buffer size")
	}
	if u := cfg.Unmatched; u != nil {
		if u.Name == "" || u.Handle == nil {
			panic("httpregistry: unmatched handler name and function are required")
		}
		c := *u
		c.Request = resolveRequest(c.Request, cfg.Request)
		limits.check(c.Request.RateLimits)
		c.Response = resolveResponse(c.Response, cfg.Response)
		cfg.Unmatched = &c
	}
	if l := cfg.Log; l != nil {
		if l.Name == "" || l.Write == nil {
			panic("httpregistry: request log name and function are required")
		}
		c := *l
		cfg.Log = &c
	}
	zone, routes := resolveZones(cfg.Zone)
	cfg.Zone = zone
	return &Registry[M]{
		compiler: compiler,
		cfg:      cfg,
		cross:    cross,
		limits:   limits,
		routes:   routes,
	}
}

// Handle registers an endpoint. Its method and path become a net/http.ServeMux
// pattern in each of its zones; see pathPattern for the path rules.
func (r *Registry[M]) Handle(spec Spec[M], ep Endpoint) {
	if r.handler != nil {
		panic("httpregistry: registration is frozen")
	}
	if ep.factory == nil {
		panic("httpregistry: missing endpoint")
	}
	params := pathParams(spec.Path)
	spec.SecretParams = slices.Clone(spec.SecretParams)
	secrets := newSecretPath(spec.Path, params, spec.SecretParams)
	if !validMethod(spec.Method) {
		panic("httpregistry: unsupported HTTP method")
	}
	pattern := spec.Method + " " + pathPattern(spec.Path)
	// The registry keeps its own copy, so the zones it validates, installs,
	// and inventories stay the same whatever the caller does with its slice.
	spec.Zones = slices.Clone(spec.Zones)
	zones := r.specZones(spec)
	// ServeMux rejects duplicate and ambiguous patterns. Checking every
	// declaration here, before the compiler runs, reports the conflict for
	// the declaration that causes it. Zones route separately, so only
	// declarations that share a zone can conflict.
	for _, zone := range zones {
		if err := handlePattern(r.routes[zone].declared, pattern, http.NotFoundHandler()); err != nil {
			in := ""
			if zone != "" {
				in = " in zone " + zone
			}
			panic(fmt.Sprintf("httpregistry: %s %s%s: %v", spec.Method, spec.Path, in, err))
		}
	}
	if ep.description.Binding != nil && !sameStrings(params, ep.pathParams) {
		panic("httpregistry: route placeholders and binding path inputs differ")
	}
	if spec.When != nil {
		c := *spec.When
		if c.Name == "" {
			panic("httpregistry: condition name is required")
		}
		spec.When = &c
	}
	spec.Request = resolveRequest(spec.Request, r.cfg.Request)
	r.limits.check(spec.Request.RateLimits)
	spec.Response = resolveResponse(spec.Response, r.cfg.Response)
	stages, err := r.compiler(spec.clone())
	if err != nil {
		panic(fmt.Sprintf("httpregistry: %s %s: %v", spec.Method, spec.Path, err))
	}
	validateStages(stages)
	enabled := spec.When == nil || spec.When.Enabled
	names := append(stageNames(r.cfg.Stages), stageNames(stages)...)
	if enabled {
		handler, err := ep.factory()
		if err != nil {
			panic(fmt.Sprintf("httpregistry: %s %s: %v", spec.Method, spec.Path, err))
		}
		if handler == nil {
			panic("httpregistry: handler factory returned nil")
		}
		// One handler serves every zone the endpoint answers in. Each
		// zone's declared accepted the pattern alongside every other
		// declaration, and its mux holds a subset of them, so this cannot
		// fail.
		h := r.endpoint(spec.Path, secrets, spec.Request, spec.Response, wrap(r.limits.wrap(spec.Request.RateLimits, handler), stages))
		for _, zone := range zones {
			r.routes[zone].mux.Handle(pattern, h)
			r.routes[zone].patterns[pattern] = true
		}
	}
	if secrets != nil {
		r.hasSecretParams = true
	}
	r.entries = append(r.entries, Entry[M]{
		Spec:        spec,
		Description: ep.description,
		Enabled:     enabled,
		Stages:      names,
	})
}

// Handler freezes registration. Repeated calls return the same handler.
func (r *Registry[M]) Handler() http.Handler {
	if r.handler == nil {
		if u := r.cfg.Unmatched; u != nil {
			// A method-less "/" is less specific than every endpoint pattern,
			// so it receives exactly the requests that would otherwise get
			// ServeMux's 404 or 405.
			for _, routes := range r.routes {
				routes.mux.Handle("/", r.endpoint("", nil, u.Request, u.Response, r.limits.wrap(u.Request.RateLimits, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					u.Handle(w, req, routes.allowedMethods(req))
				}))))
			}
		}
		// serveRequests answers a request whose zone did not resolve, so
		// every request that gets here has a declared zone, or "" when the
		// registry has no resolver.
		route := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var zone string
			if st := stateOf(req.Context()); st != nil {
				st.mu.Lock()
				st.routed = true
				zone = st.zone
				st.mu.Unlock()
			}
			r.routes[zone].mux.ServeHTTP(w, req)
		})
		r.handler = r.serveRequests(wrap(route, r.cfg.Stages))
	}
	return r.handler
}

// MatchedPath returns the declared path of the endpoint serving r, such as
// "/items/{id}". A global stage reads it after the next handler returns;
// routing happens inside the global stages. It is empty for unmatched requests
// and before routing. Unlike r.Pattern, it reaches stages whose request was
// replaced by an inner stage's WithContext. RequestRecord.Route holds the same
// value.
func MatchedPath(r *http.Request) string {
	if st := stateOf(r.Context()); st != nil {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.matched
	}
	return ""
}

// endpoint applies the registry's request handling for a matched route
// around next, the endpoint's stages and handler.
func (r *Registry[M]) endpoint(path string, secrets *secretPath, req RequestPolicy, resp ResponsePolicy, next http.Handler) http.Handler {
	return enter(path, secrets, req.Timeout, resp, limitBody(req.MaxBodyBytes, r.cross.wrap(req.CrossOrigin, next)))
}

// enter records the endpoint's route and response policy before its stages
// run, so a request they refuse still names its route and gets its policy,
// and applies the endpoint's timeout to the connection and the request's
// context. The unmatched handler enters with an empty route. An endpoint
// with secret params masks them in the path its record reports.
func enter(path string, secrets *secretPath, timeout time.Duration, policy ResponsePolicy, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := stateOf(r.Context())
		if st == nil {
			next.ServeHTTP(w, r)
			return
		}
		deadline := st.connDeadlines(timeout)
		st.mu.Lock()
		st.matched = path
		if secrets != nil {
			if escaped := r.URL.EscapedPath(); escaped == st.path {
				st.path = secrets.mask(escaped)
			} else {
				// A stage rewrote the path, so the received one's
				// secret segments cannot be placed.
				st.path = path
			}
		}
		st.policy = policy
		st.deadline = deadline
		st.mu.Unlock()
		r, cancel := withDeadline(r, deadline)
		defer cancel()
		next.ServeHTTP(w, r)
	})
}

var methods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "CONNECT", "OPTIONS", "TRACE"}

// allowedMethods asks the zone's mux which endpoint, if any, would serve the
// request under each method, skipping the unmatched catch-all. A method that
// ServeMux would redirect to an endpoint counts, as it does in ServeMux's own
// Allow.
func (r *zoneRoutes) allowedMethods(req *http.Request) []string {
	allowed := []string{}
	probe := req.Clone(req.Context())
	for _, m := range methods {
		probe.Method = m
		if _, pattern := r.mux.Handler(probe); r.patterns[pattern] {
			allowed = append(allowed, m)
		}
	}
	return allowed
}

// Inventory returns copies of library-owned descriptions, sorted by path,
// method, and zones. Metadata is
// copied by value: callers must treat any referenced application data as immutable.
// Disabled entries describe the stages that would be installed if enabled.
func (r *Registry[M]) Inventory() Inventory[M] {
	entries := slices.Clone(r.entries)
	for i := range entries {
		e := &entries[i]
		e.Spec = e.Spec.clone()
		e.Stages = slices.Clone(e.Stages)
		e.Gaps = slices.Clone(e.Gaps)
		if e.Binding != nil {
			b := *e.Binding
			b.Inputs = slices.Clone(b.Inputs)
			b.Zero = slices.Clone(b.Zero)
			e.Binding = &b
		}
	}
	slices.SortFunc(entries, func(a, b Entry[M]) int {
		if n := strings.Compare(a.Path, b.Path); n != 0 {
			return n
		}
		if n := strings.Compare(a.Method, b.Method); n != 0 {
			return n
		}
		return slices.Compare(a.Zones, b.Zones)
	})
	inventory := Inventory[M]{
		SchemaVersion:       13,
		DefaultRequest:      r.cfg.Request.clone(),
		DefaultResponse:     r.cfg.Response,
		ResponseBufferBytes: r.cfg.ResponseBufferBytes,
		UnmatchedPathPolicy: r.unmatchedPathPolicy(),
		Recovered:           "default",
		TimedOut:            "default",
		RequestID:           r.cfg.RequestID,
		ClientIP:            ClientIPConfig{TrustedProxies: slices.Clone(r.cfg.ClientIP.TrustedProxies)},
		CrossOrigin:         CrossOriginEntry{TrustedOrigins: slices.Clone(r.cross.entry.TrustedOrigins), Denied: r.cross.entry.Denied},
		RateLimit:           RateLimitEntry{Limits: slices.Clone(r.limits.entry.Limits), Keys: slices.Clone(r.limits.entry.Keys), ClientIPv6Prefix: r.limits.entry.ClientIPv6Prefix, Rejected: r.limits.entry.Rejected},
		Endpoints:           entries,
	}
	if r.cfg.Log != nil {
		inventory.RequestLog = r.cfg.Log.Name
	}
	if r.cfg.Recovered != nil {
		inventory.Recovered = "custom"
	}
	if r.cfg.TimedOut != nil {
		inventory.TimedOut = "custom"
	}
	if z := r.cfg.Zone; z != nil {
		inventory.Zone = &ZoneEntry{Name: z.Name, Zones: slices.Clone(z.Zones), Failed: "default"}
		if z.Failed != nil {
			inventory.Zone.Failed = "custom"
		}
	}
	if u := r.cfg.Unmatched; u != nil {
		inventory.Unmatched = &UnmatchedEntry{Name: u.Name, Stages: stageNames(r.cfg.Stages), Request: u.Request.clone(), Response: u.Response}
	}
	return inventory
}

// PathParam reads an endpoint's matched path parameter. It is r.PathValue.
func PathParam(r *http.Request, name string) string { return r.PathValue(name) }

// handlePattern registers a pattern, returning ServeMux's panic as an error.
// A conflict's explanation names both patterns; the registration sites it
// also names are always this file, so they are dropped.
func handlePattern(mux *http.ServeMux, pattern string, h http.Handler) (err error) {
	defer func() {
		if p := recover(); p != nil {
			msg := fmt.Sprint(p)
			if _, explanation, ok := strings.Cut(msg, ":\n"); ok {
				msg = strings.ReplaceAll(explanation, "\n", " ")
			}
			err = errors.New(strings.TrimSpace(msg))
		}
	}()
	mux.Handle(pattern, h)
	return nil
}

// limitBody caps what the handler and its stages can read. Reading past the
// limit fails with *http.MaxBytesError; a handler that never reads is unaffected.
func limitBody(limit int64, next http.Handler) http.Handler {
	if limit == NoBodyLimit {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

func wrap(h http.Handler, stages []Stage) http.Handler {
	for i := len(stages) - 1; i >= 0; i-- {
		h = stages[i].Wrap(h)
		if h == nil {
			panic("httpregistry: stage returned nil handler")
		}
	}
	return h
}
func stageNames(stages []Stage) []string {
	names := make([]string, 0, len(stages))
	for _, s := range stages {
		names = append(names, s.Name)
	}
	return names
}
func validateStages(stages []Stage) {
	for _, s := range stages {
		if s.Name == "" || s.Wrap == nil {
			panic("httpregistry: stage name and wrapper are required")
		}
	}
}
func validMethod(s string) bool { return slices.Contains(methods, s) }
func sameStrings(a, b []string) bool {
	a = slices.Clone(a)
	b = slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// pathPattern accepts literal segments, whole-segment {name} placeholders,
// and a final {name...} placeholder, which keeps binding coverage and the
// inventory unambiguous. A path ending in "/" matches only itself, as other
// paths do, rather than serving as a ServeMux subtree.
func pathPattern(path string) string {
	pathParams(path)
	if strings.HasSuffix(path, "/") {
		return path + "{$}"
	}
	return path
}

// pathParams validates path and returns its placeholder names.
func pathParams(path string) []string {
	if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#* \t") || strings.Contains(path, "//") {
		panic("httpregistry: invalid path " + path)
	}
	var names []string
	parts := strings.Split(path, "/")
	for i, p := range parts {
		if !strings.ContainsAny(p, "{}") {
			continue
		}
		if len(p) < 3 || p[0] != '{' || p[len(p)-1] != '}' {
			panic("httpregistry: invalid placeholder")
		}
		name, isRest := strings.CutSuffix(p[1:len(p)-1], "...")
		if isRest && i != len(parts)-1 {
			panic("httpregistry: {name...} must be the final segment")
		}
		if name == "" || name[0] >= '0' && name[0] <= '9' {
			panic("httpregistry: invalid placeholder")
		}
		for _, c := range name {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
				panic("httpregistry: invalid placeholder")
			}
		}
		if slices.Contains(names, name) {
			panic("httpregistry: repeated placeholder")
		}
		names = append(names, name)
	}
	return names
}
