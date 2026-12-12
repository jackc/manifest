package httpregistry_test

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/manifest/httpregistry"
	"github.com/stretchr/testify/require"
)

type metadata struct{ Public bool }

func compiler(spec httpregistry.Spec[metadata]) ([]httpregistry.Stage, error) {
	if spec.Metadata.Public {
		return nil, nil
	}
	return []httpregistry.Stage{{Name: "test-auth", Wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "test" {
				w.WriteHeader(401)
				return
			}
			next.ServeHTTP(w, r)
		})
	}}}, nil
}
func request(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w
}
func TestRegistryPolicyAndRouting(t *testing.T) {
	r := httpregistry.New(compiler, httpregistry.Config{})
	calls := 0
	ep := httpregistry.Custom(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls++
		fmt.Fprint(w, httpregistry.PathParam(req, "id"))
	}))
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/private/{id}"}, ep)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/public/{id}", Metadata: metadata{Public: true}}, ep)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/off/{id}", When: &httpregistry.Condition{Name: "feature", Enabled: false}}, ep)
	h := r.Handler()
	require.Equal(t, 401, request(h, "GET", "/private/42", "").Code)
	require.Equal(t, 0, calls)
	req := httptest.NewRequest("GET", "/private/42", nil)
	req.Header.Set("Authorization", "test")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	require.Equal(t, "42", w.Body.String())
	require.Equal(t, "43", request(h, "GET", "/public/43", "").Body.String())
	require.Equal(t, 404, request(h, "GET", "/off/1", "").Code)
	require.Equal(t, 405, request(h, "POST", "/public/43", "").Code)
	require.Equal(t, 200, request(h, "HEAD", "/public/43", "").Code) // GET also serves HEAD
	require.Equal(t, 404, request(h, "GET", "/public/43/", "").Code)
	inv := r.Inventory()
	require.Len(t, inv.Endpoints, 3)
	require.False(t, inv.Endpoints[0].Enabled)
	require.Equal(t, []string{"test-auth"}, inv.Endpoints[1].Stages)
	require.Nil(t, inv.Endpoints[2].Binding) // custom does not imply no action calls
	require.Panics(t, func() { r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/late"}, ep) })
	// Inventories cannot mutate library-owned registration state.
	inv.Endpoints[0].When.Enabled = true
	inv.Endpoints[1].Stages[0] = "other"
	require.False(t, r.Inventory().Endpoints[0].When.Enabled)
	require.Equal(t, "test-auth", r.Inventory().Endpoints[1].Stages[0])
}

func TestCompilerCannotChangeCondition(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			want := httpregistry.Condition{Name: "feature", Enabled: enabled}
			var retained *httpregistry.Condition
			r := httpregistry.New(func(spec httpregistry.Spec[metadata]) ([]httpregistry.Stage, error) {
				require.Equal(t, &want, spec.When)
				retained = spec.When
				retained.Enabled = !enabled
				return nil, nil
			}, httpregistry.Config{})
			var built bool
			when := want
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/feature", When: &when}, httpregistry.CustomFactory(func() (http.Handler, error) {
				built = true
				return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }), nil
			}))
			h := r.Handler()
			require.Equal(t, enabled, built)
			require.Equal(t, want, when)
			when.Enabled = !enabled
			retained.Name = "changed after freeze"
			entry := r.Inventory().Endpoints[0]
			require.Equal(t, enabled, entry.Enabled)
			require.Equal(t, &want, entry.When)
			if enabled {
				require.Equal(t, 204, request(h, "GET", "/feature", "").Code)
			} else {
				require.Equal(t, 404, request(h, "GET", "/feature", "").Code)
			}
		})
	}
}

