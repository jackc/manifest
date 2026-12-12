package httpregistry_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/manifest/httpregistry"
	"github.com/stretchr/testify/require"
)

type tenantKey struct{}

// hostZones resolves "staff.test" to staff, "*.shop.test" to shop with the
// host as its tenant, and every other host to other.
func hostZones() *httpregistry.ZoneResolver {
	return &httpregistry.ZoneResolver{
		Name:  "by-host",
		Zones: []string{"staff", "shop", "other"},
		Resolve: func(r *http.Request) (string, *http.Request, error) {
			switch {
			case r.Host == "staff.test":
				return "staff", nil, nil
			case len(r.Host) > len(".shop.test") && r.Host[len(r.Host)-len(".shop.test"):] == ".shop.test":
				return "shop", r.WithContext(context.WithValue(r.Context(), tenantKey{}, r.Host)), nil
			}
			return "other", nil, nil
		},
	}
}

func says(text string) httpregistry.Endpoint {
	return httpregistry.Custom(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenant, _ := r.Context().Value(tenantKey{}).(string)
		fmt.Fprintf(w, "%s|%s|%s", text, httpregistry.ZoneOf(r), tenant)
	}))
}

func zoned(method, path string, zones ...string) httpregistry.Spec[metadata] {
	return httpregistry.Spec[metadata]{Method: method, Path: path, Zones: zones, Metadata: metadata{Public: true}}
}

func hostRequest(h http.Handler, method, host, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.Host = host
	return serve(h, req)
}

func TestZonesRouteTheSamePathToDifferentEndpoints(t *testing.T) {
	r := httpregistry.New(compiler, httpregistry.Config{Zone: hostZones()})
	r.Handle(zoned("GET", "/users", "staff"), says("staff users"))
	r.Handle(zoned("GET", "/users", "shop"), says("shop users"))
	r.Handle(zoned("POST", "/users", "shop"), says("shop create"))
	r.Handle(zoned("GET", "/health", "staff", "shop", "other"), says("health"))
	h := r.Handler()

	require.Equal(t, "staff users|staff|", hostRequest(h, "GET", "staff.test", "/users").Body.String())
	require.Equal(t, "shop users|shop|a.shop.test", hostRequest(h, "GET", "a.shop.test", "/users").Body.String())
	require.Equal(t, "shop create|shop|b.shop.test", hostRequest(h, "POST", "b.shop.test", "/users").Body.String())
	for _, host := range []string{"staff.test", "a.shop.test", "elsewhere.test"} {
		require.Equal(t, 200, hostRequest(h, "GET", host, "/health").Code, host)
	}

	// Without an unmatched handler, ServeMux answers from the zone's own
	// endpoints: a path in another zone is not found, and Allow lists only
	// the zone's methods.
	require.Equal(t, 404, hostRequest(h, "GET", "elsewhere.test", "/users").Code)
	w := hostRequest(h, "POST", "staff.test", "/users")
	require.Equal(t, 405, w.Code)
	require.Equal(t, "GET, HEAD", w.Header().Get("Allow"))
	w = hostRequest(h, "DELETE", "a.shop.test", "/users")
	require.Equal(t, 405, w.Code)
	require.Equal(t, "GET, HEAD, POST", w.Header().Get("Allow"))
}

func TestZonesUnmatchedHandlerSeesItsZonesMethods(t *testing.T) {
	type reply struct {
		zone, tenant string
		allowed      []string
	}
	var got reply
	r := httpregistry.New(compiler, httpregistry.Config{
		Zone: hostZones(),
		Unmatched: &httpregistry.Unmatched{Name: "test-unmatched", Handle: func(w http.ResponseWriter, req *http.Request, allowed []string) {
			tenant, _ := req.Context().Value(tenantKey{}).(string)
			got = reply{httpregistry.ZoneOf(req), tenant, allowed}
			w.WriteHeader(418)
		}},
	})
	r.Handle(zoned("GET", "/users", "staff"), says("staff"))
	r.Handle(zoned("POST", "/users", "shop"), says("shop"))
	// A disabled declaration is not allowed in its zone, though the same
	// pattern is enabled in another.
	off := zoned("DELETE", "/users", "shop")
	off.When = &httpregistry.Condition{Name: "off"}
	r.Handle(off, says("off"))
	r.Handle(zoned("DELETE", "/users", "staff"), says("staff delete"))
	h := r.Handler()

	for _, tc := range []struct {
		method, host, path string
		want               reply
	}{
		{"GET", "elsewhere.test", "/users", reply{"other", "", []string{}}},
		{"PUT", "staff.test", "/users", reply{"staff", "", []string{"GET", "HEAD", "DELETE"}}},
		{"PUT", "a.shop.test", "/users", reply{"shop", "a.shop.test", []string{"POST"}}},
		{"GET", "a.shop.test", "/users", reply{"shop", "a.shop.test", []string{"POST"}}},
		{"GET", "staff.test", "/missing", reply{"staff", "", []string{}}},
	} {
		got = reply{}
		require.Equal(t, 418, hostRequest(h, tc.method, tc.host, tc.path).Code)
		require.Equal(t, tc.want, got, "%s %s%s", tc.method, tc.host, tc.path)
	}
}

