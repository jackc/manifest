# HTTP registry

`httpregistry` is an application-independent library for registering HTTP
endpoints and inspecting the same declarations that serve requests. It is part
of Manifest and imports neither application code nor the `action` package. It can be used without an application host or action catalog.

## Reading the source

- `registry.go` owns configuration, registration, metadata compilation,
  routing, and inventory. `zone.go` holds the zone resolver and each zone's
  routes.
- `requests.go` wraps every request: request ID, panic recovery, and the
  per-request record. `response.go` is the response writer it installs, and
  `slog.go` is `SlogLog`, the ready-made record writer. `clientip.go`
  determines the client's address, `crossorigin.go` rejects cross-origin
  requests, `security.go` holds the security header policy, `timeout.go`
  sets request deadlines, and `ratelimit.go` meters requests against named
  rate limits, with `ratelimit_memory.go` as the default in-memory token
  buckets. `secretpath.go` masks secret path parameters in the record's path.
- `binding.go` defines the public binding types. `Bind` assembles the endpoint;
  `operationHandler` decodes parameters, invokes the typed operation, and writes
  its response. These are the only binding functions with generic type parameters.
- `binding_plan.go` validates declarations once during construction and resolves
  field names into an immutable `bindingPlan`. Each `inputMapping` keeps its input
  declaration beside its destination field index. The plan also describes the
  temporary JSON body struct and how to copy its fields into action parameters.
- `binding_decode.go` uses that plan for each request: decode path/query values,
  decode the body, and fill a fresh parameter struct. It neither invokes actions
  nor chooses error responses. Its body rules are shared with `DecodeJSONBody`
  and `RejectBody`, which apply them in custom handlers.

## Registration and metadata

Create a `Registry[M]` with `New(compiler, Config{…})`: an application-owned
metadata compiler, and a `Config` holding everything about the registry that is
not an endpoint. The zero `Config` is valid. `New` copies it, and invalid
configuration panics. Register an
endpoint using `Handle(Spec[M], Endpoint)`. Use `Custom(http.Handler)` for ordinary handlers and
`Bind` for typed operations. `CustomFactory(func() (http.Handler, error))` defers
custom handler construction until registration determines that the endpoint is
enabled; disabled declarations retain their description without running the
factory. A factory error panics at registration, naming the route.
`Handler()` freezes registration and returns an
`http.Handler`; there is no exposed router or alternative registration path.
Construction is single-threaded. After freezing, requests and inventory reads
may run concurrently. Treat metadata and captured configuration as immutable;
metadata is copied by value, not recursively cloned.

The compiler is mandatory and runs for every declaration, including disabled
ones. It returns named `Stage` values coupling actual wrappers with their
inspectable identities. The registry assigns no policy meaning to metadata.
A descriptive-only compiler can explicitly return no stages. Named global
stages (`Config.Stages`) are optional and also run for unmatched paths and
unsupported methods. They run inside the registry's own request handling (see
below). The first stage is outermost. There is no subrouter policy inheritance.

Invalid registrations and binding plans panic at construction, like the action
catalog's invalid definitions. Duplicate or ambiguous routes, invalid stages,
and late registration are rejected. Routes are checked against every
declaration, disabled ones included, so a conflict fails whichever conditions
are enabled. Registration snapshots the named `Condition` for both installation
and the inventory's `enabled` field. The compiler and each inventory reader get
independent copies of that condition.
Disabled declarations remain in the inventory, with their prospective stages.

Requests that match no enabled endpoint get `ServeMux`'s plain 404, or 405
with an `Allow` header, unless `Config.Unmatched` (`Unmatched{Name, Handle,
Request, Response}`) names an application handler. It receives the methods
enabled at the request's path, as `ServeMux` would list them in `Allow`: none
for an unknown path, otherwise the method is unsupported. `HEAD` is listed
wherever `GET` is, and so is a `GET` that `ServeMux` would redirect to an
endpoint. Requests for disabled endpoints are unmatched. Global stages wrap the handler;
endpoint stages do not. The inventory names it and its stages.

Routing is `net/http.ServeMux`; each endpoint becomes the pattern
`"METHOD PATH"`. Paths are a subset of `ServeMux` patterns: literal segments,
whole-segment `{name}` placeholders, and a final `{name...}` placeholder, with
no host. `{name...}` matches the rest of the path, slashes included, and may
be empty; more specific routes take precedence over it. A path ending in `/`
matches only itself, as if it ended in `{$}`, rather than serving as a
subtree. Placeholder values are decoded, so an encoded slash (`%2F`) reaches
the handler as `/` while still matching within one segment. Read them with
`PathParam`, which is `r.PathValue`.

A `GET` endpoint also serves `HEAD` with the same stages and handler.
The server discards the body. An explicit `HEAD` endpoint takes precedence.
Unclean paths such as
`/a/../b`, and the bare parent of a `{name...}` path (`/files` for
`/files/{name...}`), are redirected with 307 before any endpoint stage runs.

`MatchedPath` names the declared path of the endpoint that served a request,
so a global stage can log by route once the next handler returns; a `HEAD`
served by a `GET` endpoint names that endpoint. It is empty for unmatched
requests and redirects. Unlike `r.Pattern`, it reaches stages whose request an
inner stage replaced with `WithContext`. `RequestRecord.Route` holds the same
value.

### Paths in request logs

`SlogLog` and the default panic report use `RequestRecord.Path`. It excludes
the query string. On a matched endpoint, `Spec.SecretParams` names placeholders
whose values are credentials, such as the token in `/feeds/{id}/{token}`.
The record shows `/feeds/7/{token}` even if the endpoint returns 404. A secret
`{name...}` masks the rest of the path. If a stage rewrites the path before
routing, an endpoint with secrets reports its declared path. Unknown or
repeated secret names panic at registration, including on disabled declarations.

When routing selects no endpoint, `Config.UnmatchedPathPolicy` controls
`Path` for 404s, 405s, redirects, and responses from `Config.Unmatched`.
`Route` stays empty. The policy applies across all zones, and even disabled
declarations count toward the default.