func TestServeMuxPathBehavior(t *testing.T) {
	r := httpregistry.New(compiler, httpregistry.Config{})
	echo := httpregistry.Custom(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprintf(w, "%s|%s", req.Method, httpregistry.PathParam(req, "id"))
	}))
	public := metadata{Public: true}
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/", Metadata: public}, echo)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/dir/", Metadata: public}, echo)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/items/{id}", Metadata: public}, echo)
	r.Handle(httpregistry.Spec[metadata]{Method: "HEAD", Path: "/items/{id}", Metadata: public}, httpregistry.Custom(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Head", "explicit")
	})))
	h := r.Handler()
	// A path ending in "/" matches only itself, the root included.
	require.Equal(t, "GET|", request(h, "GET", "/", "").Body.String())
	require.Equal(t, 404, request(h, "GET", "/other", "").Code)
	require.Equal(t, "GET|", request(h, "GET", "/dir/", "").Body.String())
	require.Equal(t, 404, request(h, "GET", "/dir/x", "").Code)
	// Placeholder values are decoded; an encoded slash stays in one segment.
	require.Equal(t, "GET|a/b", request(h, "GET", "/items/a%2Fb", "").Body.String())
	// An explicit HEAD endpoint takes precedence over GET's implicit HEAD.
	require.Equal(t, "explicit", request(h, "HEAD", "/items/1", "").Header().Get("X-Head"))
	// ServeMux redirects unclean paths before any endpoint stage runs.
	w := request(h, "GET", "/x/../items/1", "")
	require.Equal(t, 307, w.Code)
	require.Equal(t, "/items/1", w.Header().Get("Location"))
}

func TestInvalidRegistrations(t *testing.T) {
	ep := httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for _, tc := range []struct {
		name     string
		register func(*httpregistry.Registry[metadata])
	}{
		{"duplicate", func(r *httpregistry.Registry[metadata]) {
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a"}, ep)
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a"}, ep)
		}},
		{"equivalent-placeholder", func(r *httpregistry.Registry[metadata]) {
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/{a}"}, ep)
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/{b}"}, ep)
		}},
		{"ambiguous", func(r *httpregistry.Registry[metadata]) {
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a/{x}"}, ep)
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/{y}/b"}, ep)
		}},
		{"disabled-conflict", func(r *httpregistry.Registry[metadata]) {
			off := &httpregistry.Condition{Name: "off"}
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a", When: off}, ep)
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a"}, ep)
		}},
		{"unknown-method", func(r *httpregistry.Registry[metadata]) {
			r.Handle(httpregistry.Spec[metadata]{Method: "PROPFIND", Path: "/a"}, ep)
		}},
		{"digit-placeholder", func(r *httpregistry.Registry[metadata]) {
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/{1x}"}, ep)
		}},
		{"host", func(r *httpregistry.Registry[metadata]) {
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "example.com/a"}, ep)
		}},
		{"exact-marker", func(r *httpregistry.Registry[metadata]) {
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a/{$}"}, ep)
		}},
		{"missing-method", func(r *httpregistry.Registry[metadata]) { r.Handle(httpregistry.Spec[metadata]{Path: "/a"}, ep) }},
		{"unsupported-pattern", func(r *httpregistry.Registry[metadata]) {
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/{id:[0-9]+}"}, ep)
		}},
		{"rest-not-final", func(r *httpregistry.Registry[metadata]) {
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/{a...}/b"}, ep)
		}},
		{"rest-without-name", func(r *httpregistry.Registry[metadata]) {
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a/{...}"}, ep)
		}},
		{"equivalent-rest", func(r *httpregistry.Registry[metadata]) {
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a/{x...}"}, ep)
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a/{y...}"}, ep)
		}},
		{"missing-target", func(r *httpregistry.Registry[metadata]) {
			r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a"}, httpregistry.Endpoint{})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Panics(t, func() { tc.register(httpregistry.New(compiler, httpregistry.Config{})) })
		})
	}
	require.Panics(t, func() { httpregistry.New[metadata](nil, httpregistry.Config{}) })
	// Conflicts name both declarations without ServeMux's registration sites.
	require.PanicsWithValue(t, "httpregistry: GET /{b}: GET /{b} matches the same requests as GET /{a}", func() {
		r := httpregistry.New(compiler, httpregistry.Config{})
		r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/{a}"}, ep)
		r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/{b}"}, ep)
	})
	require.Panics(t, func() {
		r := httpregistry.New(func(httpregistry.Spec[metadata]) ([]httpregistry.Stage, error) { return nil, fmt.Errorf("bad policy") }, httpregistry.Config{})
		r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a"}, ep)
	})
}
func TestStageOrderAndInstanceIsolation(t *testing.T) {
	var order []string
	stage := func(name string) httpregistry.Stage {
		return httpregistry.Stage{Name: name, Wrap: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, name)
				next.ServeHTTP(w, r)
				order = append(order, "after-"+name)
			})
		}}
	}
	r := httpregistry.New(func(httpregistry.Spec[metadata]) ([]httpregistry.Stage, error) {
		return []httpregistry.Stage{stage("policy")}, nil
	}, httpregistry.Config{Stages: []httpregistry.Stage{stage("outer"), stage("inner")}})
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a"}, httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { order = append(order, "endpoint") })))
	request(r.Handler(), "GET", "/a", "")
	require.Equal(t, []string{"outer", "inner", "policy", "endpoint", "after-policy", "after-inner", "after-outer"}, order)
	require.Equal(t, []string{"outer", "inner", "policy"}, r.Inventory().Endpoints[0].Stages)
	other := httpregistry.New(compiler, httpregistry.Config{})
	require.Empty(t, other.Inventory().Endpoints)
	require.Equal(t, 404, request(other.Handler(), "GET", "/a", "").Code)
	order = nil
	request(r.Handler(), "GET", "/missing", "")
	require.Equal(t, []string{"outer", "inner", "after-inner", "after-outer"}, order)
}

