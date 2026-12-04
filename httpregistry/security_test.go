package httpregistry_test

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"testing"

	"github.com/jackc/manifest/httpregistry"
	"github.com/stretchr/testify/require"
)

var apiHeaders = map[string]string{
	"X-Content-Type-Options":       "nosniff",
	"Content-Security-Policy":      "default-src 'none'; frame-ancestors 'none'",
	"Referrer-Policy":              "no-referrer",
	"Cross-Origin-Resource-Policy": "same-origin",
}

var securityNames = []string{
	"X-Content-Type-Options", "Content-Security-Policy", "Referrer-Policy", "Cross-Origin-Resource-Policy",
	"Cross-Origin-Opener-Policy", "X-Frame-Options", "Permissions-Policy", "Strict-Transport-Security",
}

// securityHeaders returns the security headers h carries, each by its only
// value.
func securityHeaders(t *testing.T, h http.Header) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, name := range securityNames {
		if v := h.Values(name); len(v) > 0 {
			require.Len(t, v, 1, name)
			got[name] = v[0]
		}
	}
	return got
}

func TestSecurityHeadersModes(t *testing.T) {
	ok := func(rw http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(rw, "hello") }
	w := serve(registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, ok), httptest.NewRequest("GET", "/", nil))
	require.Equal(t, apiHeaders, securityHeaders(t, w.Header()))

	sets := func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Security-Policy", "default-src 'self'")
		rw.Header().Set("X-Frame-Options", "DENY")
		rw.Header()["referrer-policy"] = []string{"unsafe-url"}
	}
	// Fixed: the response carries exactly the declared headers, whatever
	// the handler set and in whatever case.
	w = serve(registryWith(httpregistry.Config{}, httpregistry.ResponsePolicy{}, sets), httptest.NewRequest("GET", "/", nil))
	require.Equal(t, apiHeaders, securityHeaders(t, w.Header()))
	require.NotContains(t, w.Header(), "referrer-policy")

	// Handler: the registry adds and removes nothing.
	handler := httpregistry.ResponsePolicy{SecurityHeaders: httpregistry.SecurityHeaders{Mode: httpregistry.SecurityHandler}}
	w = serve(registryWith(httpregistry.Config{}, handler, sets), httptest.NewRequest("GET", "/", nil))
	require.Equal(t, map[string]string{
		"Content-Security-Policy": "default-src 'self'",
		"X-Frame-Options":         "DENY",
	}, securityHeaders(t, w.Header()))
	require.Equal(t, []string{"unsafe-url"}, w.Header()["referrer-policy"])
}

func TestSecurityHeadersPolicy(t *testing.T) {
	silent := func(http.ResponseWriter, *http.Request) {}
	all := httpregistry.SecurityHeaders{
		Mode:                      httpregistry.SecurityFixed,
		ContentTypeOptions:        "nosniff",
		ContentSecurityPolicy:     "default-src 'self'",
		ReferrerPolicy:            "no-referrer, strict-origin-when-cross-origin",
		CrossOriginResourcePolicy: "same-site",
		CrossOriginOpenerPolicy:   "same-origin",
		FrameOptions:              "SAMEORIGIN",
		PermissionsPolicy:         "camera=(), microphone=()",
		StrictTransportSecurity:   "max-age=63072000; includeSubDomains",
	}
	only := httpregistry.SecurityHeaders{Mode: httpregistry.SecurityFixed, ContentTypeOptions: "nosniff"}
	off := httpregistry.SecurityHeaders{Mode: httpregistry.SecurityHandler}
	for _, tc := range []struct {
		name     string
		registry httpregistry.SecurityHeaders
		endpoint httpregistry.SecurityHeaders
		want     map[string]string
	}{
		{"library default", httpregistry.SecurityHeaders{}, httpregistry.SecurityHeaders{}, apiHeaders},
		{"every header", httpregistry.SecurityHeaders{}, all, map[string]string{
			"X-Content-Type-Options":       "nosniff",
			"Content-Security-Policy":      "default-src 'self'",
			"Referrer-Policy":              "no-referrer, strict-origin-when-cross-origin",
			"Cross-Origin-Resource-Policy": "same-site",
			"Cross-Origin-Opener-Policy":   "same-origin",
			"X-Frame-Options":              "SAMEORIGIN",
			"Permissions-Policy":           "camera=(), microphone=()",
			"Strict-Transport-Security":    "max-age=63072000; includeSubDomains",
		}},
		{"endpoint taken whole", httpregistry.SecurityHeaders{}, only, map[string]string{"X-Content-Type-Options": "nosniff"}},
		{"registry inherited", only, httpregistry.SecurityHeaders{}, map[string]string{"X-Content-Type-Options": "nosniff"}},
		{"endpoint handler", httpregistry.SecurityHeaders{}, off, map[string]string{}},
		{"registry handler", off, httpregistry.SecurityHeaders{}, map[string]string{}},
		{"endpoint fixed where registry handler", off, only, map[string]string{"X-Content-Type-Options": "nosniff"}},
	} {
		cfg := httpregistry.Config{Response: httpregistry.ResponsePolicy{SecurityHeaders: tc.registry}}
		h := registryWith(cfg, httpregistry.ResponsePolicy{SecurityHeaders: tc.endpoint}, silent)
		w := serve(h, httptest.NewRequest("GET", "/", nil))
		require.Equal(t, tc.want, securityHeaders(t, w.Header()), tc.name)
	}
}

