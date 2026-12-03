// Package httpregistry registers HTTP endpoints and inventories the same
// declarations used to serve requests. Metadata has application-defined meaning.
// Construction is single-threaded; Handler freezes registration before serving.
package httpregistry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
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
	Method   string     `json:"method"` // a GET endpoint also serves HEAD
	Path     string     `json:"path"`
	Metadata M          `json:"metadata"`
	When     *Condition `json:"when,omitzero"`
	// MaxBodyBytes caps the request body before any endpoint stage runs.
	// Zero means no limit; a negative limit panics.
	MaxBodyBytes int64 `json:"max_body_bytes"`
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
	SchemaVersion int             `json:"schema_version"`
	Unmatched     *UnmatchedEntry `json:"unmatched,omitzero"` // nil: ServeMux's plain 404 and 405
	Endpoints     []Entry[M]      `json:"endpoints"`
}

// UnmatchedEntry describes the named handler for requests that match no
// enabled endpoint and the global stages that wrap it.
type UnmatchedEntry struct {
	Name         string   `json:"name"`
	Stages       []string `json:"stages"`
	MaxBodyBytes int64    `json:"max_body_bytes"`
}

// Unmatched answers requests that match no enabled endpoint. Allowed lists
// the methods enabled at the request's path in a fixed order (GET, HEAD,
// POST, PUT, PATCH, DELETE, CONNECT, OPTIONS, TRACE), HEAD included wherever
// GET is: empty means no endpoint has that path, otherwise the method is
// unsupported or unknown.
// The application chooses the status and body. Disabled endpoints are not
// installed, so requests for them are unmatched too.
type Unmatched struct {
	Name   string
	Handle func(w http.ResponseWriter, r *http.Request, allowed []string)
	// MaxBodyBytes caps the body Handle can read, as Spec.MaxBodyBytes does.
	MaxBodyBytes int64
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
	global   []Stage
	// mux serves enabled endpoints. declared holds every pattern, disabled
	// ones too, so a conflict panics whichever conditions are enabled.
	mux       *http.ServeMux
	declared  *http.ServeMux
	patterns  map[string]bool // patterns installed on mux
	entries   []Entry[M]
	unmatched Unmatched
	handler   http.Handler
}

// New requires an explicit metadata compiler, even when metadata is descriptive
// only (in that case return no stages). Global stages also wrap 404/405 replies.
func New[M any](compiler Compiler[M], global ...Stage) *Registry[M] {
	if compiler == nil {
		panic("httpregistry: metadata compiler is required")
	}
	validateStages(global)
	return &Registry[M]{
		compiler: compiler,
		global:   slices.Clone(global),
		mux:      http.NewServeMux(),
		declared: http.NewServeMux(),
		patterns: map[string]bool{},
	}
}