func TestCustomFactoriesOnlyConstructEnabledEndpoints(t *testing.T) {
	r := httpregistry.New(compiler, httpregistry.Config{})
	calls := 0
	endpoint := httpregistry.CustomFactory(func() (http.Handler, error) {
		calls++
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ready") }), nil
	})
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/off", When: &httpregistry.Condition{Name: "off"}}, endpoint)
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/off-post", When: &httpregistry.Condition{Name: "off"}}, endpoint)
	require.Zero(t, calls)
	require.Len(t, r.Inventory().Endpoints, 2)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/on", Metadata: metadata{Public: true}}, endpoint)
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/on-post", Metadata: metadata{Public: true}}, endpoint)
	require.Equal(t, 2, calls)
	h := r.Handler()
	require.Equal(t, "ready", request(h, "GET", "/on", "").Body.String())
	require.Equal(t, "ready", request(h, "POST", "/on-post", "").Body.String())
	require.Equal(t, 404, request(h, "GET", "/off", "").Code)
	require.Equal(t, 2, calls) // serving and inventory reads do not reconstruct handlers
	require.Panics(t, func() { httpregistry.CustomFactory(nil) })
	require.Panics(t, func() {
		invalid := httpregistry.New(compiler, httpregistry.Config{})
		invalid.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/"}, httpregistry.CustomFactory(func() (http.Handler, error) { return nil, nil }))
	})
	require.PanicsWithValue(t, "httpregistry: GET /broken: bad config", func() {
		failing := httpregistry.New(compiler, httpregistry.Config{})
		failing.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/broken"}, httpregistry.CustomFactory(func() (http.Handler, error) { return nil, errors.New("bad config") }))
	})
	// A disabled endpoint never runs its factory, so its error cannot surface.
	quiet := httpregistry.New(compiler, httpregistry.Config{})
	quiet.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/broken", When: &httpregistry.Condition{Name: "off"}}, httpregistry.CustomFactory(func() (http.Handler, error) { return nil, errors.New("bad config") }))
}