func TestZoneConflictsAreCheckedWithinAZone(t *testing.T) {
	ep := says("x")
	// The same or overlapping patterns in different zones do not conflict.
	r := httpregistry.New(compiler, httpregistry.Config{Zone: hostZones()})
	r.Handle(zoned("GET", "/a", "staff"), ep)
	r.Handle(zoned("GET", "/a", "shop"), ep)
	r.Handle(zoned("GET", "/b/{x}", "staff"), ep)
	r.Handle(zoned("GET", "/{y}/c", "shop"), ep)

	for _, tc := range []struct {
		name          string
		first, second httpregistry.Spec[metadata]
	}{
		{"duplicate", zoned("GET", "/a", "staff"), zoned("GET", "/a", "staff")},
		{"shared zone", zoned("GET", "/a", "staff", "shop"), zoned("GET", "/a", "other", "shop")},
		{"ambiguous", zoned("GET", "/b/{x}", "shop"), zoned("GET", "/{y}/c", "shop")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Panics(t, func() {
				r := httpregistry.New(compiler, httpregistry.Config{Zone: hostZones()})
				r.Handle(tc.first, ep)
				r.Handle(tc.second, ep)
			})
		})
	}
	// Disabled declarations count, and the panic names the zone.
	require.PanicsWithValue(t, "httpregistry: GET /a in zone shop: GET /a matches the same requests as GET /a", func() {
		r := httpregistry.New(compiler, httpregistry.Config{Zone: hostZones()})
		off := zoned("GET", "/a", "staff", "shop")
		off.When = &httpregistry.Condition{Name: "off"}
		r.Handle(off, ep)
		r.Handle(zoned("GET", "/a", "shop"), ep)
	})
}

func TestZoneDeclarations(t *testing.T) {
	ep := says("x")
	resolve := func(*http.Request) (string, *http.Request, error) { return "a", nil, nil }
	for _, tc := range []struct {
		name, panic string
		zone        *httpregistry.ZoneResolver
	}{
		{"no name", "httpregistry: zone resolver name and function are required", &httpregistry.ZoneResolver{Zones: []string{"a"}, Resolve: resolve}},
		{"no function", "httpregistry: zone resolver name and function are required", &httpregistry.ZoneResolver{Name: "x", Zones: []string{"a"}}},
		{"no zones", "httpregistry: zone resolver declares no zones", &httpregistry.ZoneResolver{Name: "x", Resolve: resolve}},
		{"empty zone", "httpregistry: empty zone name", &httpregistry.ZoneResolver{Name: "x", Zones: []string{"a", ""}, Resolve: resolve}},
		{"repeated zone", `httpregistry: zone "a" is repeated`, &httpregistry.ZoneResolver{Name: "x", Zones: []string{"a", "a"}, Resolve: resolve}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.PanicsWithValue(t, tc.panic, func() { httpregistry.New(compiler, httpregistry.Config{Zone: tc.zone}) })
		})
	}

	zones := func() *httpregistry.Registry[metadata] {
		return httpregistry.New(compiler, httpregistry.Config{Zone: hostZones()})
	}
	require.PanicsWithValue(t, "httpregistry: GET /a: zones are required", func() { zones().Handle(zoned("GET", "/a"), ep) })
	require.PanicsWithValue(t, `httpregistry: GET /a: unknown zone "nowhere"`, func() { zones().Handle(zoned("GET", "/a", "staff", "nowhere"), ep) })
	require.PanicsWithValue(t, `httpregistry: GET /a: zone "staff" is named twice`, func() { zones().Handle(zoned("GET", "/a", "staff", "staff"), ep) })
	require.PanicsWithValue(t, "httpregistry: GET /a: zones need Config.Zone", func() {
		httpregistry.New(compiler, httpregistry.Config{}).Handle(zoned("GET", "/a", "staff"), ep)
	})

	// New and Handle keep their own copies.
	z := hostZones()
	r := httpregistry.New(compiler, httpregistry.Config{Zone: z})
	z.Name, z.Zones[0] = "changed", "changed"
	spec := zoned("GET", "/a", "staff", "shop")
	r.Handle(spec, ep)
	spec.Zones[0] = "changed"
	inv := r.Inventory()
	require.Equal(t, &httpregistry.ZoneEntry{Name: "by-host", Zones: []string{"staff", "shop", "other"}, Failed: "default"}, inv.Zone)
	require.Equal(t, []string{"staff", "shop"}, inv.Endpoints[0].Zones)
	inv.Zone.Zones[0], inv.Endpoints[0].Zones[0] = "changed", "changed"
	require.Equal(t, "staff", r.Inventory().Zone.Zones[0])
	require.Equal(t, "staff", r.Inventory().Endpoints[0].Zones[0])
}