// Handle registers an endpoint. Its method and path become a net/http.ServeMux
// pattern; see pathPattern for the path rules.
func (r *Registry[M]) Handle(spec Spec[M], ep Endpoint) {
	if r.handler != nil {
		panic("httpregistry: registration is frozen")
	}
	if ep.factory == nil {
		panic("httpregistry: missing endpoint")
	}
	params := pathParams(spec.Path)
	if !validMethod(spec.Method) {
		panic("httpregistry: unsupported HTTP method")
	}
	pattern := spec.Method + " " + pathPattern(spec.Path)
	// ServeMux rejects duplicate and ambiguous patterns. Checking every
	// declaration here, before the compiler runs, reports the conflict for
	// the declaration that causes it.
	if err := handlePattern(r.declared, pattern, http.NotFoundHandler()); err != nil {
		panic(fmt.Sprintf("httpregistry: %s %s: %v", spec.Method, spec.Path, err))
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
	validateBodyLimit(spec.MaxBodyBytes)
	stages, err := r.compiler(spec)
	if err != nil {
		panic(fmt.Sprintf("httpregistry: %s %s: %v", spec.Method, spec.Path, err))
	}
	validateStages(stages)
	enabled := spec.When == nil || spec.When.Enabled
	names := append(stageNames(r.global), stageNames(stages)...)
	if enabled {
		handler, err := ep.factory()
		if err != nil {
			panic(fmt.Sprintf("httpregistry: %s %s: %v", spec.Method, spec.Path, err))
		}
		if handler == nil {
			panic("httpregistry: handler factory returned nil")
		}
		// declared accepted the pattern alongside every other declaration,
		// and mux holds a subset of them, so this cannot fail.
		r.mux.Handle(pattern, recordMatch(spec.Path, limitBody(spec.MaxBodyBytes, wrap(handler, stages))))
		r.patterns[pattern] = true
	}
	r.entries = append(r.entries, Entry[M]{
		Spec:        spec,
		Description: ep.description,
		Enabled:     enabled,
		Stages:      names,
	})
}

// SetUnmatched replaces ServeMux's plain 404 and 405 replies with an
// application handler, inside the global stages. It may be set once,
// before Handler is called.
func (r *Registry[M]) SetUnmatched(u Unmatched) {
	if r.handler != nil {
		panic("httpregistry: registration is frozen")
	}
	if u.Name == "" || u.Handle == nil {
		panic("httpregistry: unmatched handler name and function are required")
	}
	if r.unmatched.Handle != nil {
		panic("httpregistry: unmatched handler is already set")
	}
	validateBodyLimit(u.MaxBodyBytes)
	r.unmatched = u
}

// Handler freezes registration. Repeated calls return the same handler.
func (r *Registry[M]) Handler() http.Handler {
	if r.handler == nil {
		if handle := r.unmatched.Handle; handle != nil {
			// A method-less "/" is less specific than every endpoint pattern,
			// so it receives exactly the requests that would otherwise get
			// ServeMux's 404 or 405.
			r.mux.Handle("/", limitBody(r.unmatched.MaxBodyBytes, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				handle(w, req, r.allowedMethods(req))
			})))
		}
		h := wrap(r.mux, r.global)
		r.handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			h.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), matchKey{}, new(string))))
		})
	}
	return r.handler
}

type matchKey struct{}

// MatchedPath returns the declared path of the endpoint serving r, such as
// "/items/{id}", to log requests by route instead of by URL. A global stage
// reads it after the next handler returns; routing happens inside the global
// stages. It is empty for unmatched requests and before routing. Unlike
// r.Pattern, it reaches stages whose request was replaced by an inner stage's
// WithContext.
func MatchedPath(r *http.Request) string {
	if path, ok := r.Context().Value(matchKey{}).(*string); ok {
		return *path
	}
	return ""
}

// recordMatch runs before the endpoint's stages, so a request they refuse
// still names its route.
func recordMatch(path string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if matched, ok := r.Context().Value(matchKey{}).(*string); ok {
			*matched = path
		}
		next.ServeHTTP(w, r)
	})
}

var methods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "CONNECT", "OPTIONS", "TRACE"}

// allowedMethods asks the mux which endpoint, if any, would serve the request
// under each method, skipping the unmatched catch-all. A method that ServeMux
// would redirect to an endpoint counts, as it does in ServeMux's own Allow.
func (r *Registry[M]) allowedMethods(req *http.Request) []string {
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

// Inventory returns sorted copies of library-owned descriptions. Metadata is
// copied by value: callers must treat any referenced application data as immutable.
// Disabled entries describe the stages that would be installed if enabled.
func (r *Registry[M]) Inventory() Inventory[M] {
	entries := slices.Clone(r.entries)
	for i := range entries {
		e := &entries[i]
		e.Stages = slices.Clone(e.Stages)
		e.Gaps = slices.Clone(e.Gaps)
		if e.When != nil {
			c := *e.When
			e.When = &c
		}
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
		return strings.Compare(a.Method, b.Method)
	})
	inventory := Inventory[M]{SchemaVersion: 3, Endpoints: entries}
	if r.unmatched.Handle != nil {
		inventory.Unmatched = &UnmatchedEntry{Name: r.unmatched.Name, Stages: stageNames(r.global), MaxBodyBytes: r.unmatched.MaxBodyBytes}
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
	if limit == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

func validateBodyLimit(limit int64) {
	if limit < 0 {
		panic("httpregistry: negative body limit")
	}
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