func TestUnmatchedRequests(t *testing.T) {
	type reply struct {
		path    string
		allowed []string
	}
	var replies []reply
	header := httpregistry.Stage{Name: "global-header", Wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Global", "yes")
			next.ServeHTTP(w, r)
		})
	}}
	unmatched := &httpregistry.Unmatched{Name: "test-unmatched", Handle: func(w http.ResponseWriter, req *http.Request, allowed []string) {
		replies = append(replies, reply{req.URL.Path, allowed})
		w.WriteHeader(418)
	}}
	r := httpregistry.New(compiler, httpregistry.Config{Stages: []httpregistry.Stage{header}, Unmatched: unmatched})
	unmatched.Name = "changed after New" // New keeps its own copy
	ok := httpregistry.Custom(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") }))
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/items/{id}", Metadata: metadata{Public: true}}, ok)
	r.Handle(httpregistry.Spec[metadata]{Method: "DELETE", Path: "/items/{id}", Metadata: metadata{Public: true}}, ok)
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/items/{id}", When: &httpregistry.Condition{Name: "off"}}, ok)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/off", When: &httpregistry.Condition{Name: "off"}}, ok)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/private"}, ok)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/files/{id}/{name...}", Metadata: metadata{Public: true}}, ok)
	h := r.Handler()

	for _, tc := range []struct {
		method, path string
		allowed      []string
	}{
		{"GET", "/missing", []string{}},
		{"GET", "/items/1/", []string{}},
		{"GET", "/off", []string{}},                                 // disabled endpoints are not installed
		{"POST", "/items/1", []string{"GET", "HEAD", "DELETE"}},     // the disabled POST is not allowed; GET implies HEAD
		{"PROPFIND", "/items/1", []string{"GET", "HEAD", "DELETE"}}, // a method no endpoint declares
		{"PROPFIND", "/missing", []string{}},
		{"GET", "/items/a%2Fb/x", []string{}},
		{"POST", "/items/a%2Fb", []string{"GET", "HEAD", "DELETE"}}, // an encoded slash stays in one segment
		{"POST", "/files/7", []string{"GET", "HEAD"}},               // as ServeMux's own 405: GET redirects to /files/7/
	} {
		replies = nil
		w := request(h, tc.method, tc.path, "")
		require.Equal(t, 418, w.Code, "%s %s", tc.method, tc.path)
		require.Equal(t, "yes", w.Header().Get("X-Global"), "global stages wrap unmatched requests")
		require.Len(t, replies, 1)
		require.Equal(t, tc.allowed, replies[0].allowed, "%s %s", tc.method, tc.path)
	}
	// Matched requests, including endpoint policy refusals, implicit HEAD, and
	// ServeMux's redirects, never reach the unmatched handler.
	replies = nil
	require.Equal(t, "ok", request(h, "GET", "/items/1", "").Body.String())
	require.Equal(t, 200, request(h, "HEAD", "/items/1", "").Code)
	require.Equal(t, "ok", request(h, "GET", "/items/a%2Fb", "").Body.String())
	require.Equal(t, 401, request(h, "GET", "/private", "").Code)
	require.Equal(t, 307, request(h, "GET", "/files/7", "").Code)
	require.Equal(t, 307, request(h, "GET", "/x/../items/1", "").Code)
	require.Empty(t, replies)

	inv := r.Inventory()
	require.Equal(t, "test-unmatched", inv.Unmatched.Name)
	require.Equal(t, []string{"global-header"}, inv.Unmatched.Stages)
	require.Equal(t, inv.DefaultRequest, inv.Unmatched.Request, "unset fields take the registry defaults")
	require.Equal(t, inv.DefaultResponse, inv.Unmatched.Response)
	inv.Unmatched.Stages[0] = "changed"
	require.Equal(t, "global-header", r.Inventory().Unmatched.Stages[0])
}

func TestUnmatchedDeclarations(t *testing.T) {
	handle := func(http.ResponseWriter, *http.Request, []string) {}
	require.Panics(t, func() {
		httpregistry.New(compiler, httpregistry.Config{Unmatched: &httpregistry.Unmatched{Handle: handle}})
	})
	require.Panics(t, func() { httpregistry.New(compiler, httpregistry.Config{Unmatched: &httpregistry.Unmatched{Name: "x"}}) })
	// Without a handler, ServeMux replies and the inventory has no unmatched entry.
	r := httpregistry.New(compiler, httpregistry.Config{})
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a", Metadata: metadata{Public: true}}, httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	h := r.Handler()
	require.Equal(t, 404, request(h, "GET", "/missing", "").Code)
	w := request(h, "POST", "/a", "")
	require.Equal(t, 405, w.Code)
	require.Equal(t, "GET, HEAD", w.Header().Get("Allow"))
	data, err := json.Marshal(r.Inventory())
	require.NoError(t, err)
	require.NotContains(t, string(data), `"unmatched":`)
}