func TestZoneResolvesOnceBeforeGlobalStages(t *testing.T) {
	resolved := 0
	var inStage []string
	z := hostZones()
	inner := z.Resolve
	z.Resolve = func(r *http.Request) (string, *http.Request, error) {
		resolved++
		require.NotEmpty(t, httpregistry.RequestID(r.Context()), "the resolver runs inside request handling")
		require.Empty(t, httpregistry.ZoneOf(r))
		return inner(r)
	}
	stage := httpregistry.Stage{Name: "see-zone", Wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenant, _ := r.Context().Value(tenantKey{}).(string)
			inStage = append(inStage, httpregistry.ZoneOf(r)+"|"+tenant)
			// A stage that replaces the request keeps its zone.
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), struct{}{}, 1)))
		})
	}}
	r := httpregistry.New(compiler, httpregistry.Config{Zone: z, Stages: []httpregistry.Stage{stage}})
	r.Handle(zoned("GET", "/users", "shop"), says("shop"))
	h := r.Handler()

	require.Equal(t, "shop|shop|a.shop.test", hostRequest(h, "GET", "a.shop.test", "/users").Body.String())
	require.Equal(t, 404, hostRequest(h, "GET", "staff.test", "/users").Code)
	require.Equal(t, 2, resolved)
	require.Equal(t, []string{"shop|a.shop.test", "staff|"}, inStage)
	require.Empty(t, httpregistry.ZoneOf(httptest.NewRequest("GET", "/", nil)), "a request the registry did not serve")
}

func TestZoneResolverFailures(t *testing.T) {
	failure := errors.New("lookup failed")
	for _, tc := range []struct {
		name    string
		resolve func(*http.Request) (string, *http.Request, error)
		err     string
	}{
		{"error", func(*http.Request) (string, *http.Request, error) { return "", nil, failure }, "lookup failed"},
		{"undeclared zone", func(*http.Request) (string, *http.Request, error) { return "nowhere", nil, nil },
			`httpregistry: zone resolver by-host returned undeclared zone "nowhere"`},
		{"empty zone", func(*http.Request) (string, *http.Request, error) { return "", nil, nil },
			`httpregistry: zone resolver by-host returned undeclared zone ""`},
		{"lost context", func(r *http.Request) (string, *http.Request, error) {
			return "staff", r.WithContext(context.Background()), nil
		}, "httpregistry: zone resolver by-host returned a request without the registry's context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, custom := range []bool{false, true} {
				var rec httpregistry.RequestRecord
				var failed error
				staged := false
				z := hostZones()
				z.Resolve = tc.resolve
				if custom {
					z.Failed = func(w http.ResponseWriter, r *http.Request, err error) {
						failed = err
						require.Empty(t, httpregistry.ZoneOf(r))
						w.WriteHeader(http.StatusBadGateway)
					}
				}
				r := httpregistry.New(compiler, httpregistry.Config{
					Zone: z,
					Stages: []httpregistry.Stage{{Name: "never", Wrap: func(next http.Handler) http.Handler {
						return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { staged = true; next.ServeHTTP(w, r) })
					}}},
					Log: &httpregistry.RequestLog{Name: "capture", Write: func(_ context.Context, r httpregistry.RequestRecord) { rec = r }},
				})
				r.Handle(zoned("GET", "/users", "staff"), says("staff"))
				w := hostRequest(r.Handler(), "GET", "staff.test", "/users")

				if custom {
					require.Equal(t, http.StatusBadGateway, w.Code)
					require.EqualError(t, failed, tc.err)
					require.Equal(t, "custom", r.Inventory().Zone.Failed)
				} else {
					require.Equal(t, 500, w.Code)
					require.Equal(t, "Internal Server Error\n", w.Body.String())
				}
				require.False(t, staged, "no stage or endpoint runs")
				require.Equal(t, w.Code, rec.Status)
				require.EqualError(t, rec.Err, tc.err)
				require.Empty(t, rec.Zone)
				require.Empty(t, rec.Route)
				require.NotEmpty(t, w.Header().Get(httpregistry.RequestIDHeader))
			}
		})
	}

	// A Failed that writes nothing is a 500.
	z := hostZones()
	z.Resolve = func(*http.Request) (string, *http.Request, error) { return "", nil, failure }
	z.Failed = func(http.ResponseWriter, *http.Request, error) {}
	require.Equal(t, 500, hostRequest(httpregistry.New(compiler, httpregistry.Config{Zone: z}).Handler(), "GET", "staff.test", "/").Code)
}