func TestSecurityHeadersEveryResponse(t *testing.T) {
	r := httpregistry.New(compiler, httpregistry.Config{})
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/etag", Metadata: metadata{Public: true}}, httpregistry.Custom(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("ETag", `"v1"`)
		_, _ = io.WriteString(rw, "hello")
	})))
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/panics", Metadata: metadata{Public: true}}, httpregistry.Custom(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		// Replaced, as it would be without the panic.
		rw.Header().Set("Content-Security-Policy", "default-src *")
		panic("boom")
	})))
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/streams", Metadata: metadata{Public: true}, Response: httpregistry.ResponsePolicy{Buffer: httpregistry.Streaming}}, httpregistry.Custom(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(rw, "a")
		rw.(http.Flusher).Flush()
	})))
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/protected", Metadata: metadata{Public: true}}, httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/files/{name...}", Metadata: metadata{Public: true}}, httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	h := r.Handler()

	notModified := httptest.NewRequest("GET", "/etag", nil)
	notModified.Header.Set("If-None-Match", `"v1"`)
	crossSite := httptest.NewRequest("POST", "/protected", nil)
	crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	for _, tc := range []struct {
		name string
		req  *http.Request
		code int
	}{
		{"304", notModified, 304},
		{"recovered panic", httptest.NewRequest("GET", "/panics", nil), 500},
		{"streamed", httptest.NewRequest("GET", "/streams", nil), 200},
		{"cross-origin rejection", crossSite, 403},
		{"ServeMux 404", httptest.NewRequest("GET", "/missing", nil), 404},
		{"ServeMux 405", httptest.NewRequest("DELETE", "/protected", nil), 405},
		{"ServeMux redirect", httptest.NewRequest("GET", "/files", nil), 307},
	} {
		w := serve(h, tc.req)
		require.Equal(t, tc.code, w.Code, tc.name)
		require.Equal(t, apiHeaders, securityHeaders(t, w.Header()), tc.name)
	}
}

func TestSecurityHeadersUnmatched(t *testing.T) {
	only := httpregistry.SecurityHeaders{Mode: httpregistry.SecurityFixed, ContentTypeOptions: "nosniff"}
	r := httpregistry.New(compiler, httpregistry.Config{Unmatched: &httpregistry.Unmatched{
		Name:     "not-found",
		Handle:   func(w http.ResponseWriter, r *http.Request, allowed []string) { http.NotFound(w, r) },
		Response: httpregistry.ResponsePolicy{SecurityHeaders: only},
	}})
	w := serve(r.Handler(), httptest.NewRequest("GET", "/missing", nil))
	require.Equal(t, map[string]string{"X-Content-Type-Options": "nosniff"}, securityHeaders(t, w.Header()))
	require.Equal(t, only, r.Inventory().Unmatched.Response.SecurityHeaders)
}

func TestSecurityHeadersInventory(t *testing.T) {
	r := httpregistry.New(compiler, httpregistry.Config{})
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/handler", Metadata: metadata{Public: true}, Response: httpregistry.ResponsePolicy{
		SecurityHeaders: httpregistry.SecurityHeaders{Mode: httpregistry.SecurityHandler},
	}}, httpregistry.Custom(http.NotFoundHandler()))
	inv := r.Inventory()
	require.Equal(t, httpregistry.DefaultSecurityHeaders(), inv.DefaultResponse.SecurityHeaders)
	data, err := json.Marshal(inv)
	require.NoError(t, err)
	require.Contains(t, string(data), `"security_headers":{"mode":"fixed","x_content_type_options":"nosniff",`+
		`"content_security_policy":"default-src 'none'; frame-ancestors 'none'","referrer_policy":"no-referrer",`+
		`"cross_origin_resource_policy":"same-origin"}`)
	require.Contains(t, string(data), `"security_headers":{"mode":"handler"}`)

	// DefaultSecurityHeaders returns a copy.
	s := httpregistry.DefaultSecurityHeaders()
	s.FrameOptions = "DENY"
	require.Empty(t, httpregistry.DefaultSecurityHeaders().FrameOptions)
}