func TestTrailingPlaceholder(t *testing.T) {
	r := httpregistry.New(func(httpregistry.Spec[metadata]) ([]httpregistry.Stage, error) {
		// Stages read placeholders by name, as handlers do.
		return []httpregistry.Stage{{Name: "header", Wrap: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("X-Name", httpregistry.PathParam(req, "name"))
				next.ServeHTTP(w, req)
			})
		}}}, nil
	}, httpregistry.Config{})
	echo := httpregistry.Custom(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprintf(w, "%s|%s", httpregistry.PathParam(req, "id"), httpregistry.PathParam(req, "name"))
	}))
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/files/{id}/{name...}"}, echo)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/files/{id}/index"}, httpregistry.Custom(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "literal")
	})))
	h := r.Handler()
	for path, want := range map[string]string{
		"/files/7/a/b.txt": "7|a/b.txt",
		"/files/7/":        "7|",
		"/files/7/a/":      "7|a/",
		"/files/7/index":   "literal", // A literal route takes precedence.
	} {
		w := request(h, "GET", path, "")
		require.Equal(t, 200, w.Code, path)
		require.Equal(t, want, w.Body.String(), path)
	}
	w := request(h, "GET", "/files/7/a/b.txt", "")
	require.Equal(t, "a/b.txt", w.Header().Get("X-Name"))
	// ServeMux redirects the bare parent of a {name...} path.
	w = request(h, "GET", "/files/7", "")
	require.Equal(t, 307, w.Code)
	require.Equal(t, "/files/7/", w.Header().Get("Location"))
	require.Equal(t, 405, request(h, "POST", "/files/7/a", "").Code)
	inv := r.Inventory()
	require.Equal(t, "/files/{id}/{name...}", inv.Endpoints[1].Path)
}

func TestMatchedPath(t *testing.T) {
	var matched []string
	logger := httpregistry.Stage{Name: "log", Wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			require.Empty(t, httpregistry.MatchedPath(req)) // Not yet routed.
			next.ServeHTTP(w, req)
			matched = append(matched, httpregistry.MatchedPath(req))
		})
	}}
	r := httpregistry.New(compiler, httpregistry.Config{Stages: []httpregistry.Stage{logger}})
	ok := httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/items/{id}", Metadata: metadata{Public: true}}, ok)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/private"}, ok)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/files/{name...}", Metadata: metadata{Public: true}}, ok)
	h := r.Handler()
	for _, path := range []string{"/items/1", "/private", "/files/a/b", "/missing"} {
		request(h, "GET", path, "")
	}
	request(h, "HEAD", "/items/1", "")
	request(h, "POST", "/items/1", "")
	// A stage's refusal still names the route, and HEAD names the GET route;
	// unmatched requests name none.
	require.Equal(t, []string{"/items/{id}", "/private", "/files/{name...}", "", "/items/{id}", ""}, matched)
	require.Empty(t, httpregistry.MatchedPath(httptest.NewRequest("GET", "/items/1", nil)))
}

