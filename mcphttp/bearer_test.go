package mcphttp_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/manifest/mcphttp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

const (
	origin   = "https://example.com"
	metadata = "https://example.com/.well-known/oauth-protected-resource"
	scoped   = `Bearer resource_metadata="https://example.com/.well-known/oauth-protected-resource", scope="mcp"`
)

type userKey struct{}

var errBadToken = errors.New("invalid or expired access token")

// verify accepts "good" as a user of that name, and "narrow"
// as a valid token lacking the scope.
func verify(ctx context.Context, token string) (context.Context, error) {
	switch token {
	case "good":
		return context.WithValue(ctx, userKey{}, token), nil
	case "narrow":
		return nil, mcphttp.InsufficientScope(errors.New("access token requires the mcp scope"))
	}
	return nil, errBadToken
}

func config() mcphttp.Bearer {
	return mcphttp.Bearer{Origin: origin, ResourceMetadataURL: metadata, Scope: "mcp", Verify: verify}
}

// echoUser reports the verified user and the request body it could read.
var echoUser = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		panic(err)
	}
	fmt.Fprintf(w, "%s:%s", r.Context().Value(userKey{}), body)
})

func serve(h http.Handler, method, authorization string, headers http.Header, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/mcp", strings.NewReader(body))
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	for name, values := range headers {
		r.Header[name] = values
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestOriginIsCheckedBeforeCredentials(t *testing.T) {
	h := mcphttp.RequireBearer(config())(echoUser)
	for _, tc := range []struct {
		name    string
		origins []string
		pass    bool
	}{
		{"absent", nil, true},
		{"configured", []string{origin}, true},
		{"other", []string{"https://evil.example"}, false},
		{"explicit default port", []string{origin + ":443"}, false},
		{"trailing slash", []string{origin + "/"}, false},
		{"other case", []string{"https://Example.com"}, false},
		{"empty", []string{""}, false},
		{"repeated", []string{origin, origin}, false},
	} {
		for _, method := range []string{"GET", "POST", "DELETE", "OPTIONS"} {
			t.Run(tc.name+" "+method, func(t *testing.T) {
				for _, authorization := range []string{"Bearer good", ""} {
					w := serve(h, method, authorization, http.Header{"Origin": tc.origins}, "")
					switch {
					case !tc.pass:
						require.Equal(t, http.StatusForbidden, w.Code)
						require.Equal(t, "invalid origin\n", w.Body.String())
						require.Equal(t, "text/plain; charset=utf-8", w.Header().Get("Content-Type"))
						require.Empty(t, w.Header().Get("WWW-Authenticate"))
					case authorization == "":
						require.Equal(t, http.StatusUnauthorized, w.Code)
					default:
						require.Equal(t, http.StatusOK, w.Code)
					}
				}
			})
		}
	}
}

func TestChallenges(t *testing.T) {
	h := mcphttp.RequireBearer(config())(echoUser)
	for _, tc := range []struct {
		name, authorization string
		status              int
		challenge, body     string
	}{
		{"no credentials", "", 401, scoped, `{"error":"unauthorized"}`},
		{"other scheme", "Basic Z29vZA==", 401, scoped, `{"error":"unauthorized"}`},
		{"scheme without token", "Bearer", 401, scoped, `{"error":"unauthorized"}`},
		{"tab separator", "Bearer\tgood", 401, scoped, `{"error":"unauthorized"}`},
		{"empty token", "Bearer   ", 401,
			scoped + `, error="invalid_token", error_description="missing bearer token"`,
			`{"error":"unauthorized","error_description":"missing bearer token"}`},
		{"invalid token", "Bearer bad", 401,
			scoped + `, error="invalid_token", error_description="invalid or expired access token"`,
			`{"error":"unauthorized","error_description":"invalid or expired access token"}`},
		{"insufficient scope", "Bearer narrow", 403,
			scoped + `, error="insufficient_scope", error_description="access token requires the mcp scope"`,
			`{"error":"insufficient_scope","error_description":"access token requires the mcp scope"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := serve(h, "POST", tc.authorization, nil, "{}")
			require.Equal(t, tc.status, w.Code)
			require.Equal(t, tc.challenge, w.Header().Get("WWW-Authenticate"))
			require.Equal(t, "application/json", w.Header().Get("Content-Type"))
			require.Equal(t, tc.body+"\n", w.Body.String())
			require.Empty(t, w.Header().Get("Cache-Control"))
		})
	}
}

func TestChallengeDescriptions(t *testing.T) {
	var got []string
	cfg := config()
	cfg.Scope = ""
	cfg.Verify = func(_ context.Context, token string) (context.Context, error) {
		got = append(got, token)
		switch token {
		case "wrapped":
			return nil, fmt.Errorf("token lacks %q: %w", "mcp", mcphttp.ErrInsufficientScope)
		case "quoted":
			return nil, errors.New("bad \"token\"\r\nX-Injected: 1 <&>")
		}
		return nil, errors.New("bad \xff")
	}
	h := mcphttp.RequireBearer(cfg)(echoUser)

	w := serve(h, "GET", "", nil, "")
	require.Equal(t, `Bearer resource_metadata="https://example.com/.well-known/oauth-protected-resource"`, w.Header().Get("WWW-Authenticate"))

	// Verify receives the token after the scheme, scheme case ignored,
	// without surrounding whitespace.
	w = serve(h, "GET", "bEaReR   wrapped \t", nil, "")
	require.Equal(t, http.StatusForbidden, w.Code)
	require.Equal(t, `Bearer resource_metadata="https://example.com/.well-known/oauth-protected-resource", error="insufficient_scope", error_description="token lacks \"mcp\": insufficient scope"`, w.Header().Get("WWW-Authenticate"))
	require.Equal(t, `{"error":"insufficient_scope","error_description":"token lacks \"mcp\": insufficient scope"}`+"\n", w.Body.String())

	// Descriptions are quoted in the header and escaped in the body.
	w = serve(h, "GET", "Bearer quoted", nil, "")
	require.Equal(t, http.StatusUnauthorized, w.Code)
	require.Equal(t, `Bearer resource_metadata="https://example.com/.well-known/oauth-protected-resource", error="invalid_token", error_description="bad \"token\"\r\nX-Injected: 1 <&>"`, w.Header().Get("WWW-Authenticate"))
	require.Empty(t, w.Header().Get("X-Injected"))
	require.Equal(t, `{"error":"unauthorized","error_description":"bad \"token\"\r\nX-Injected: 1 <&>"}`+"\n", w.Body.String())

	w = serve(h, "GET", "Bearer invalid-utf8", nil, "")
	require.Equal(t, http.StatusUnauthorized, w.Code)
	require.Equal(t, `{"error":"unauthorized","error_description":"bad �"}`+"\n", w.Body.String())

	require.Equal(t, []string{"wrapped", "quoted", "invalid-utf8"}, got)
}

func TestInsufficientScopeKeepsTheError(t *testing.T) {
	cause := errors.New("access token requires the mcp scope")
	err := mcphttp.InsufficientScope(cause)
	require.Equal(t, cause.Error(), err.Error())
	require.ErrorIs(t, err, mcphttp.ErrInsufficientScope)
	require.ErrorIs(t, err, cause)
	require.NotErrorIs(t, cause, mcphttp.ErrInsufficientScope)
	require.PanicsWithValue(t, "mcphttp: nil insufficient scope error", func() { mcphttp.InsufficientScope(nil) })
}

func TestVerifiedContextReachesTheEndpoint(t *testing.T) {
	type requestKey struct{}
	cfg := config()
	cfg.Verify = func(ctx context.Context, token string) (context.Context, error) {
		// Verify runs with the request's context.
		require.Equal(t, "request", ctx.Value(requestKey{}))
		return context.WithValue(ctx, userKey{}, token), nil
	}
	h := mcphttp.RequireBearer(cfg)(echoUser)
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader("body"))
	r = r.WithContext(context.WithValue(r.Context(), requestKey{}, "request"))
	r.Header.Set("Authorization", "Bearer alice")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "alice:body", w.Body.String())
}

func TestNilVerifiedContextIsAnInternalError(t *testing.T) {
	cfg := config()
	cfg.Verify = func(context.Context, string) (context.Context, error) { return nil, nil }
	called := false
	h := mcphttp.RequireBearer(cfg)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	w := serve(h, "POST", "Bearer good", nil, "")
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.Equal(t, `{"error":"internal error"}`+"\n", w.Body.String())
	require.False(t, called)
}

func TestOptionalNoStore(t *testing.T) {
	plain := mcphttp.RequireBearer(config())(echoUser)
	cfg := config()
	cfg.NoStore = true
	guarded := mcphttp.RequireBearer(cfg)(echoUser)

	w := serve(plain, "POST", "Bearer good", nil, "body")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "good:body", w.Body.String())
	require.Empty(t, w.Header().Get("Cache-Control"))

	w = serve(guarded, "POST", "Bearer good", nil, "body")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))

	// Refusals precede the option.
	for _, w := range []*httptest.ResponseRecorder{
		serve(guarded, "POST", "", nil, ""),
		serve(guarded, "POST", "Bearer bad", nil, ""),
		serve(guarded, "POST", "Bearer good", http.Header{"Origin": {"https://evil.example"}}, ""),
	} {
		require.NotEqual(t, http.StatusOK, w.Code)
		require.Empty(t, w.Header().Get("Cache-Control"))
	}
}

func TestNoStoreAtResponseCommit(t *testing.T) {
	cfg := config()
	cfg.NoStore = true
	for _, name := range []string{"explicit status", "implicit status", "flush", "controller flush", "empty response"} {
		t.Run(name, func(t *testing.T) {
			status := http.StatusOK
			h := mcphttp.RequireBearer(cfg)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Cache-Control", "private")
				w.Header().Add("Cache-Control", "no-transform")
				switch name {
				case "explicit status":
					status = http.StatusAccepted
					w.WriteHeader(status)
				case "implicit status":
					_, _ = w.Write([]byte("body"))
				case "flush":
					w.(http.Flusher).Flush()
				case "controller flush":
					require.NoError(t, http.NewResponseController(w).Flush())
				}
			}))
			w := serve(h, "POST", "Bearer good", nil, "")
			res := w.Result()
			require.Equal(t, status, res.StatusCode)
			require.Equal(t, "private, no-transform, no-store", res.Header.Get("Cache-Control"))
			require.Equal(t, name == "flush" || name == "controller flush", w.Flushed)
		})
	}
}

func TestNoStorePreservesDirectives(t *testing.T) {
	cfg := config()
	cfg.NoStore = true
	for _, tc := range []struct{ set, want string }{
		{"", "no-store"},
		{"No-Store, private", "No-Store, private"},
		{"private, no-store", "private, no-store"},
		{`private="X, no-store, Y"`, `private="X, no-store, Y", no-store`},
		{`example="\", no-store, Y"`, `example="\", no-store, Y", no-store`},
	} {
		h := mcphttp.RequireBearer(cfg)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Cache-Control", tc.set)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("body"))
		}))
		w := serve(h, "POST", "Bearer good", nil, "")
		require.Equal(t, tc.want, w.Result().Header.Get("Cache-Control"))
	}
}

type duplexWriter struct{ http.ResponseWriter }

func (duplexWriter) EnableFullDuplex() error { return nil }

func TestNoStoreResponseController(t *testing.T) {
	cfg := config()
	cfg.NoStore = true
	h := mcphttp.RequireBearer(cfg)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, canFlush := w.(http.Flusher)
		require.False(t, canFlush)
		rc := http.NewResponseController(w)
		require.NoError(t, rc.EnableFullDuplex())
		require.ErrorIs(t, rc.Flush(), http.ErrNotSupported)
		// A failed flush leaves the final headers open for changes.
		w.Header().Set("Cache-Control", "private")
		w.WriteHeader(http.StatusNoContent)
	}))
	r := httptest.NewRequest("POST", "/mcp", nil)
	r.Header.Set("Authorization", "Bearer good")
	w := httptest.NewRecorder()
	h.ServeHTTP(duplexWriter{w}, r)
	require.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
}

func TestInvalidConfigurationPanics(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modify func(*mcphttp.Bearer)
		panic  string
	}{
		{"no origin", func(b *mcphttp.Bearer) { b.Origin = "" }, "origin"},
		{"origin with slash", func(b *mcphttp.Bearer) { b.Origin = origin + "/" }, "origin"},
		{"origin with path", func(b *mcphttp.Bearer) { b.Origin = origin + "/mcp" }, "origin"},
		{"origin with query", func(b *mcphttp.Bearer) { b.Origin = origin + "?x" }, "origin"},
		{"origin with fragment", func(b *mcphttp.Bearer) { b.Origin = origin + "#x" }, "origin"},
		{"origin with credentials", func(b *mcphttp.Bearer) { b.Origin = "https://user@example.com" }, "origin"},
		{"origin with uppercase scheme", func(b *mcphttp.Bearer) { b.Origin = "HTTPS://example.com" }, "origin"},
		{"origin with uppercase host", func(b *mcphttp.Bearer) { b.Origin = "https://Example.com" }, "origin"},
		{"origin with port but no hostname", func(b *mcphttp.Bearer) { b.Origin = "https://:8443" }, "origin"},
		{"origin with default https port", func(b *mcphttp.Bearer) { b.Origin = origin + ":443" }, "origin"},
		{"origin with default http port", func(b *mcphttp.Bearer) { b.Origin = "http://example.com:80" }, "origin"},
		{"origin with empty port", func(b *mcphttp.Bearer) { b.Origin = origin + ":" }, "origin"},
		{"origin with port zero", func(b *mcphttp.Bearer) { b.Origin = origin + ":0" }, "origin"},
		{"origin with padded https port", func(b *mcphttp.Bearer) { b.Origin = origin + ":0443" }, "origin"},
		{"origin with padded http port", func(b *mcphttp.Bearer) { b.Origin = "http://example.com:080" }, "origin"},
		{"origin with padded nondefault port", func(b *mcphttp.Bearer) { b.Origin = "https://[::1]:08443" }, "origin"},
		{"origin with port out of range", func(b *mcphttp.Bearer) { b.Origin = origin + ":65536" }, "origin"},
		{"origin with other scheme", func(b *mcphttp.Bearer) { b.Origin = "ftp://example.com" }, "origin"},
		{"relative origin", func(b *mcphttp.Bearer) { b.Origin = "example.com" }, "origin"},
		{"no metadata URL", func(b *mcphttp.Bearer) { b.ResourceMetadataURL = "" }, "resource metadata"},
		{"relative metadata URL", func(b *mcphttp.Bearer) { b.ResourceMetadataURL = "/.well-known/oauth-protected-resource" }, "resource metadata"},
		{"metadata URL with other scheme", func(b *mcphttp.Bearer) { b.ResourceMetadataURL = "ftp://example.com/x" }, "resource metadata"},
		{"unparsable metadata URL", func(b *mcphttp.Bearer) { b.ResourceMetadataURL = "https://example.com/%zz" }, "resource metadata"},
		{"no Verify", func(b *mcphttp.Bearer) { b.Verify = nil }, "mcphttp: Verify is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config()
			tc.modify(&cfg)
			defer func() {
				p := recover()
				require.NotNil(t, p)
				require.Contains(t, p, tc.panic)
			}()
			mcphttp.RequireBearer(cfg)
		})
	}
}

func TestValidOrigins(t *testing.T) {
	for _, valid := range []string{
		"http://localhost:8080", "http://127.0.0.1:3000", "http://[::1]:3000", "https://[::1]",
		"https://example.com:8443", "http://example.com:443", "https://example.com:80",
		"https://example.com:1", "https://example.com:65535",
	} {
		t.Run(valid, func(t *testing.T) {
			cfg := config()
			cfg.Origin = valid
			h := mcphttp.RequireBearer(cfg)(echoUser)
			w := serve(h, "POST", "Bearer good", http.Header{"Origin": {valid}}, "")
			require.Equal(t, http.StatusOK, w.Code)
		})
	}
}

func TestStreamableHTTPOptions(t *testing.T) {
	opts := mcphttp.StreamableHTTPOptions()
	require.Equal(t, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, PropagateRequestCancellation: true, DisableLocalhostProtection: true}, opts)
	opts.JSONResponse = false
	require.True(t, mcphttp.StreamableHTTPOptions().JSONResponse, "each call returns its own options")
}

// Behind a proxy that connects over loopback with the public Host header, the
// guarded SDK handler serves tools.
func TestGuardedHandlerServesBehindALoopbackProxy(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "whoami"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, struct {
		User string `json:"user"`
	}, error) {
		return nil, struct {
			User string `json:"user"`
		}{ctx.Value(userKey{}).(string)}, nil
	})
	guarded := func(opts *mcp.StreamableHTTPOptions, noStore bool) http.Handler {
		cfg := config()
		cfg.NoStore = noStore
		return mcphttp.RequireBearer(cfg)(
			mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, opts))
	}
	call := func(h http.Handler) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami","arguments":{}}}`))
		r.Host = "example.com"
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}))
		r.Header.Set("Authorization", "Bearer good")
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("Mcp-Protocol-Version", "2025-06-18")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	w := call(guarded(mcphttp.StreamableHTTPOptions(), false))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "application/json", w.Header().Get("Content-Type"))
	require.Contains(t, w.Body.String(), `"structuredContent":{"user":"good"}`)
	require.Equal(t, "no-cache, no-transform", w.Result().Header.Get("Cache-Control"))

	// The SDK sets its own cache directives after bearer verification.
	for _, jsonResponse := range []bool{true, false} {
		opts := mcphttp.StreamableHTTPOptions()
		opts.JSONResponse = jsonResponse
		w := call(guarded(opts, true))
		res := w.Result()
		require.Equal(t, http.StatusOK, res.StatusCode, w.Body.String())
		require.Equal(t, "no-cache, no-transform, no-store", res.Header.Get("Cache-Control"))
		require.Contains(t, w.Body.String(), `"structuredContent":{"user":"good"}`)
		if !jsonResponse {
			require.Equal(t, "text/event-stream", res.Header.Get("Content-Type"))
			require.True(t, w.Flushed)
		}
	}

	// The SDK's own protection would refuse the proxied request.
	opts := mcphttp.StreamableHTTPOptions()
	opts.DisableLocalhostProtection = false
	require.Equal(t, http.StatusForbidden, call(guarded(opts, false)).Code)
}
