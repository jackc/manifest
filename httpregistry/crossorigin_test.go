package httpregistry_test

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/manifest/httpregistry"
	"github.com/stretchr/testify/require"
)

func crossOriginRequest(method, path string, header map[string]string) *http.Request {
	req := httptest.NewRequest(method, "https://app.example"+path, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	return req
}

func TestCrossOriginProtection(t *testing.T) {
	var rec httpregistry.RequestRecord
	r := httpregistry.New(compiler, httpregistry.Config{
		Log: &httpregistry.RequestLog{Name: "capture", Write: func(_ context.Context, r httpregistry.RequestRecord) { rec = r }},
	})
	called := 0
	ok := httpregistry.Custom(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		_, _ = io.WriteString(w, "ok")
	}))
	// Not public: the test-auth stage answers 401 without Authorization, so
	// a 403 shows the check ran before the endpoint's stages.
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/items"}, ok)
	r.Handle(httpregistry.Spec[metadata]{Method: "GET", Path: "/items"}, ok)
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/webhook", Metadata: metadata{Public: true}, Request: httpregistry.RequestPolicy{CrossOrigin: httpregistry.CrossOriginAllow}}, ok)
	h := r.Handler()

	for _, tc := range []struct {
		name   string
		method string
		path   string
		header map[string]string
		want   int
	}{
		{"cross-site POST", "POST", "/items", map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		{"same-site POST", "POST", "/items", map[string]string{"Sec-Fetch-Site": "same-site"}, 403},
		{"foreign Origin without Sec-Fetch-Site", "POST", "/items", map[string]string{"Origin": "https://evil.example"}, 403},
		{"same-origin POST", "POST", "/items", map[string]string{"Sec-Fetch-Site": "same-origin"}, 401},
		{"matching Origin", "POST", "/items", map[string]string{"Origin": "https://app.example"}, 401},
		{"non-browser POST", "POST", "/items", nil, 401},
		{"cross-site GET", "GET", "/items", map[string]string{"Sec-Fetch-Site": "cross-site"}, 401},
		{"endpoint that allows cross-origin", "POST", "/webhook", map[string]string{"Sec-Fetch-Site": "cross-site"}, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := called
			w := serve(h, crossOriginRequest(tc.method, tc.path, tc.header))
			require.Equal(t, tc.want, w.Code)
			require.NotEmpty(t, w.Header().Get(httpregistry.RequestIDHeader))
			if tc.want == 403 {
				require.Equal(t, "Forbidden\n", w.Body.String())
				require.Equal(t, before, called)
				require.Error(t, rec.Err, "the rejection's reason is the log error")
				require.Equal(t, tc.path, rec.Route)
			} else {
				require.NoError(t, rec.Err)
			}
		})
	}
}