func TestSecurityHeadersValidation(t *testing.T) {
	on := func(s httpregistry.SecurityHeaders) httpregistry.SecurityHeaders {
		s.Mode = httpregistry.SecurityFixed
		return s
	}
	for s, msg := range map[httpregistry.SecurityHeaders]string{
		{ContentTypeOptions: "nosniff"}:                                                                "httpregistry: security headers require a mode",
		{Mode: "sometimes", ContentTypeOptions: "nosniff"}:                                             `httpregistry: unknown security mode "sometimes"`,
		{Mode: httpregistry.SecurityFixed}:                                                             "httpregistry: security mode fixed requires a header",
		{Mode: httpregistry.SecurityHandler, FrameOptions: "DENY"}:                                     "httpregistry: security mode handler takes no headers",
		on(httpregistry.SecurityHeaders{ContentTypeOptions: "sniff"}):                                  `httpregistry: invalid X-Content-Type-Options value "sniff"`,
		on(httpregistry.SecurityHeaders{ContentSecurityPolicy: "default-src\r\nX: y"}):                 `httpregistry: invalid Content-Security-Policy value "default-src\r\nX: y"`,
		on(httpregistry.SecurityHeaders{ContentSecurityPolicy: " default-src 'none'"}):                 `httpregistry: invalid Content-Security-Policy value " default-src 'none'"`,
		on(httpregistry.SecurityHeaders{ReferrerPolicy: "never"}):                                      `httpregistry: invalid Referrer-Policy value "never"`,
		on(httpregistry.SecurityHeaders{ReferrerPolicy: "no-referrer,"}):                               `httpregistry: invalid Referrer-Policy value "no-referrer,"`,
		on(httpregistry.SecurityHeaders{CrossOriginResourcePolicy: "same"}):                            `httpregistry: invalid Cross-Origin-Resource-Policy value "same"`,
		on(httpregistry.SecurityHeaders{CrossOriginOpenerPolicy: "none"}):                              `httpregistry: invalid Cross-Origin-Opener-Policy value "none"`,
		on(httpregistry.SecurityHeaders{FrameOptions: "deny"}):                                         `httpregistry: invalid X-Frame-Options value "deny"`,
		on(httpregistry.SecurityHeaders{PermissionsPolicy: "camera=()\x00"}):                           `httpregistry: invalid Permissions-Policy value "camera=()\x00"`,
		on(httpregistry.SecurityHeaders{StrictTransportSecurity: "includeSubDomains"}):                 `httpregistry: invalid Strict-Transport-Security value "includeSubDomains"`,
		on(httpregistry.SecurityHeaders{ReferrerPolicy: "no-referrer,\nsame-origin"}):                  `httpregistry: invalid Referrer-Policy value "no-referrer,\nsame-origin"`,
		on(httpregistry.SecurityHeaders{ReferrerPolicy: "no-referrer,\u00a0origin"}):                   `httpregistry: invalid Referrer-Policy value "no-referrer,\u00a0origin"`,
		on(httpregistry.SecurityHeaders{StrictTransportSecurity: "max-age=1year"}):                     `httpregistry: invalid Strict-Transport-Security value "max-age=1year"`,
		on(httpregistry.SecurityHeaders{StrictTransportSecurity: "max-age"}):                           `httpregistry: invalid Strict-Transport-Security value "max-age"`,
		on(httpregistry.SecurityHeaders{StrictTransportSecurity: "max-age="}):                          `httpregistry: invalid Strict-Transport-Security value "max-age="`,
		on(httpregistry.SecurityHeaders{StrictTransportSecurity: `max-age="`}):                         `httpregistry: invalid Strict-Transport-Security value "max-age=\""`,
		on(httpregistry.SecurityHeaders{StrictTransportSecurity: "max-age=-1"}):                        `httpregistry: invalid Strict-Transport-Security value "max-age=-1"`,
		on(httpregistry.SecurityHeaders{StrictTransportSecurity: "max-age=1; Max-Age=2"}):              `httpregistry: invalid Strict-Transport-Security value "max-age=1; Max-Age=2"`,
		on(httpregistry.SecurityHeaders{StrictTransportSecurity: "max-age=1; preload; preload"}):       `httpregistry: invalid Strict-Transport-Security value "max-age=1; preload; preload"`,
		on(httpregistry.SecurityHeaders{StrictTransportSecurity: "max-age=1; includeSubDomains=true"}): `httpregistry: invalid Strict-Transport-Security value "max-age=1; includeSubDomains=true"`,
		on(httpregistry.SecurityHeaders{StrictTransportSecurity: "max-age=1; includeSubDomains="}):     `httpregistry: invalid Strict-Transport-Security value "max-age=1; includeSubDomains="`,
		on(httpregistry.SecurityHeaders{StrictTransportSecurity: "max-age=1; preload=1"}):              `httpregistry: invalid Strict-Transport-Security value "max-age=1; preload=1"`,
		on(httpregistry.SecurityHeaders{StrictTransportSecurity: "max-age=1; pre load"}):               `httpregistry: invalid Strict-Transport-Security value "max-age=1; pre load"`,
	} {
		policy := httpregistry.ResponsePolicy{SecurityHeaders: s}
		require.PanicsWithValue(t, msg, func() {
			httpregistry.New(compiler, httpregistry.Config{}).Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/", Metadata: metadata{Public: true}, Response: policy}, httpregistry.Custom(http.NotFoundHandler()))
		})
		require.PanicsWithValue(t, msg, func() { httpregistry.New(compiler, httpregistry.Config{Response: policy}) })
	}
}

