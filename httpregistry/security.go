package httpregistry

import (
	"fmt"
	"net/http"
	"strings"
)

// SecurityMode decides who sets the security headers.
type SecurityMode string

const (
	// SecurityFixed makes the response's security headers exactly those the
	// policy declares: each declared header replaces the handler's, and a
	// security header the policy leaves empty is removed. The inventory
	// therefore shows every security header the endpoint sends.
	SecurityFixed SecurityMode = "fixed"
	// SecurityHandler leaves the security headers to the handler and takes
	// none.
	SecurityHandler SecurityMode = "handler"
)

// SecurityHeaders is a security header policy, taken whole like Compression:
// a zero Mode takes the registry's SecurityHeaders, and then every header
// must be empty too. With SecurityFixed, an empty field sends no header of
// that name; at least one must be set. Values are checked when the policy is
// resolved, and invalid ones panic.
type SecurityHeaders struct {
	Mode SecurityMode `json:"mode"`
	// ContentTypeOptions is X-Content-Type-Options; only "nosniff".
	ContentTypeOptions string `json:"x_content_type_options,omitempty"`
	// ContentSecurityPolicy is Content-Security-Policy.
	ContentSecurityPolicy string `json:"content_security_policy,omitempty"`
	// ReferrerPolicy is Referrer-Policy: one or more policy tokens, such as
	// "no-referrer", separated by commas.
	ReferrerPolicy string `json:"referrer_policy,omitempty"`
	// CrossOriginResourcePolicy is Cross-Origin-Resource-Policy:
	// "same-origin", "same-site", or "cross-origin".
	CrossOriginResourcePolicy string `json:"cross_origin_resource_policy,omitempty"`
	// CrossOriginOpenerPolicy is Cross-Origin-Opener-Policy: "same-origin",
	// "same-origin-allow-popups", "noopener-allow-popups", or "unsafe-none".
	CrossOriginOpenerPolicy string `json:"cross_origin_opener_policy,omitempty"`
	// FrameOptions is X-Frame-Options: "DENY" or "SAMEORIGIN". CSP's
	// frame-ancestors supersedes it in current browsers.
	FrameOptions string `json:"x_frame_options,omitempty"`
	// PermissionsPolicy is Permissions-Policy.
	PermissionsPolicy string `json:"permissions_policy,omitempty"`
	// StrictTransportSecurity is Strict-Transport-Security; it must contain
	// max-age. Leave it to the TLS-terminating proxy where there is one.
	StrictTransportSecurity string `json:"strict_transport_security,omitempty"`
}

// defaultSecurityHeaders suit an API: nothing a browser renders from the
// response may load anything or be framed, and no other site may embed it.
var defaultSecurityHeaders = SecurityHeaders{
	Mode:                      SecurityFixed,
	ContentTypeOptions:        "nosniff",
	ContentSecurityPolicy:     "default-src 'none'; frame-ancestors 'none'",
	ReferrerPolicy:            "no-referrer",
	CrossOriginResourcePolicy: "same-origin",
}

// DefaultSecurityHeaders returns the library's SecurityHeaders, to start an
// endpoint's or the registry's own from:
//
//	s := httpregistry.DefaultSecurityHeaders()
//	s.ContentSecurityPolicy = "default-src 'self'; frame-ancestors 'none'"
//	s.FrameOptions = "DENY"
func DefaultSecurityHeaders() SecurityHeaders { return defaultSecurityHeaders }

// securityHeader is one SecurityHeaders field and how it is validated.
type securityHeader struct {
	name  string // canonical header name
	value func(*SecurityHeaders) *string
	valid func(string) bool
}

var securityHeaderFields = []securityHeader{
	{"X-Content-Type-Options", func(s *SecurityHeaders) *string { return &s.ContentTypeOptions }, oneOf("nosniff")},
	{"Content-Security-Policy", func(s *SecurityHeaders) *string { return &s.ContentSecurityPolicy }, validFieldValue},
	{"Referrer-Policy", func(s *SecurityHeaders) *string { return &s.ReferrerPolicy }, validReferrerPolicy},
	{"Cross-Origin-Resource-Policy", func(s *SecurityHeaders) *string { return &s.CrossOriginResourcePolicy }, oneOf("same-origin", "same-site", "cross-origin")},
	{"Cross-Origin-Opener-Policy", func(s *SecurityHeaders) *string { return &s.CrossOriginOpenerPolicy }, oneOf("same-origin", "same-origin-allow-popups", "noopener-allow-popups", "unsafe-none")},
	{"X-Frame-Options", func(s *SecurityHeaders) *string { return &s.FrameOptions }, oneOf("DENY", "SAMEORIGIN")},
	{"Permissions-Policy", func(s *SecurityHeaders) *string { return &s.PermissionsPolicy }, validFieldValue},
	{"Strict-Transport-Security", func(s *SecurityHeaders) *string { return &s.StrictTransportSecurity }, validHSTS},
}