func TestBodyLimits(t *testing.T) {
	// readBody answers 413 for *http.MaxBytesError and echoes the length otherwise.
	readHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		var size *http.MaxBytesError
		if errors.As(err, &size) {
			w.WriteHeader(413)
			return
		}
		fmt.Fprint(w, len(data))
	})
	readBody := httpregistry.Custom(readHandler)
	limit := func(n int64) httpregistry.RequestPolicy { return httpregistry.RequestPolicy{MaxBodyBytes: n} }
	var compiled []int64
	r := httpregistry.New(func(spec httpregistry.Spec[metadata]) ([]httpregistry.Stage, error) {
		compiled = append(compiled, spec.Request.MaxBodyBytes)
		return nil, nil
	}, httpregistry.Config{Unmatched: &httpregistry.Unmatched{Name: "unmatched", Handle: func(w http.ResponseWriter, req *http.Request, _ []string) {
		readHandler(w, req)
	}, Request: limit(8)}})
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/small", Request: limit(8)}, readBody)
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/default"}, readBody)
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/unlimited", Request: limit(httpregistry.NoBodyLimit)}, readBody)
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/off", Request: limit(4), When: &httpregistry.Condition{Name: "off"}}, readBody)
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/files/{name...}", Request: limit(8)}, readBody)
	// The compiler sees each declaration's resolved limit: zero takes the 1 MiB default.
	const mib = 1 << 20
	require.Equal(t, []int64{8, mib, httpregistry.NoBodyLimit, 4, 8}, compiled)
	h := r.Handler()
	for _, tc := range []struct {
		path string
		size int
		want string
	}{
		{"/small", 8, "8"}, {"/small", 9, ""},
		{"/default", mib, "1048576"}, {"/default", mib + 1, ""},
		{"/unlimited", mib + 1, "1048577"},
		{"/files/inner", 8, "8"}, {"/files/inner", 9, ""},
		{"/missing", 8, "8"}, {"/missing", 9, ""},
	} {
		w := request(h, "POST", tc.path, strings.Repeat("x", tc.size))
		if tc.want == "" {
			require.Equal(t, 413, w.Code, "%s %d", tc.path, tc.size)
		} else {
			require.Equal(t, tc.want, w.Body.String(), "%s %d", tc.path, tc.size)
		}
	}

	// Every entry reports its own resolved limit, disabled ones included.
	inv := r.Inventory()
	got := map[string]int64{}
	for _, e := range inv.Endpoints {
		got[e.Path] = e.Request.MaxBodyBytes
	}
	require.Equal(t, map[string]int64{"/small": 8, "/default": mib, "/unlimited": httpregistry.NoBodyLimit, "/off": 4, "/files/{name...}": 8}, got)
	require.Equal(t, int64(8), inv.Unmatched.Request.MaxBodyBytes)
	require.Equal(t, int64(mib), inv.DefaultRequest.MaxBodyBytes)
	data, err := json.Marshal(inv)
	require.NoError(t, err)
	require.Contains(t, string(data), `"schema_version":13`)
	require.Contains(t, string(data), `"request":{"max_body_bytes":8,"cross_origin":"protect","rate_limits":["default"],"timeout":"30s"}`)
	require.Contains(t, string(data), `"request":{"max_body_bytes":-1,"cross_origin":"protect","rate_limits":["default"],"timeout":"30s"}`)
}

func TestRegistryBodyLimitDefault(t *testing.T) {
	r := httpregistry.New(compiler, httpregistry.Config{Request: httpregistry.RequestPolicy{MaxBodyBytes: 4}})
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/", Metadata: metadata{Public: true}}, httpregistry.Custom(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			w.WriteHeader(413)
		}
	})))
	require.Equal(t, 413, request(r.Handler(), "POST", "/", "12345").Code)
	require.Equal(t, int64(4), r.Inventory().Endpoints[0].Request.MaxBodyBytes)

	none := httpregistry.New(compiler, httpregistry.Config{Request: httpregistry.RequestPolicy{MaxBodyBytes: httpregistry.NoBodyLimit}})
	none.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/"}, httpregistry.Custom(http.NotFoundHandler()))
	require.Equal(t, httpregistry.NoBodyLimit, none.Inventory().Endpoints[0].Request.MaxBodyBytes)
}

func TestBodyLimitWrapsEndpointStages(t *testing.T) {
	// Endpoint stages run inside the limit, so a stage that reads the body is capped too.
	r := httpregistry.New(func(httpregistry.Spec[metadata]) ([]httpregistry.Stage, error) {
		return []httpregistry.Stage{{Name: "read", Wrap: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if _, err := io.ReadAll(req.Body); err != nil {
					w.WriteHeader(413)
					return
				}
				next.ServeHTTP(w, req)
			})
		}}}, nil
	}, httpregistry.Config{})
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/", Request: httpregistry.RequestPolicy{MaxBodyBytes: 4}}, httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	require.Equal(t, 413, request(r.Handler(), "POST", "/", "12345").Code)
	require.Equal(t, 200, request(r.Handler(), "POST", "/", "1234").Code)
}

func TestBodyLimitDeclarations(t *testing.T) {
	ok := httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	const msg = "httpregistry: request body limit must be positive or NoBodyLimit"
	bad := httpregistry.RequestPolicy{MaxBodyBytes: -2}
	require.PanicsWithValue(t, msg, func() {
		httpregistry.New(compiler, httpregistry.Config{}).Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/", Request: bad}, ok)
	})
	require.PanicsWithValue(t, msg, func() {
		httpregistry.New(compiler, httpregistry.Config{Unmatched: &httpregistry.Unmatched{Name: "x", Handle: func(http.ResponseWriter, *http.Request, []string) {}, Request: bad}})
	})
	require.PanicsWithValue(t, msg, func() { httpregistry.New(compiler, httpregistry.Config{Request: bad}) })
}