func TestSecurityHeadersValidValues(t *testing.T) {
	for _, s := range []httpregistry.SecurityHeaders{
		{StrictTransportSecurity: "max-age=0"},
		{StrictTransportSecurity: `max-age="31536000"`},
		{StrictTransportSecurity: "includeSubDomains;\tMAX-AGE = 63072000 ; preload;"},
		{ReferrerPolicy: "no-referrer,\tstrict-origin-when-cross-origin"},
	} {
		s.Mode = httpregistry.SecurityFixed
		require.NotPanics(t, func() {
			httpregistry.New(compiler, httpregistry.Config{Response: httpregistry.ResponsePolicy{SecurityHeaders: s}})
		}, "%+v", s)
	}
}

func TestSecurityHeadersEarlyHints(t *testing.T) {
	r := httpregistry.New(compiler, httpregistry.Config{})
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/", Metadata: metadata{Public: true}}, httpregistry.Custom(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Security-Policy", "default-src *")
		rw.Header().Set("Link", "</app.js>; rel=preload; as=script")
		rw.WriteHeader(http.StatusEarlyHints)
		_, _ = io.WriteString(rw, "done")
	})))
	srv := httptest.NewServer(r.Handler())
	defer srv.Close()

	var hints []http.Header
	trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
		if code == http.StatusEarlyHints {
			hints = append(hints, http.Header(h))
		}
		return nil
	}}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), "GET", srv.URL, nil)
	require.NoError(t, err)
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, 200, resp.StatusCode)
	require.Len(t, hints, 1)
	require.Equal(t, apiHeaders, securityHeaders(t, hints[0]))
	require.Equal(t, "</app.js>; rel=preload; as=script", hints[0].Get("Link"))
	require.Equal(t, apiHeaders, securityHeaders(t, resp.Header))
}

// A 103 sent before routing gets the registry's policy, but the final
// response is sent under the endpoint's.
func TestSecurityHeadersEarlyHintsBeforeRouting(t *testing.T) {
	hints := httpregistry.Stage{Name: "hints", Wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("X-Frame-Options", "SAMEORIGIN")
			rw.Header()["referrer-policy"] = []string{"unsafe-url"}
			rw.Header().Set("Link", "</app.js>; rel=preload; as=script")
			rw.WriteHeader(http.StatusEarlyHints)
			next.ServeHTTP(rw, r)
		})
	}}
	r := httpregistry.New(compiler, httpregistry.Config{Stages: []httpregistry.Stage{hints}})
	handler := httpregistry.ResponsePolicy{SecurityHeaders: httpregistry.SecurityHeaders{Mode: httpregistry.SecurityHandler}}
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/", Metadata: metadata{Public: true}, Response: handler}, httpregistry.Custom(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(rw, "done")
	})))
	srv := httptest.NewServer(r.Handler())
	defer srv.Close()

	var early []http.Header
	trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
		early = append(early, http.Header(h))
		return nil
	}}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), "GET", srv.URL, nil)
	require.NoError(t, err)
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Len(t, early, 1)
	require.Equal(t, apiHeaders, securityHeaders(t, early[0]))
	require.Equal(t, map[string]string{"X-Frame-Options": "SAMEORIGIN", "Referrer-Policy": "unsafe-url"}, securityHeaders(t, resp.Header))
}
