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
		if reason := invalidOrigin(o); reason != "" {
			panic(fmt.Sprintf("httpregistry: CrossOrigin.TrustedOrigins[%d] %s", i, reason))
		}
		if err := co.protection.AddTrustedOrigin(o); err != nil {
			// invalidOrigin applies every check AddTrustedOrigin does.
			panic(fmt.Sprintf("httpregistry: CrossOrigin.TrustedOrigins[%d] is not a valid origin", i))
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

// invalidOrigin says why o is not a valid trusted origin, or returns "".
// A malformed origin may hold a password anywhere, even where url.Parse
// sees a port or an opaque path, and the errors of url.Parse and
// AddTrustedOrigin quote the value, so neither the value nor those errors
// are ever reported.
func invalidOrigin(o string) string {
	u, err := url.Parse(o)
	switch {
	case err != nil:
		return "is not a valid URL"
	case u.Scheme == "":
		return "has no scheme"
	case u.User != nil:
		// AddTrustedOrigin accepts user information, but a browser's
		// Origin never carries it, so such an origin would never match.
		return "has user information"
	case u.Host == "":
		return "has no host"
	case u.Path != "" || u.RawPath != "" || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return "has a path, query, or fragment"
	}
	return ""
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