| Policy | No declaration has secrets | Any declaration has secrets |
|---|---|---|
| `UnmatchedPathAuto` (zero value) | Escaped path | `[redacted]` |
| `UnmatchedPathLog` | Escaped path | Escaped path |
| `UnmatchedPathRedact` | `[redacted]` | `[redacted]` |

Opting into `UnmatchedPathLog` can expose credentials on a mistyped URL,
a disabled endpoint, or a request using the wrong method. If a zone resolver
or global stage ends a request **before routing**, the path is always
`[redacted]` when any declaration has secrets, even with `UnmatchedPathLog`.

### Zones

A registry normally matches a request on its method and path alone, so a path
is one endpoint. An application that serves several kinds of site from one
server, such as a staff site and its tenants' sites, can set `Config.Zone`, a
`ZoneResolver{Name, Zones, Resolve, Failed}`. The resolver names the zone of
every request, and the request then matches only that zone's endpoints. The
registry gives zones no meaning: `Resolve` might read the host, or a header a
trusted proxy sets.

- `Zones` declares every zone `Resolve` can return. Every request has exactly
  one. An application that turns some requests away declares a zone for them
  and registers the few endpoints, if any, that answer there.
- `Spec.Zones` lists the zones an endpoint answers in. It is required when
  `Config.Zone` is set and refused when it is not. There is no wildcard: an
  endpoint that answers everywhere lists every zone, so the inventory shows
  where each endpoint answers and a new zone inherits none.
- The same method and path may be a different endpoint in each zone. Duplicate
  and ambiguous routes are rejected among the declarations that share a zone,
  disabled ones included.
- An endpoint in several zones is compiled and built once, and one handler
  serves all of them. A rate limit's buckets are shared by every endpoint
  that names it, whatever the zone; a `RateLimitKey` that returns `ZoneOf(r)`
  gives each zone its own.
- An unmatched request is answered from its own zone's endpoints: a path
  that only another zone serves is not found, and `Allow`, or the unmatched
  handler's allowed methods, lists only the zone's methods.

`Resolve` returns the zone and, optionally, a request made with
`r.WithContext` to serve in the original's place, which carries values such
as the tenant it found to stages and handlers. It runs once per request,
unmatched ones included, inside the registry's request handling and before
the global stages, so they can depend on the zone. No rate limit, endpoint
timeout, or body limit applies yet: keep it cheap, cache what it looks up,
and do not read the body.

When `Resolve` returns an error, an undeclared zone, or a request that lost
the registry's context, no stage or endpoint runs. `Failed` writes the
response, or the registry writes a plain-text 500, under `Config.Response`'s
policy. The error becomes the record's `Err`, and the record has no zone or
route. A panic in `Resolve` is recovered like any other.

`ZoneOf(r)` returns the request's zone. It reads the registry's request
state, as `MatchedPath` does, so it also answers for the request that
`Config.Recovered` and `Config.TimedOut` receive, which is the request as the
registry received it, without the context values `Resolve` added. A
`Config.Log` writer reads `RequestRecord.Zone` instead: the record's
`Request` does not carry the registry's context, so `ZoneOf` returns `""`
for it.

There are no mounts. A protocol served at one URL, such as MCP's Streamable
HTTP transport, is an endpoint for each method it accepts.

## Request handling

Every request passes through the registry's own handling before the global
stages run, whatever the configuration. It:

1. assigns a request ID, available as `RequestID(ctx)` and sent on every
   response as `X-Request-Id` (`RequestIDHeader`). The ID is 128 random bits
   (`crypto/rand.Text`). `Config.RequestID`, a `RequestIDConfig`, holds the
   ID settings. With `TrustIncoming`, a request that carries exactly one
   `X-Request-Id` of 1 to 64 characters from `[A-Za-z0-9._:-]` keeps that ID.
   Enable it only behind a proxy that sets or strips the header, since
   clients otherwise choose their own IDs;
