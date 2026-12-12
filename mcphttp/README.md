# MCP over HTTP

`mcphttp` guards an MCP Streamable HTTP endpoint as an OAuth protected resource.
It imports neither application code nor other Manifest packages. It is neither
an authorization server nor a token format: the application verifies tokens,
and owns the identity they carry.

## Bearer middleware

`RequireBearer(Bearer{...})` returns a `func(http.Handler) http.Handler`. It is
not an `httpregistry.Stage`, so an application wraps it in one, naming what it
installs:

```go
guard := mcphttp.RequireBearer(mcphttp.Bearer{
    Origin:              canonicalURL,
    ResourceMetadataURL: canonicalURL + "/.well-known/oauth-protected-resource",
    Scope:               "mcp",
    Verify:              verify,
})
stage := httpregistry.Stage{Name: "mcp-origin-and-bearer", Wrap: guard}
```

This package does not count requests. Meter the endpoint with an
`httpregistry` rate limit: registry limits run after the endpoint's stages,
so a `RateLimitKey` can read the identity `Verify` put in the context, and no
header or token rotation resets the allowance:

```go
httpregistry.RateLimitConfig{
    Keys:   []httpregistry.RateLimitKey{{Name: "user", Key: func(r *http.Request) string { return userID(r.Context()) }}},
    Limits: []httpregistry.RateLimit{{Name: "mcp-user", Key: "user", Limit: 60, Per: time.Minute, Burst: 10}},
}
// POST /mcp declares Request: httpregistry.RequestPolicy{RateLimits: []string{"mcp-user"}}.
```

Each request passes these checks in order; the first failure answers it:

1. **Origin.** A request with an `Origin` header must send exactly one, equal
   to `Origin`; otherwise it receives 403 with the plain-text body
   `invalid origin`. Every method is checked, before credentials. Clients
   other than browsers may omit the header.
2. **Credentials** (RFC 6750). The `Authorization` header must hold a scheme
   matching `Bearer` case-insensitively, one space, and a token, which is
   trimmed of surrounding whitespace before `Verify` sees it. Without one,
   the response is 401 with `WWW-Authenticate: Bearer
   resource_metadata="…", scope="…"` (scope only when set) and the body
   `{"error":"unauthorized"}`, naming no error code, since the client
   presented no token. An empty token, or a `Verify` error, adds
   `error="invalid_token"` and `error_description` to the challenge, and the
   description to the body. An error matching `ErrInsufficientScope` instead
   receives 403 with `insufficient_scope` as both codes.
3. **Options.** `NoStore` adds `no-store` to authenticated responses when the
   endpoint sends its headers. It preserves the SDK's `no-cache` and
   `no-transform` directives for both JSON responses and event streams.
   It does not apply to refusals. The request body limit is the endpoint's own
   (`httpregistry.RequestPolicy.MaxBodyBytes`), applied before this
   middleware runs.

The endpoint then runs with the context `Verify` returned. JSON bodies are
encoded with `encoding/json/v2` and end with a newline; invalid UTF-8 in an
error description is replaced rather than refused. `Verify` returning neither
a context nor an error is a wiring bug: the request receives 500 with
`{"error":"internal error"}`, and the endpoint does not run.

`Verify`'s error message is sent to the client verbatim, in the header and the
body, so it must be safe to disclose. An application logs unexpected failures
and returns a generic invalid-token error instead. To mark a valid token that
lacks the scope, return `InsufficientScope(err)`, which keeps `err`'s message,
or any error wrapping `ErrInsufficientScope`.

`RequireBearer` panics at construction if any of these requirements are unmet.

- `Origin` must be a lowercase `http` or `https` origin with a hostname. Omit
  credentials, paths, trailing slashes, queries, fragments, and the scheme's
  default port (80 for HTTP, 443 for HTTPS). Write other ports as decimal
  numbers from 1 through 65535 without leading zeros, as in
  `https://example.com:8443`.
- `ResourceMetadataURL` must be an absolute `http` or `https` URL.
- `Verify` must be non-nil.

`InsufficientScope(nil)` also panics.

## Handler options

`StreamableHTTPOptions()` returns new SDK handler options: stateless, JSON
responses, request cancellation propagated to handlers, and the SDK's
localhost DNS-rebinding protection disabled. That protection refuses requests
arriving on a loopback address with another `Host`, which is how a trusted
reverse proxy forwards public requests. Use these options only behind such a
proxy, whose host routing defends against DNS rebinding, and behind
`RequireBearer`, whose Origin check refuses cross-origin browser requests.
Adjust the returned value for tools that stream progress notifications, and
declare the endpoint `httpregistry.Streaming` with a `Timeout` long enough
for the stream, or `httpregistry.NoTimeout`.

## Evidence and boundaries

The HTTP inventory sees the application's stage name, not this
configuration; the name should state what the stage enforces. This package does
not discover or validate client metadata, issue or introspect tokens, serve
the protected resource metadata, or count requests. An
OAuth authorization server package can supply `Verify` without either package
importing the other.

The tests cover the Origin check across methods, each challenge and its
escaping, the scope error marker, the verified context, the nil-context wiring
bug, the `NoStore` option and its absence, every construction panic, and both
JSON and streaming responses behind a loopback proxy with the SDK's server.
An architecture check rejects imports of other Manifest packages that have
no approved exception.
