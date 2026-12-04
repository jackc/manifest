package httpregistry

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
)

// CrossOriginMode decides whether an endpoint accepts unsafe cross-origin
// requests from browsers.
type CrossOriginMode string

const (
	// CrossOriginProtect rejects non-GET, HEAD, and OPTIONS requests that a
	// browser marks as cross-origin, as http.CrossOriginProtection does.
	// Requests without Sec-Fetch-Site or Origin, such as those from
	// non-browser clients, are accepted.
	CrossOriginProtect CrossOriginMode = "protect"
	// CrossOriginAllow accepts cross-origin requests. Declare it only for an
	// endpoint that browsers on other sites must reach and that does not act
	// on the browser's cookies.
	CrossOriginAllow CrossOriginMode = "allow"
)

// CrossOriginConfig configures cross-origin protection for every endpoint
// whose RequestPolicy.CrossOrigin is CrossOriginProtect.
type CrossOriginConfig struct {
	// TrustedOrigins are origins, such as "https://app.example.com", whose
	// requests are accepted although they are cross-origin. Each must be a
	// scheme and host, with an optional port and no user information.
	TrustedOrigins []string
	// Denied writes the response to a rejected request. Nil writes a
	// plain-text 403. The rejection's reason is the request's log error.
	Denied func(w http.ResponseWriter, r *http.Request)
}

// CrossOriginEntry describes Config.CrossOrigin in the inventory.
type CrossOriginEntry struct {
	TrustedOrigins []string `json:"trusted_origins"`
	// Denied is "default" for the plain-text 403, "custom" for
	// CrossOriginConfig.Denied.
	Denied string `json:"denied"`
}

// crossOrigin is a validated CrossOriginConfig.
type crossOrigin struct {
	protection *http.CrossOriginProtection
	denied     func(w http.ResponseWriter, r *http.Request)
	entry      CrossOriginEntry
}

func newCrossOrigin(c CrossOriginConfig) crossOrigin {
	co := crossOrigin{
		protection: http.NewCrossOriginProtection(),
		denied:     c.Denied,
		entry:      CrossOriginEntry{TrustedOrigins: slices.Clone(c.TrustedOrigins), Denied: "custom"},
	}
	if co.entry.TrustedOrigins == nil {
		co.entry.TrustedOrigins = []string{}
	}
	for i, o := range c.TrustedOrigins {
		// An origin with user information may hold a password, and the
		// errors of url.Parse and AddTrustedOrigin quote the whole value, so
		// it is checked first and never quoted.
		u, err := url.Parse(o)
		if err != nil {
			panic(fmt.Sprintf("httpregistry: trusted origin %d: %v", i, err.(*url.Error).Err))
		}
		// AddTrustedOrigin accepts user information, but a browser's Origin
		// never carries it, so such an origin would never match.
		if u.User != nil {
			panic(fmt.Sprintf("httpregistry: trusted origin %s://%s has user information", u.Scheme, u.Host))
		}
		if err := co.protection.AddTrustedOrigin(o); err != nil {
			panic("httpregistry: " + err.Error())
		}
	}
	if co.denied == nil {
		co.entry.Denied = "default"
		co.denied = func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		}
	}
	return co
}

// wrap rejects cross-origin requests to next as mode declares.
func (co crossOrigin) wrap(mode CrossOriginMode, next http.Handler) http.Handler {
	if mode == CrossOriginAllow {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := co.protection.Check(r); err != nil {
			SetLogError(r.Context(), err)
			co.denied(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