2. determines the client's address, available as `ClientIP(ctx)` (see
   [Client IP](#client-ip));
3. installs one response writer for every stage and handler, matched or not.
   It records the status and body size and holds or streams the response as
   the response policy says (see [Request and response policies](#request-and-response-policies));
4. recovers panics from the zone resolver, global stages, endpoint stages,
   handlers, and the unmatched handler;
5. resolves the request's zone, when `Config.Zone` is set (see
   [Zones](#zones));
6. sets the request's deadlines (see [Timeouts](#timeouts));
7. passes a `RequestRecord` to `Config.Log`, if set, once the request finishes.

### The record

`Config.Log` is a `*RequestLog{Name, Write}`. The registry calls
`Write(ctx, rec)` with the incoming request's context plus the registry's
request state. This applies even when a resolver or stage ends the request
before it reaches a handler. The context retains the caller's values,
deadline, and cancellation. `RequestID(ctx)` and `ClientIP(ctx)` work here.

The endpoint's deadline and values added by the zone resolver or stages
belong to derived contexts. To include a tenant or user ID in the record,
call `AddLogAttrs` where the ID becomes available. Read the resolved zone
from `rec.Zone`. The `RequestRecord` contains the following fields.

| Field | Value |
|---|---|
| `Request` | the request as the registry received it |
| `ID` | the request ID |
| `ClientIP` | the client's address, as `ClientIP(ctx)` returns it |
| `Path` | the escaped path with secrets masked, the declared path, or `[redacted]` (see [Paths in request logs](#paths-in-request-logs)) |
| `Zone` | the request's zone, as `ZoneOf` returns it; empty without `Config.Zone` or when its resolver failed |
| `Route` | the declared path of the endpoint that served it; empty when unmatched |
| `Status` | the final status sent; 200 when the handler wrote nothing; 0 when none was sent |
| `Bytes` | body bytes sent, after any compression; 0 for `HEAD` |
| `Duration` | from arrival until the record |
| `Hijacked` | whether the handler hijacked the connection |
| `Streamed` | whether the response was sent before the handler returned |
| `TimedOut` | whether the handler returned after its endpoint's timeout had passed |
| `Encoding`, `UncompressedBytes` | the `Content-Encoding` the registry applied (`gzip` or empty), and the body size before it |
| `RateLimited` | the name of the rate limit that rejected the request, or empty |
| `Panic`, `Stack` | the recovered value, and its stack for every panic except `http.ErrAbortHandler`; otherwise what `SetLogPanic` recorded |
| `Err` | the last error passed to `SetLogError(ctx, err)` |
| `Attrs` | the `slog.Attr` values passed to `AddLogAttrs(ctx, …)`, in order |

`AddLogAttrs`, `SetLogError`, and `SetLogPanic` are safe for concurrent use.
Pass the registry's request context or one derived from it. They do nothing
for unrelated contexts. Values added after the handler returns are lost.

Custom writers should log `Path`. The original `Request.URL` can contain
credentials, as can application-supplied attributes, errors, and panic values.
Reverse proxies have their own logging policies. Recording a request
doesn't read or buffer its body. Any logger can write the record.
`Attrs` uses the `slog.Attr` type from `log/slog`.

### Panics

`WriteHeader` accepts the same three-digit status codes as `net/http` (100
through 999). If a handler supplies an invalid code before choosing a final
status, `WriteHeader` panics immediately so the registry can recover and log
the error. Once a final status is chosen, later calls cannot change it.

Informational responses (1xx other than 101) do not count as sending the
final response.

- **Before the response is sent:** anything buffered is discarded, and the
  response headers are reset to those present when the registry called the
  global stages. That drops a partial body and anything a stage or handler
  set, such as a cookie from an operation that did not finish, and keeps
  `X-Request-Id`. `Config.Recovered` then writes the response; the default is
  a plain-text 500. If `Recovered` writes nothing, the status is 500. Because
  responses are buffered by default, this covers a handler that fails part-way
  through writing its body.
- **After the response was sent (streamed), or after a hijack:** the registry panics with
  `http.ErrAbortHandler` once the record is written, so `net/http` aborts the
  connection without logging again. A client never takes a truncated response
  for a complete one.
- **`http.ErrAbortHandler` itself** is recorded without a stack and passed on.

A handler or stage that recovers a panic itself, to answer it with its own
error response, reports it with `SetLogPanic(ctx, value, debug.Stack())` from
the deferred function that recovered it. The record's `Panic` and `Stack` then
hold it, so `SlogLog` writes it at `ERROR` with its stack, and the status is
whatever the application sent. A panic the registry recovers takes precedence.

Without `Config.Log`, a recovered panic, or one reported with `SetLogPanic`, is logged to `slog.Default()` at
`ERROR` with its method, `Path`, request ID and stack, where `net/http` would otherwise have
logged it. Nothing else is logged.

### SlogLog

`SlogLog(logger)` returns a `RequestLog` named `slog`
that writes one record per request:

| Attribute | Value |
|---|---|
| `msg` | `GET /items/7 => HTTP 200 (1.2ms)`, with `RequestRecord.Path` |
| `request_id` | the request ID |
| `http.request.method` | the method |
| `url.path` | `RequestRecord.Path`, including `[redacted]` when the path is withheld |
| `http.zone` | the zone, when the request has one |
| `http.route` | the route, when matched |
| `client.ip` | `RequestRecord.ClientIP`, or `RemoteAddr` when that is not an IP address |
| `user_agent.original` | the `User-Agent` header |
| `http.response.status_code` | the status |
| `http.response.body.bytes` | body bytes written |
| `event.duration` | nanoseconds |
| `http.hijacked` | `true` when hijacked |
| `http.request.timed_out` | `true` when `TimedOut` |
| `http.request.canceled` | `true` when the request's context ended before the record, and it did not time out |
| `error.message`, `error.stack_trace` | for a panic |
| `error` | from `SetLogError` |

Attributes from `AddLogAttrs` follow. The names follow the Elastic Common
Schema, as `go-chi/httplog`'s default schema does, so existing log queries keep
working. The level is `ERROR` for a 5xx status or a panic, `WARN` for another
response that timed out, `INFO` for 429, `WARN` for another 4xx status or an
`http.ErrAbortHandler` panic, and `INFO` otherwise. The logger's handler decides which levels are written, and a record
it would discard is not built.

### Client IP

`Config.ClientIP`, a `ClientIPConfig`, decides which address is the client's.
By default it is the connection's peer, the host of `RemoteAddr`. Behind a
reverse proxy the peer is the proxy, so every client would share one address:
list the proxy's networks in `TrustedProxies`, such as `127.0.0.1/32` and
`::1/128` for a Caddy on the same host.

When the peer is in a trusted network, the registry reads `X-Forwarded-For`
from the right (later header lines first), skipping trusted addresses, and
takes the first address outside them as the client. Addresses to its left
were written by the client and are ignored. An entry that is not an address,
optionally with a port, ends the search, as does the end of the header; the
client is then the last trusted address read. IPv4-mapped IPv6 addresses are
unmapped and zones dropped. An IPv4-mapped trusted prefix, such as
`::ffff:10.0.0.0/104`, is taken as the IPv4 prefix it covers, and an IPv6
prefix that covers the mapped range and more, such as `::/0`, panics.
`ClientIP(ctx)` and `RequestRecord.ClientIP` are
the zero `netip.Addr` when the peer is not an IP address, such as on a Unix
socket. Only `X-Forwarded-For` is read; `Forwarded` and `X-Real-IP` are not.
`ClientIP(ctx)` is always the full address; only `KeyClientIP` rate limits
group IPv6 clients by network (see [Rate limits](#rate-limits)).

The inventory reports the trusted networks, masked, as `client_ip`.

### Migrating from go-chi/httplog and chi's RequestID

The stages `request-id`, `response-request-id`, and `request-log-and-recovery`
are removed; `Config.Log: SlogLog(logger)` replaces them, and the registry
handles IDs and recovery itself.

- `middleware.GetReqID(ctx)` becomes `httpregistry.RequestID(ctx)`.
- `httplog.SetError` becomes `httpregistry.SetLogError`, and `httplog.SetAttrs`
  becomes `httpregistry.AddLogAttrs`.
- `LogExtraAttrs` attributes come from `AddLogAttrs` calls in the stage that
  knows them, such as the session loader. The request ID is already logged.
- `Options.Level` is gone: set the level on the logger's handler.
- Fields `go-chi/httplog` logged that are dropped: `url.full` and the query
  string in the message (they can carry secrets), `url.domain`, `url.scheme`,
  `http.version`, `http.request.headers` (`Content-Type`, `Origin`),
  `http.request.body.bytes`, `http.request.referrer`, and
  `http.response.headers`. A stage that needs one adds it with `AddLogAttrs`.
- A recovered panic now answers with `Recovered`'s body instead of an empty
  500, and a panic after the response started aborts the connection.
- `SlogOptions.ClientIP` is gone: set `Config.ClientIP.TrustedProxies`, and
  read the address anywhere with `ClientIP(ctx)`.

## Request and response policies

Each `Spec` carries a `Request RequestPolicy` and a `Response ResponsePolicy`;
so does `Unmatched`. `Config.Request` and `Config.Response` are the registry
defaults. A zero field takes the registry default, and a zero `Config` field
takes the library default. Defaults are resolved when an endpoint is
registered, so the compiler, the installed handler, and the inventory all see
the concrete values. Invalid values panic.

| Setting | Library default |
|---|---|
| `RequestPolicy.MaxBodyBytes` | 1 MiB |
| `RequestPolicy.CrossOrigin` | `CrossOriginProtect` |
| `RequestPolicy.Timeout` | 30 seconds |
| `RequestPolicy.RateLimits` | `[DefaultRateLimit]`: 1200 a minute per client IP (IPv6 per /64), bursts of 300 |
| `ResponsePolicy.Buffer` | `Buffered` |
| `ResponsePolicy.CacheControl` | `{Mode: CacheDefault, Value: "private, no-cache"}` |
| `ResponsePolicy.ETag` | `ETagContent` |
| `ResponsePolicy.Compress` | `{Mode: CompressGzip, Level: 6}` |
| `ResponsePolicy.SecurityHeaders` | `DefaultSecurityHeaders()`: fixed `nosniff`, a CSP that allows nothing, `no-referrer`, and `same-origin` resources |
| `Config.ResponseBufferBytes` | 1 MiB |

Responses a `ServeMux` 404 or 405 produces, and anything sent before routing,
take `Config.Response`.

### Request body limit

`MaxBodyBytes` is a positive byte count or `NoBodyLimit`. The registry wraps
the body in `http.MaxBytesReader` before the endpoint's stages run, so stages,
custom handlers, and bindings are all bounded; `NoBodyLimit` installs no
wrapper. Global stages run before routing and are not bounded. Reading past
the limit fails with `*http.MaxBytesError`; a handler that never reads the
body is unaffected. A binding reports that error as an `InputError`.

### Timeouts

`Timeout` is a positive `time.Duration` or `NoTimeout`. It is counted from
when the registry received the request, after `net/http` read its headers, so
global stages spend from the same budget. When the endpoint is entered, the
registry:

- gives the request's context that deadline, so database queries and
  outgoing calls made with it are canceled, and a handler that checks
  `ctx.Err()` sees `context.DeadlineExceeded`;
- sets the connection's write deadline a further `Timeout` after the
  deadline, so a buffered response written when the handler returns, and a
  handler that answers at its deadline, still reach the client, even under a
  server `WriteTimeout` no longer than the timeout, while a client that stops
  reading is cut off.

The context deadline does not interrupt a blocked body read. The server's
`ReadTimeout` or an upstream proxy bounds a slow client. A read cut off by
`ReadTimeout` fails with a timeout `net.Error`, which a binding reports as an
`InputError`. Keep the server's read timeout short enough to handle that
error and flush the response before the endpoint's write deadline.
[Manifest's HTTP server](../httpserver/README.md#choosing-custom-timeouts)
defaults to 45s for headers and body, leaving at least 15s before the
default endpoint's 60s write deadline. Raising the server's `WriteTimeout`
alone cannot extend a routed endpoint's write deadline.

The registry does not run the handler on another goroutine or answer while it
runs, as `http.TimeoutHandler` does: the handler owns the response until it
returns. If it returns after its deadline having written nothing,
`Config.TimedOut` writes the response; the default is a plain-text 503. As
for a panic, the response headers are reset first, keeping `X-Request-Id`, and
if `TimedOut` writes nothing the status is 503. A response the handler did
write stands, since its work may have finished: an error writer that should
answer a timeout differently checks for `context.DeadlineExceeded` itself.
Either way the record's `TimedOut` is set.

Nothing is set before routing, so global stages run under the server's
timeouts, if any, and an endpoint with a longer timeout than the default is
never cut short. A request no endpoint enters, such as one `ServeMux`
redirects, gets no deadlines from the registry.

`NoTimeout` sets no context deadline and clears the connection's read and
write deadlines, lifting the server's `ReadTimeout` and `WriteTimeout` for the
request. Declare it for event streams, long uploads and downloads, and
handlers that hijack the connection for long-lived use, such as WebSockets.
`net/http` clears the connection's deadlines when it is hijacked, so a handler
that needs bounded I/O afterwards sets its own on the returned `net.Conn`; the
request context's deadline still applies, which is why such an endpoint
declares `NoTimeout`.

A writer that cannot set deadlines, such as `httptest.ResponseRecorder`,
returns `http.ErrNotSupported`, and only the context's deadline applies.
`net/http` clears the write deadline when the response is finished, so it
does not reach the next request on the connection.

### Cross-origin protection

With `CrossOrigin: CrossOriginProtect`, the registry rejects a request that a
browser marks as cross-origin, using `http.CrossOriginProtection`, before the
endpoint's stages run. That stops cross-site request forgery against
endpoints that act on cookies. `GET`, `HEAD`, and `OPTIONS` are always
accepted, so they must not change state. A request is cross-origin when its
`Sec-Fetch-Site` is anything but `same-origin` or `none`, or, without that
header, when its `Origin` host differs from its `Host`. A request with
neither header, such as one from a non-browser client, is accepted, so
bearer-token and server-to-server endpoints work unchanged. Behind a reverse
proxy, the proxy must pass the original `Host`, as Caddy does by default.

`CrossOriginAllow` installs no check. Declare it only for an endpoint that
browsers on other sites must reach and that does not act on the browser's
cookies; the inventory lists every such endpoint.

`Config.CrossOrigin`, a `CrossOriginConfig`, applies to every protected
endpoint. `TrustedOrigins` lists origins, such as
`https://admin.example.com`, whose requests are accepted although
cross-origin; an invalid origin, or one with user information, panics. The
panic names the origin by its position in the list and never quotes it, so a
password in it stays out of startup logs. `Denied` writes the response to a
rejected request; the default is a plain-text 403. Either way the
rejection's reason is the request's log error. The body limit applies to
`Denied` too. Global stages run before
routing, so they see a request that is then rejected. The inventory reports
the trusted origins and whether `Denied` is `default` or `custom` as
`cross_origin`.

### Rate limits

App-level rate limits are for abuse and quotas: password guessing, signup
spam, a per-user budget on an expensive endpoint. Floods belong at the
reverse proxy. Every endpoint is metered unless it says otherwise, so an
unmetered endpoint is a visible, deliberate choice in the inventory.

`Config.RateLimit`, a `RateLimitConfig`, declares named limits once.
Endpoints select them by name in `RequestPolicy.RateLimits`, and every
endpoint naming a limit shares its buckets, so `/login` and `/signup` can
share one per-IP budget:

```go
r := httpregistry.New(compiler, httpregistry.Config{
	ClientIP: httpregistry.ClientIPConfig{TrustedProxies: caddy},
	RateLimit: httpregistry.RateLimitConfig{
		Keys: []httpregistry.RateLimitKey{
			{Name: "user", Key: func(r *http.Request) string { return userID(r.Context()) }},
		},
		Limits: []httpregistry.RateLimit{
			{Name: "auth-ip", Key: httpregistry.KeyClientIP, Limit: 30, Per: time.Minute},
			{Name: "auth-global", Key: httpregistry.KeyGlobal, Limit: 300, Per: time.Minute},
			{Name: "mcp-user", Key: "user", Limit: 60, Per: time.Minute, Burst: 10},
		},
	},
})
r.Handle(httpregistry.Spec[meta]{Method: "POST", Path: "/api/auth/login",
	Request: httpregistry.RequestPolicy{RateLimits: []string{"auth-ip", "auth-global"}}}, login)
r.Handle(httpregistry.Spec[meta]{Method: "GET", Path: "/healthz",
	Request: httpregistry.RequestPolicy{RateLimits: []string{httpregistry.NoRateLimit}}}, health)
```

A `RateLimit` is a token bucket: `Limit` requests refill each `Per`, a whole
number of seconds, and `Burst` (zero means `Limit`) is the most admitted at
once. `Name` is 1 to 64 characters from `[a-z0-9-]`. `Key` picks the bucket:

- `KeyClientIP` uses `ClientIP(ctx)`, so set `Config.ClientIP` behind a proxy.
  An IPv4 client, including an IPv4-mapped IPv6 one, is keyed by its address.
  An IPv6 client is keyed by its network, such as `2001:db8:1:2::/64`,
  because one subscriber usually holds a whole /64 and can switch addresses
  within it freely. `RateLimitConfig.ClientIPv6Prefix` sets the prefix length,
  32 to 128 (zero means 64); use 56 or 48 where ISPs delegate those;
- `KeyGlobal` gives the limit a single bucket;
- any other name is a `RateLimitKey` from `RateLimitConfig.Keys`, whose
  function returns the request's bucket, such as the signed-in user's ID.

A key that returns `""`, or `KeyClientIP` without an IP address, exempts the
request from that limit.

An empty `RateLimits` takes `Config.Request.RateLimits`, whose library
default is `DefaultRateLimit` (`"default"`): 1200 requests a minute per
client IP, with bursts of 300. Declaring a limit named `"default"` replaces
the library's, and `Config.Request.RateLimits` can name any limits.
`NoRateLimit` (`"none"`), alone, declares an endpoint unmetered, and the
inventory shows it as `["none"]`. The unmatched handler is metered like an endpoint;
without one, `ServeMux`'s 404 and 405 are not metered.
Unknown, repeated, or invalid names panic.

Limits run just before the handler, after the endpoint's stages, so a key
can read what an authentication stage put in the context. A request the
stages reject is not counted. The limits run in the order named, and the
first to reject a request answers it; limits before it have already counted
it. The registry sets `Retry-After` to the whole seconds until the bucket
admits a request, records the limit's name as `RequestRecord.RateLimited`
(`SlogLog` logs it as `http.rate_limit`), and calls
`RateLimitConfig.Rejected`; the default writes a plain-text 429, and a
`Rejected` that writes nothing sends 429.

`RateLimit.Store` holds the buckets. Nil keeps them in the process's memory,
forgetting each once it has refilled; at 100,000 refilling buckets, requests
for new buckets are rejected rather than reset an active one, with
`Retry-After` the time until the first of them refills. A store shared
by several workers, such as one in Postgres, implements `RateLimitStore`:

```go
Allow(ctx context.Context, bucket string, limit int, per time.Duration, burst int) (retryAfter time.Duration, err error)
```

It uses only standard library types, so its package need not import
`httpregistry`. `bucket` is the limit's name, then `:` and the key's value
for keys other than `KeyGlobal`. When `Allow` fails, `OnError` decides:
`FailOpen` (the default) admits the request and `FailClosed` answers 503;
either way the error, prefixed with the limit's name, is the request's log
error.

### Buffering

A `Buffered` response is held until the handler returns, then sent whole.
The registry sets `Content-Length` unless the handler set one, the status
has no body, or the response has trailers. Until the buffer is sent,
headers set after writing still apply and the registry can replace a partial
body with a complete error response if the handler panics.
The response is sent early, and the rest streamed, when the handler
flushes, when a write would take the buffer past
`Config.ResponseBufferBytes` (the buffered part is sent and that write goes
straight through, never copied), or on a 101. A hijack is refused once
anything is buffered. `io.Copy` into a buffered response goes through the
buffer, so `sendfile` is not used.

Writes fail as `net/http`'s do, while the handler can still see it:
`http.ErrBodyNotAllowed` after a status without a body, and
`http.ErrContentLength` past a `Content-Length` the handler set.

A `Streaming` response is sent as soon as the handler writes the status or
body, and keeps the wrapped writer's `ReadFrom`. Declare it for event streams,
large downloads, and handlers that manage their own flushing.

In either mode, `ReadFrom` waits for the first byte before choosing an
implicit 200. If `io.Copy` reaches EOF or a read error before writing anything,
the handler can still set headers and choose a status, such as 204 for an
empty result or 503 for a failed read.

### Trailers

Declare trailer names in the `Trailer` header before writing the status or
body. Set their values after writing the body. The registry keeps those
values out of the initial headers and drops any `Content-Length` the handler
supplied, so HTTP/1.1 can carry the trailers in a chunked response. This
applies with or without gzip and when the response is sent early.

For a buffered response sent whole, `http.TrailerPrefix` also works for
names discovered while writing the body. Once headers have been sent,
adding a prefixed field cannot change the framing of an HTTP/1.1 response.
Predeclare trailers on streams and on responses that might flush or exceed
the buffer limit.

When the whole response is buffered, the registry applies the same gzip
and `If-None-Match` rules to ETags set by either trailer mechanism. If the
handler sets both `ETag` and `http.TrailerPrefix+"ETag"`, the former wins.
On HEAD and 304 responses the registry sends the ETag in the initial headers.

### Cache-Control

`CacheControl.Mode` is applied when the response is sent, including a
recovered panic's response:

- `CacheDefault` sets `Value` when the handler set no `Cache-Control`;
- `CacheFixed` sets `Value`, replacing the handler's;
- `CacheHandler` leaves the header to the handler and takes no `Value`.

The default, `private, no-cache`, lets a browser keep a response but makes it
revalidate every time, and keeps shared caches from storing it.

### ETags and 304 Not Modified

When a buffered response is sent whole, and it is a 200 to `GET` or `HEAD`:

- `ETagContent` sets a strong ETag from a SHA-256 of the body, unless the
  handler set one. A `HEAD` whose handler wrote no body gets neither an ETag
  nor a `Content-Length`, since nothing says what the `GET` would send.
- `ETagHandler` uses only an ETag the handler set.

In both modes, an `If-None-Match` that matches the ETag turns the response into
a 304 with no body. The comparison is RFC 9110's weak one: it accepts lists
over one or more field lines and `*`, and ignores `W/`. The 304 keeps `ETag`,
`Cache-Control`, `Set-Cookie`, and other headers and drops `Content-Type`,
`Content-Length`, `Content-Encoding`, and `Last-Modified`, as `ServeContent`
does. The log record shows status 304 and no bytes.

The handler still builds the whole response for a content ETag. A handler
that knows a resource's version can set its own ETag and check
`If-None-Match` before doing the work. The registry skips ETag generation
and conditional checks for streaming responses, responses sent early, other
statuses, and other methods. For a write, the application must check any
preconditions before performing the operation.

### Compression

`Compress` is a `Compression{Mode, Level}`. With `Mode: CompressGzip`, a
buffered response sent whole is gzipped when:

- the client accepts gzip: `Accept-Encoding` names `gzip` or `x-gzip`, or
  `*` without naming gzip, with a q-value above zero;
- the body is at least 1 KiB;
- its type is compressible: `text/*`, `+json`, `+xml`, and JSON, XML,
  JavaScript, and WebAssembly. A response with no `Content-Type` gets the
  type `net/http` would sniff from the uncompressed body;
- it has no `Content-Encoding` already, and it is not a 204, 304, 206, or
  `Content-Range` response.

The registry then sets `Content-Encoding` and the compressed
`Content-Length` and drops `Accept-Ranges`. Every response of a buffered
endpoint with `CompressGzip`, compressed or not and sent early or not, gets
`Vary: Accept-Encoding` unless `Vary` already lists it or is `*`.

Whenever the registry selects gzip, it changes a strong ETag to a weak one
with a `-gzip` suffix (`"abc"` becomes `W/"abc-gzip"`). This applies to every
method and status, including handler-supplied tags in `ETagHandler` mode.
The suffix distinguishes the two encodings. The tag is weak because the
compressed bytes depend on the gzip level and Go release. An existing weak
ETag stays unchanged.

For a 200 response to `GET` or `HEAD`, the registry checks `If-None-Match`
against the selected representation's ETag before compressing. A match
returns 304 and skips compression. For responses with [trailers](#trailers),
the registry omits `Content-Length` even when it knows the compressed size.

If a write returns a strong ETag for a created or updated resource and the
body is a separate receipt, set `Compress.Mode` to `CompressOff` on that
endpoint. This keeps the resource's ETag intact for a later `If-Match`
request. For example, a 201 response can carry the newly created resource's
ETag as described in [RFC 9110 §8.8](https://www.rfc-editor.org/rfc/rfc9110.html#section-8.8).

`Level` is the gzip level, from `gzip.BestSpeed` (1) to
`gzip.BestCompression` (9); zero means 6, `gzip.DefaultCompression`'s level.
Like `CacheControl`, a `Compression` is taken whole: a zero `Mode` takes the
registry's, and a `Level` without a `Mode` panics. An endpoint's value
therefore means the same whatever the registry declares. Writers are pooled
per level.

`CompressOff` never compresses and takes no level. Declare it on an endpoint whose response
carries a secret next to text an attacker controls (BREACH). Streaming
endpoints and responses sent early are never compressed. Clients built on
Go's `http.Client` ask for gzip and decompress it themselves;
`httptest.NewRequest` sends no `Accept-Encoding`, so tests built on it see
uncompressed responses.

### Security headers

`SecurityHeaders` sets browser security headers on every response the
registry sends: buffered or streamed, an informational response such as
103 Early Hints (a browser may start its preloads before the final response
arrives), a 304, a recovered panic's response, a
cross-origin rejection, and the unmatched handler's, `ServeMux`'s 404, 405, and
redirects (which take `Config.Response`). A hijacked connection that writes
its own response gets none. Each header is a field, so the inventory shows
every endpoint's effective headers by name:

| Field | Header | Accepted values |
|---|---|---|
| `ContentTypeOptions` | `X-Content-Type-Options` | `nosniff` |
| `ContentSecurityPolicy` | `Content-Security-Policy` | any header value |
| `ReferrerPolicy` | `Referrer-Policy` | policy tokens separated by commas, with optional spaces or tabs around each comma |
| `CrossOriginResourcePolicy` | `Cross-Origin-Resource-Policy` | `same-origin`, `same-site`, `cross-origin` |
| `CrossOriginOpenerPolicy` | `Cross-Origin-Opener-Policy` | `same-origin`, `same-origin-allow-popups`, `noopener-allow-popups`, `unsafe-none` |
| `FrameOptions` | `X-Frame-Options` | `DENY`, `SAMEORIGIN` |
| `PermissionsPolicy` | `Permissions-Policy` | any header value |
| `StrictTransportSecurity` | `Strict-Transport-Security` | `;`-separated directives, none repeated, with `max-age` a decimal number of seconds, quoted or not, and no value on `includeSubDomains` or `preload` |

"Any header value" is visible ASCII, spaces, and tabs, without leading or
trailing whitespace. An invalid value panics, quoting it.

There is no mode in which the registry fills in only the headers the handler
left unset, so the inventory always says who decides each endpoint's
headers:

- `SecurityFixed` makes the response's security headers exactly the
  declared ones when it is sent: each non-empty field replaces the handler's
  value, and a security header whose field is empty is removed, in any
  case. The inventory therefore lists every security header the endpoint
  sends. At least one field must be set.
- `SecurityHandler` leaves all of them to the handler and takes no fields.

An HTML page, such as an OAuth consent page, declares its own fixed set with
the page's `Content-Security-Policy` rather than setting the header in the
handler.

Like `Compression`, a `SecurityHeaders` is taken whole: a zero `Mode` takes
the registry's, and fields without a `Mode` panic. An endpoint that declares
one states its complete set. Start from `DefaultSecurityHeaders()` to change
one header of the library's:

```go
s := httpregistry.DefaultSecurityHeaders()
s.ContentSecurityPolicy = "default-src 'self'; frame-ancestors 'none'; form-action 'self'"
s.FrameOptions = "DENY"
```

The library default suits an API: `X-Content-Type-Options: nosniff`,
`Content-Security-Policy: default-src 'none'; frame-ancestors 'none'` (a
response a browser renders may load nothing and cannot be framed),
`Referrer-Policy: no-referrer`, and `Cross-Origin-Resource-Policy:
same-origin` (no other site may embed it). `Strict-Transport-Security` is
off, since the TLS-terminating proxy is the place for it. Chrome's PDF
viewer still shows an inline PDF under this CSP.

These headers cover only what the registry serves. An SPA's HTML and assets
served by Caddy, or any other proxy, need their headers in that proxy's
configuration.

## Typed bindings

`Bind(operation, dependencies, Binding{...})` accepts a structural operation
interface with `Name`, `Description`, and `Call(context.Context, D, P) (R, error)`.
The operation must invoke its normal action pipeline. Actions defined in an
`action.Catalog` satisfy that interface directly, finding their dispatcher
through `D`; an application-owned wrapper can also satisfy it while supplying
its dispatcher. The library neither bypasses the operation nor serializes
parameters through dynamic JSON invocation.

A binding declares:

- Each path, query, or JSON-body source and its exported parameter field:
  top-level, or promoted from an embedded struct.
- Fields intentionally left at zero via `Zero`; every field must be accounted for.
- JSON decoding policy and unused-query/body behavior. The body limit belongs
  to the endpoint's `Spec`, not the binding.
- Success status, an optional named result encoder, and an
  application-supplied named error writer.

`FieldInputs[P](source)` derives inputs for every field of `P` from one
source, named as `encoding/json` names them (the tag's name, else the Go
field name), and returns `-`-tagged fields as `Zero`. It suits operations
that take one flat parameter document, such as an action catalog served one
route per action. The derived inputs are ordinary declarations: `Bind`
validates them and the inventory lists them.

Options adjust the derived declarations, in a fixed order whatever order they
are given in. `ZeroFields(fields...)` moves the named Go fields from the inputs
to `Zero`, after the `-`-tagged fields and in the order named, so the route
refuses them as unknown although its operation accepts them from other callers.
`FieldsFromPath(path)` then takes the fields named by the route's placeholders,
`{name}` or a final `{name...}`, from the path; a placeholder matches an input
name, not a Go field name. Pass the same path to `Spec`. Invalid options panic
at construction: a zero field that is not a derived input (including a
`-`-tagged one), an invalid path, a placeholder that names no remaining input,
or more than one path.

Path/query mappings support strings, booleans, integers, and floats, types
implementing `encoding.TextUnmarshaler` (such as `uuid.UUID` and `time.Time`),
optional pointers, and query lists. A type's own `UnmarshalText` takes
precedence over conversion by kind. Repeated scalar query values fail even when
equal. Missing optional query values leave the field at zero; `Required`
distinguishes missing values from present empty strings. Other conversion uses
Go's `strconv` functions. Path values come from the router and are not decoded a
second time. Defaults and arbitrary field conversion functions are not supported
yet.

Parameter structs cannot have custom JSON unmarshalling. Promoted fields of
embedded structs are mapped like top-level fields and must be accounted for.
Binding construction rejects embedded pointers, non-struct embeddings, and
embedded types with custom JSON unmarshalling even when the embedding is
shadowed or ambiguous. Fields Go cannot promote are left at zero.
Body names use ASCII letters, digits, underscores, dots, and hyphens (except
`-` alone). Body fields retain their own JSON types and codecs; arbitrary custom field
codecs are not analyzed. Multiple assignments to one parameter field, duplicate
source names, unsupported types, and missing path placeholders fail construction.
There is no path/body merging or precedence mechanism.

`StrictJSON` uses `encoding/json/v2` and requires one object, case-sensitive
field names, no unknown fields, no duplicate object keys (including nested
objects), valid Unicode, and no trailing value. A body-supplied path ID is
therefore rejected. Top-level `null` is rejected; omitted or null body fields
retain JSON v2's normal decoding behavior and operation validation still applies.
`NoJSON` reads no body unless unexpected-body rejection is requested.

`StrictJSON` reads the complete body, including trailing whitespace, under the
endpoint's body limit before invocation. No content-type
requirement is introduced. Unknown query parameters and unexpected read-route
bodies are ignored by default.

Decode failures arrive at the error writer as `InputError`, preserving wrapped
errors such as `http.MaxBytesError`. Operation errors pass through unchanged.
Successful results are encoded completely with `encoding/json/v2`, or the
binding's named `Encoder` when one is set (for example, to keep an existing
API's `encoding/json` response shapes), and the configured 2xx status;
204/205 and projections are not supported. Encoding happens before committing
headers. The registry treats the encoder's bytes as read-only, so an encoder
can return shared immutable data. Login cookies, response filtering, OAuth
forms, streams, and protocol errors belong in custom handlers.

## Custom handler bodies

A custom handler that decodes its own parameters can accept exactly what a
binding would. `DecodeJSONBody(w, r, dst, maxBytes, options...)` applies
`StrictJSON`'s rules with the same code a binding uses: it reads the complete
body under a positive `maxBytes` (zero adds no limit beyond the endpoint's own,
which the registry has already applied; a negative limit panics), requires one
JSON object, and decodes with `encoding/json/v2` and `RejectUnknownMembers`. Extra `json.Options` follow the strict defaults and so
can relax them, as a protocol whose documents may carry extension members
needs with `json.RejectUnknownMembers(false)`; the body must still be an
object. `RejectBody(r)` refuses any request body, as `RejectUnexpectedBody`
does for a binding, for a handler that takes none. Both return `nil` or an
`*InputError`, which wraps `http.MaxBytesError` past the limit, so one error
writer can serve bindings and custom handlers alike. A custom handler is still
described only as custom: the inventory does not see which rules it applies.

## Evidence and boundaries

`Inventory()` returns a versioned snapshot sorted by path, method, and zones.
Each entry
contains full metadata, its `zones` when the registry has them, activation, effective ordered stages, target kind,
executable binding details where available, explicit inspection gaps, and its
resolved `request` and `response` policies. When an unmatched handler is set,
`unmatched` gives its name, stages, and policies. When a zone resolver is
set, `zone` gives its name, its zones in declared order, and whether `failed`
is `default` or `custom`. At the top level,
`default_request`, `default_response`, and `response_buffer_bytes` report the
resolved defaults. `request_log` names `Config.Log` (absent when there is
none). `unmatched_path_policy` gives the resolved policy (`log` or `redact`).
`recovered` and `timed_out` are `default` or `custom`, `request_id` reports
`Config.RequestID`, `client_ip` reports `Config.ClientIP`'s trusted proxies,
and `cross_origin` reports `Config.CrossOrigin`'s trusted origins and whether
`denied` is `default` or `custom`. A request policy's `timeout` is a string,
such as `"30s"`, or `"none"` for `NoTimeout`; `RequestPolicy` decodes it
back. `rate_limit` lists every limit endpoints may name, `DefaultRateLimit`
included, with its key, limit, `per_seconds`, burst, `on_error`, and `store`
(`memory` or `custom`); the names of `RateLimitConfig.Keys`; whether
`rejected` is `default` or `custom`, and `client_ipv6_prefix`, the prefix length
by which `KeyClientIP` groups IPv6 clients. An endpoint lists its
`secret_params` when it has any. The schema version is 13.

The registry establishes installed dispatch and wrapper construction. A binding
establishes parameter mapping and its direct operation handle. Wrapper names,
error-policy names, and metadata are not proofs that arbitrary application code
implements their stated semantics. Behavioral tests supply that evidence.
Custom handlers do not claim a complete internal call graph. No direct
binding does **not** mean a request cannot invoke actions through middleware,
custom code, or a protocol server.

This inventory does not establish deployment/reverse-proxy exposure, inspect
transitive action calls, or supply source declaration locations.
Application-specific source inventories remain separate; a binding's
namespace/action pair can be joined to them by tooling. No runtime action
function inspection is needed.

The tests cover metadata enforcement before decoding, text-decoded values,
embedded fields, derived inputs and their zero and path options, custom
handler body decoding against a binding's, custom encoders, ordering, routing
and route conflicts, `ServeMux` path behavior, trailing placeholders, matched paths, unmatched requests,
independent instances, frozen registration, strict versus legacy decoding, conflicting mappings, size
limits, typed invocation, and snapshot isolation. Request handling tests cover
request IDs and trusted incoming IDs, record contents, `SlogLog`'s attributes
and levels, panics before and after the response starts, in global stages,
after a hijack, and without a log, custom recovery responses, the response
writer's optional interfaces, and the request configuration in the inventory.
Zone tests cover one path served by a different endpoint in each zone,
`Allow` and the unmatched handler's methods per zone, conflicts within and
across zones, zone declarations, the resolver's order, context values,
failures, and panic, endpoints built once for several zones, a rate limit
keyed by zone, and zones in the record, `SlogLog`, and the inventory.
Response tests cover buffering, discarding a partial body on a panic, sending
early on a flush or a full buffer, streaming endpoints and `ReadFrom`, hijacks
after buffering, each `Cache-Control` mode, content and handler ETags,
`If-None-Match` lists and the 304 response, the responses that get no ETag,
gzip with its headers and ETag forms, trailers, write errors, large writes,
`HEAD` byte counts, `Accept-Encoding` parsing, the types
and responses that are not compressed, `Vary`, and policy resolution and
validation. An architecture check rejects imports of other
Manifest packages that have no approved exception.