// resolveSecurityHeaders takes defaults when s is zero and validates the
// result.
func resolveSecurityHeaders(s, defaults SecurityHeaders) SecurityHeaders {
	if s.Mode == "" {
		if s != (SecurityHeaders{}) {
			panic("httpregistry: security headers require a mode")
		}
		s = defaults
	}
	set := 0
	for _, f := range securityHeaderFields {
		v := *f.value(&s)
		if v == "" {
			continue
		}
		set++
		if s.Mode == SecurityHandler {
			panic("httpregistry: security mode handler takes no headers")
		}
		if !f.valid(v) {
			panic(fmt.Sprintf("httpregistry: invalid %s value %q", f.name, v))
		}
	}
	switch s.Mode {
	case SecurityFixed:
		if set == 0 {
			panic("httpregistry: security mode fixed requires a header")
		}
	case SecurityHandler:
	default:
		panic(fmt.Sprintf("httpregistry: unknown security mode %q", s.Mode))
	}
	return s
}

// apply makes h's security headers those s fixes.
func (s SecurityHeaders) apply(h http.Header) {
	if s.Mode != SecurityFixed {
		return
	}
	// A handler that wrote to the map directly may have used another case.
	for k := range h {
		if c := http.CanonicalHeaderKey(k); c != k && isSecurityHeader(c) {
			delete(h, k)
		}
	}
	for _, f := range securityHeaderFields {
		if v := *f.value(&s); v != "" {
			h[f.name] = []string{v}
		} else {
			delete(h, f.name)
		}
	}
}

// securityHeaderKeys copies the security headers in h, in whatever case
// their keys are.
func securityHeaderKeys(h http.Header) http.Header {
	saved := http.Header{}
	for k, v := range h {
		if isSecurityHeader(http.CanonicalHeaderKey(k)) {
			saved[k] = v
		}
	}
	return saved
}

// restoreSecurityHeaders makes h's security headers those saved holds.
func restoreSecurityHeaders(h, saved http.Header) {
	for k := range h {
		if isSecurityHeader(http.CanonicalHeaderKey(k)) {
			delete(h, k)
		}
	}
	for k, v := range saved {
		h[k] = v
	}
}

func isSecurityHeader(name string) bool {
	for _, f := range securityHeaderFields {
		if f.name == name {
			return true
		}
	}
	return false
}

func oneOf(values ...string) func(string) bool {
	return func(v string) bool {
		for _, ok := range values {
			if v == ok {
				return true
			}
		}
		return false
	}
}

// validFieldValue accepts visible ASCII, spaces, and tabs, with no leading
// or trailing whitespace: RFC 9110's field-value without obs-text.
func validFieldValue(v string) bool {
	if v == "" || v != strings.TrimSpace(v) {
		return false
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; c != '\t' && (c < ' ' || c > '~') {
			return false
		}
	}
	return true
}

var referrerPolicies = oneOf("no-referrer", "no-referrer-when-downgrade", "origin", "origin-when-cross-origin",
	"same-origin", "strict-origin", "strict-origin-when-cross-origin", "unsafe-url")

func validReferrerPolicy(v string) bool {
	if !validFieldValue(v) {
		return false
	}
	for p := range strings.SplitSeq(v, ",") {
		if !referrerPolicies(strings.Trim(p, " \t")) {
			return false
		}
	}
	return true
}

// validHSTS accepts RFC 6797's directive list: directive names are tokens,
// none repeated, max-age appears with a decimal value, quoted or not, and
// includeSubDomains and preload have no value.
// Other directives' values are not checked, but may not contain ";".
func validHSTS(v string) bool {
	if !validFieldValue(v) {
		return false
	}
	seen := map[string]bool{}
	for d := range strings.SplitSeq(v, ";") {
		d = strings.Trim(d, " \t")
		if d == "" {
			continue
		}
		name, value, hasValue := strings.Cut(d, "=")
		name = strings.ToLower(strings.Trim(name, " \t"))
		if !validToken(name) || seen[name] {
			return false
		}
		seen[name] = true
		if name == "max-age" {
			value = strings.Trim(value, " \t")
			if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
				value = value[1 : len(value)-1]
			}
			if !hasValue || value == "" || strings.Trim(value, "0123456789") != "" {
				return false
			}
		}
		// These take no value; a browser ignores the whole header otherwise.
		if hasValue && (name == "includesubdomains" || name == "preload") {
			return false
		}
	}
	return seen["max-age"]
}

// validToken reports whether s is an RFC 9110 token.
func validToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0) {
			return false
		}
	}
	return true
}