func TestZoneResolverPanicIsRecovered(t *testing.T) {
	var rec httpregistry.RequestRecord
	z := hostZones()
	z.Resolve = func(*http.Request) (string, *http.Request, error) { panic("boom") }
	r := httpregistry.New(compiler, httpregistry.Config{
		Zone: z,
		Log:  &httpregistry.RequestLog{Name: "capture", Write: func(_ context.Context, r httpregistry.RequestRecord) { rec = r }},
	})
	w := hostRequest(r.Handler(), "GET", "staff.test", "/")
	require.Equal(t, 500, w.Code)
	require.Equal(t, "boom", rec.Panic)
	require.NotEmpty(t, rec.Stack)
	require.Empty(t, rec.Zone)
	require.Empty(t, rec.Route)
}

func TestZonedEndpointIsBuiltOnce(t *testing.T) {
	built, compiled := 0, 0
	r := httpregistry.New(func(spec httpregistry.Spec[metadata]) ([]httpregistry.Stage, error) {
		compiled++
		require.Equal(t, []string{"staff", "shop"}, spec.Zones, "the compiler sees the zones")
		return nil, nil
	}, httpregistry.Config{Zone: hostZones()})
	r.Handle(zoned("GET", "/shared", "staff", "shop"), httpregistry.CustomFactory(func() (http.Handler, error) {
		built++
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, httpregistry.ZoneOf(r)) }), nil
	}))
	h := r.Handler()
	require.Equal(t, "staff", hostRequest(h, "GET", "staff.test", "/shared").Body.String())
	require.Equal(t, "shop", hostRequest(h, "GET", "a.shop.test", "/shared").Body.String())
	require.Equal(t, 404, hostRequest(h, "GET", "elsewhere.test", "/shared").Code)
	require.Equal(t, 1, built)
	require.Equal(t, 1, compiled)
	require.Len(t, r.Inventory().Endpoints, 1)
}

func TestZonesAreCopiedBeforeTheFactoryRuns(t *testing.T) {
	r := httpregistry.New(compiler, httpregistry.Config{Zone: hostZones()})
	spec := zoned("GET", "/a", "staff")
	r.Handle(spec, httpregistry.CustomFactory(func() (http.Handler, error) {
		spec.Zones[0] = "shop" // the caller's slice, changed during registration
		return http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), nil
	}))
	h := r.Handler()
	require.Equal(t, []string{"staff"}, r.Inventory().Endpoints[0].Zones)
	require.Equal(t, 200, hostRequest(h, "GET", "staff.test", "/a").Code, "served where the inventory says")
	require.Equal(t, 404, hostRequest(h, "GET", "a.shop.test", "/a").Code)
}

func TestZonesAreCopiedForTheCompiler(t *testing.T) {
	r := httpregistry.New(func(spec httpregistry.Spec[metadata]) ([]httpregistry.Stage, error) {
		spec.Zones[0] = "shop"
		return nil, nil
	}, httpregistry.Config{Zone: hostZones()})
	off := zoned("GET", "/a", "shop")
	off.When = &httpregistry.Condition{Name: "off"}
	r.Handle(off, says("off"))
	r.Handle(zoned("GET", "/a", "staff"), says("staff"))
	h := r.Handler()
	require.Equal(t, 200, hostRequest(h, "GET", "staff.test", "/a").Code)
	require.Equal(t, 404, hostRequest(h, "GET", "a.shop.test", "/a").Code, "the disabled declaration's zone serves nothing")
	inv := r.Inventory()
	require.Equal(t, []string{"shop"}, inv.Endpoints[0].Zones)
	require.Equal(t, []string{"staff"}, inv.Endpoints[1].Zones)
}

