package httpregistry

import (
	"fmt"
	"net/http"
	"slices"
)

// ZoneResolver names the zone of every request. Endpoints declare the zones
// they answer in, and a request matches only its own zone's endpoints, so one
// method and path can be a different endpoint in each zone. The registry
// gives zones no meaning: an application might resolve them from the host, or
// from a header a trusted proxy sets.
//
// Every request has exactly one zone. An application that turns some requests
// away declares a zone for them and registers the few endpoints, if any,
// that answer there.
type ZoneResolver struct {
	// Name identifies the resolver in the inventory, as Unmatched.Name does.
	Name string
	// Zones declares every zone Resolve can return. The inventory keeps
	// their order.
	Zones []string
	// Resolve returns the request's zone, which must be one of Zones. It may
	// also return a request to serve in r's place, made with r.WithContext,
	// to carry values such as the tenant it found to stages and handlers;
	// nil keeps r.
	//
	// It runs once per request, unmatched ones included, before Config.Stages
	// and before routing. No rate limit, endpoint timeout, or body limit
	// applies yet, so it must be cheap: cache what it looks up, and do not
	// read the body. Its panics are recovered like a stage's.
	Resolve func(r *http.Request) (zone string, next *http.Request, err error)
	// Failed writes the response when Resolve returns an error, an
	// undeclared zone, or a request that lost the registry's context. Nil
	// writes a plain-text 500. If it writes nothing, the status is 500. The
	// response gets Config.Response's policy, the request has no zone, and
	// the error is recorded as SetLogError records one.
	Failed func(w http.ResponseWriter, r *http.Request, err error)
}

// ZoneEntry describes Config.Zone in the inventory.
type ZoneEntry struct {
	Name  string   `json:"name"`
	Zones []string `json:"zones"`
	// Failed is "default" for the plain-text 500, "custom" for
	// ZoneResolver.Failed.
	Failed string `json:"failed"`
}

// ZoneOf returns the zone Config.Zone's resolver named for r. It is "" when
// the registry has no resolver, before the resolver has run, when it failed,
// and for a request the registry did not serve. It reads the registry's
// request state, so it also answers for a request that a stage replaced with
// WithContext, and for the request that Config.Recovered, Config.TimedOut,
// and a RateLimitKey receive.
func ZoneOf(r *http.Request) string {
	if st := stateOf(r.Context()); st != nil {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.zone
	}
	return ""
}

// zoneRoutes holds one zone's endpoints. A registry without a resolver has a
// single zone, named "".
type zoneRoutes struct {
	// mux serves enabled endpoints. declared holds every pattern, disabled
	// ones too, so a conflict panics whichever conditions are enabled.
	mux      *http.ServeMux
	declared *http.ServeMux
	patterns map[string]bool // patterns installed on mux
}

func newZoneRoutes() *zoneRoutes {
	return &zoneRoutes{mux: http.NewServeMux(), declared: http.NewServeMux(), patterns: map[string]bool{}}
}

// resolveZones validates Config.Zone and returns the registry's own copy
// with the routes of each zone.
func resolveZones(z *ZoneResolver) (*ZoneResolver, map[string]*zoneRoutes) {
	if z == nil {
		return nil, map[string]*zoneRoutes{"": newZoneRoutes()}
	}
	if z.Name == "" || z.Resolve == nil {
		panic("httpregistry: zone resolver name and function are required")
	}
	if len(z.Zones) == 0 {
		panic("httpregistry: zone resolver declares no zones")
	}
	routes := map[string]*zoneRoutes{}
	for _, name := range z.Zones {
		if name == "" {
			panic("httpregistry: empty zone name")
		}
		if routes[name] != nil {
			panic(fmt.Sprintf("httpregistry: zone %q is repeated", name))
		}
		routes[name] = newZoneRoutes()
	}
	c := *z
	c.Zones = slices.Clone(z.Zones)
	return &c, routes
}

// specZones validates an endpoint's zones against the resolver's and returns
// the zones whose routes it joins. The caller passes its own copy of the
// zones, which a registry without a resolver replaces with its single zone.
func (r *Registry[M]) specZones(spec Spec[M]) []string {
	if r.cfg.Zone == nil {
		if len(spec.Zones) != 0 {
			panic(fmt.Sprintf("httpregistry: %s %s: zones need Config.Zone", spec.Method, spec.Path))
		}
		return []string{""}
	}
	if len(spec.Zones) == 0 {
		panic(fmt.Sprintf("httpregistry: %s %s: zones are required", spec.Method, spec.Path))
	}
	for i, name := range spec.Zones {
		if r.routes[name] == nil {
			panic(fmt.Sprintf("httpregistry: %s %s: unknown zone %q", spec.Method, spec.Path, name))
		}
		if slices.Contains(spec.Zones[:i], name) {
			panic(fmt.Sprintf("httpregistry: %s %s: zone %q is named twice", spec.Method, spec.Path, name))
		}
	}
	return spec.Zones
}

// resolveZone runs the resolver for req, whose context carries st. It
// returns the request to serve, or false after answering a failure.
func (z *ZoneResolver) resolveZone(w http.ResponseWriter, req *http.Request, st *requestState) (*http.Request, bool) {
	zone, next, err := z.Resolve(req)
	switch {
	case err != nil:
	case !slices.Contains(z.Zones, zone):
		err = fmt.Errorf("httpregistry: zone resolver %s returned undeclared zone %q", z.Name, zone)
	case next != nil && stateOf(next.Context()) != st:
		err = fmt.Errorf("httpregistry: zone resolver %s returned a request without the registry's context", z.Name)
	}
	if err != nil {
		SetLogError(req.Context(), err)
		tw := &trackingWriter{ResponseWriter: w}
		if z.Failed != nil {
			z.Failed(tw, req, err)
		}
		if !tw.wrote {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		}
		return nil, false
	}
	st.mu.Lock()
	st.zone = zone
	st.mu.Unlock()
	if next != nil {
		req = next
	}
	return req, true
}