func TestCrossOriginConfig(t *testing.T) {
	r := httpregistry.New(compiler, httpregistry.Config{
		CrossOrigin: httpregistry.CrossOriginConfig{
			TrustedOrigins: []string{"https://admin.example"},
			Denied: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(403)
				_, _ = io.WriteString(w, `{"error":"cross_origin"}`)
			},
		},
		Unmatched: &httpregistry.Unmatched{Name: "json-404", Handle: func(w http.ResponseWriter, _ *http.Request, _ []string) {
			w.WriteHeader(404)
		}},
	})
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/items", Metadata: metadata{Public: true}}, httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	h := r.Handler()

	w := serve(h, crossOriginRequest("POST", "/items", map[string]string{"Sec-Fetch-Site": "cross-site"}))
	require.Equal(t, 403, w.Code)
	require.Equal(t, `{"error":"cross_origin"}`, w.Body.String())

	w = serve(h, crossOriginRequest("POST", "/items", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://admin.example"}))
	require.Equal(t, 200, w.Code, "a trusted origin is accepted")

	w = serve(h, crossOriginRequest("POST", "/missing", map[string]string{"Sec-Fetch-Site": "cross-site"}))
	require.Equal(t, 403, w.Code, "the unmatched handler is protected too")

	data, err := json.Marshal(r.Inventory())
	require.NoError(t, err)
	require.Contains(t, string(data), `"cross_origin":{"trusted_origins":["https://admin.example"],"denied":"custom"}`)

	require.Panics(t, func() {
		httpregistry.New(compiler, httpregistry.Config{CrossOrigin: httpregistry.CrossOriginConfig{TrustedOrigins: []string{"https://admin.example/path"}}})
	})
	// A rejected origin is named by position, never quoted, so a password
	// in it, well-formed or not, never reaches the panic message.
	for o, reason := range map[string]string{
		"https://user@admin.example":             "has user information",
		"https://user:secret@admin.example":      "has user information",
		"https://user:secret@admin.example/path": "has user information",
		"https://user:secret@@admin.example":     "has user information",
		"//user:secret@admin.example":            "has no scheme",
		"https://user:secret":                    "is not a valid URL", // the password parses as a port
		"https://user:secret@admin.example:bad":  "is not a valid URL",
		"https://user:secret@ad min.example":     "is not a valid URL",
		"https://user:secret@admin.example\x7f":  "is not a valid URL",
		"user:secret@admin.example":              "has no host", // opaque
		"https:user:secret@admin.example":        "has no host", // opaque
		"admin.example":                          "has no scheme",
		"https://":                               "has no host",
		"https://admin.example/":                 "has a path, query, or fragment",
		"https://admin.example?":                 "has a path, query, or fragment",
		"https://admin.example?x=secret":         "has a path, query, or fragment",
		"https://admin.example#secret":           "has a path, query, or fragment",
	} {
		require.PanicsWithValue(t, "httpregistry: CrossOrigin.TrustedOrigins[1] "+reason, func() {
			httpregistry.New(compiler, httpregistry.Config{CrossOrigin: httpregistry.CrossOriginConfig{TrustedOrigins: []string{"https://ok.example", o}}})
		}, o)
	}
}

func TestCrossOriginDeniedIsBodyLimited(t *testing.T) {
	r := httpregistry.New(compiler, httpregistry.Config{CrossOrigin: httpregistry.CrossOriginConfig{
		Denied: func(w http.ResponseWriter, req *http.Request) {
			if _, err := io.ReadAll(req.Body); err != nil {
				w.WriteHeader(413)
				return
			}
			w.WriteHeader(403)
		},
	}})
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/", Metadata: metadata{Public: true}, Request: httpregistry.RequestPolicy{MaxBodyBytes: 4}}, httpregistry.Custom(http.NotFoundHandler()))
	h := r.Handler()
	for body, want := range map[string]int{"1234": 403, "12345": 413} {
		req := httptest.NewRequest("POST", "/", strings.NewReader(body))
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		require.Equal(t, want, serve(h, req).Code, body)
	}
}

func TestCrossOriginDefaults(t *testing.T) {
	r := httpregistry.New(compiler, httpregistry.Config{Request: httpregistry.RequestPolicy{CrossOrigin: httpregistry.CrossOriginAllow}})
	ok := httpregistry.Custom(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/open", Metadata: metadata{Public: true}}, ok)
	r.Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/closed", Metadata: metadata{Public: true}, Request: httpregistry.RequestPolicy{CrossOrigin: httpregistry.CrossOriginProtect}}, ok)
	h := r.Handler()
	crossSite := map[string]string{"Sec-Fetch-Site": "cross-site"}
	require.Equal(t, 200, serve(h, crossOriginRequest("POST", "/open", crossSite)).Code)
	require.Equal(t, 403, serve(h, crossOriginRequest("POST", "/closed", crossSite)).Code)

	inv := r.Inventory()
	require.Equal(t, httpregistry.CrossOriginAllow, inv.DefaultRequest.CrossOrigin)
	require.Equal(t, httpregistry.CrossOriginProtect, inv.Endpoints[0].Request.CrossOrigin)
	require.Equal(t, httpregistry.CrossOriginAllow, inv.Endpoints[1].Request.CrossOrigin)
	require.Equal(t, httpregistry.CrossOriginProtect, httpregistry.New(compiler, httpregistry.Config{}).Inventory().DefaultRequest.CrossOrigin)

	const msg = `httpregistry: unknown cross-origin mode "maybe"`
	bad := httpregistry.RequestPolicy{CrossOrigin: "maybe"}
	require.PanicsWithValue(t, msg, func() { httpregistry.New(compiler, httpregistry.Config{Request: bad}) })
	require.PanicsWithValue(t, msg, func() {
		httpregistry.New(compiler, httpregistry.Config{}).Handle(httpregistry.Spec[metadata]{Method: "POST", Path: "/", Request: bad}, ok)
	})
}