func TestZoneOfIsSafeDuringResolve(t *testing.T) {
	z := hostZones()
	read := make(chan string)
	z.Resolve = func(r *http.Request) (string, *http.Request, error) {
		// Work the resolver starts may ask for the zone while it is set.
		go func() { read <- httpregistry.ZoneOf(r) }()
		return "staff", nil, nil
	}
	var rec httpregistry.RequestRecord
	r := httpregistry.New(compiler, httpregistry.Config{
		Zone: z,
		Log:  &httpregistry.RequestLog{Name: "capture", Write: func(_ context.Context, r httpregistry.RequestRecord) { rec = r }},
	})
	r.Handle(zoned("GET", "/a", "staff"), says("x"))
	require.Equal(t, 200, hostRequest(r.Handler(), "GET", "staff.test", "/a").Code)
	require.Contains(t, []string{"", "staff"}, <-read)
	// A log writer reads the record's zone: its request is the one the
	// registry received, which does not carry the registry's context.
	require.Equal(t, "staff", rec.Zone)
	require.Empty(t, httpregistry.ZoneOf(rec.Request))
}

func TestZoneInRateLimitKeyRecordAndHooks(t *testing.T) {
	logger, out := newLogger(slog.LevelInfo)
	var recovered string
	r := httpregistry.New(compiler, httpregistry.Config{
		Zone: hostZones(),
		Log:  httpregistry.SlogLog(logger),
		// Recovered gets the request as the registry received it, without
		// the resolver's context values, and still learns its zone.
		Recovered: func(w http.ResponseWriter, r *http.Request) {
			tenant, _ := r.Context().Value(tenantKey{}).(string)
			recovered = httpregistry.ZoneOf(r) + "|" + tenant
			w.WriteHeader(500)
		},
		RateLimit: httpregistry.RateLimitConfig{
			Limits: []httpregistry.RateLimit{{Name: "per-zone", Key: "zone", Limit: 1, Per: time.Hour}},
			Keys:   []httpregistry.RateLimitKey{{Name: "zone", Key: httpregistry.ZoneOf}},
		},
	})
	spec := zoned("GET", "/shared", "staff", "shop")
	spec.Request.RateLimits = []string{"per-zone"}
	r.Handle(spec, says("shared"))
	r.Handle(zoned("GET", "/panic", "shop"), httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })))
	h := r.Handler()

	// One limit, a bucket for each zone.
	require.Equal(t, 200, hostRequest(h, "GET", "staff.test", "/shared").Code)
	require.Equal(t, 200, hostRequest(h, "GET", "a.shop.test", "/shared").Code)
	require.Equal(t, 429, hostRequest(h, "GET", "b.shop.test", "/shared").Code)
	require.Equal(t, 404, hostRequest(h, "GET", "elsewhere.test", "/shared").Code)
	recs := out.records(t)
	require.Len(t, recs, 4)
	require.Equal(t, "staff", recs[0]["http.zone"])
	require.Equal(t, "shop", recs[1]["http.zone"])
	require.Equal(t, "/shared", recs[1]["http.route"])
	require.Equal(t, "shop", recs[2]["http.zone"])
	require.Equal(t, "other", recs[3]["http.zone"], "an unmatched request still has its zone")
	require.NotContains(t, recs[3], "http.route")

	require.Equal(t, 500, hostRequest(h, "GET", "a.shop.test", "/panic").Code)
	require.Equal(t, "shop|", recovered)
}

func TestZoneInventory(t *testing.T) {
	r := httpregistry.New(compiler, httpregistry.Config{Zone: hostZones()})
	r.Handle(zoned("POST", "/users", "shop"), says("x"))
	r.Handle(zoned("GET", "/users", "staff"), says("x"))
	r.Handle(zoned("GET", "/users", "shop", "other"), says("x"))
	r.Handle(zoned("GET", "/health", "staff", "shop", "other"), says("x"))
	inv := r.Inventory()
	require.Equal(t, 12, inv.SchemaVersion)
	var order []string
	for _, e := range inv.Endpoints {
		order = append(order, fmt.Sprint(e.Method, " ", e.Path, " ", e.Zones))
	}
	require.Equal(t, []string{
		"GET /health [staff shop other]",
		"GET /users [shop other]",
		"GET /users [staff]",
		"POST /users [shop]",
	}, order, "sorted by path, method, then zones")
	data, err := json.Marshal(inv)
	require.NoError(t, err)
	require.Contains(t, string(data), `"zone":{"name":"by-host","zones":["staff","shop","other"],"failed":"default"}`)
	require.Contains(t, string(data), `{"method":"GET","path":"/users","zones":["staff"],"metadata":`)

	// Without a resolver the inventory has no zones.
	plain := httpregistry.New(compiler, httpregistry.Config{})
	plain.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/a"}, says("x"))
	data, err = json.Marshal(plain.Inventory())
	require.NoError(t, err)
	require.NotContains(t, string(data), "zone")
}
