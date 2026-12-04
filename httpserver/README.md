# HTTP server

`httpserver` runs an `http.Handler`, usually an `httpregistry` `Registry`'s,
with safe server timeouts and graceful shutdown. It imports no other Manifest
package. The registry owns everything per request; this package owns what
`net/http` sets per connection, and the process's lifetime.

```go
srv := httpserver.New(registry.Handler(), httpserver.Config{Addr: "127.0.0.1:8080"})
if err := srv.Run(ctx); err != nil {
    return err
}
```

`Run` serves until `ctx` is done or the process receives SIGINT or SIGTERM,
then shuts down gracefully and returns. An app with background workers that
must stop on the same signal keeps its own `signal.NotifyContext` and passes
that context: `Run` stops on whichever comes first.

## Configuration

`New(handler, Config{...})` resolves defaults onto the config, which
`Server.Config()` returns. A zero field takes its default; a timeout may be
`NoTimeout` instead. A nil handler, a missing or doubled address, and any
other negative value panic.

| Field | Default | Bounds |
| --- | --- | --- |
| `ReadHeaderTimeout` | 10s | reading the request line and headers |
| `ReadTimeout` | 60s | reading the whole request, headers and body |
| `WriteTimeout` | 60s | writing a response no registry endpoint entered |
| `IdleTimeout` | 3m | a keep-alive connection waiting for its next request |
| `MaxHeaderBytes` | 64 KiB | the request line and headers |
| `ShutdownTimeout` | 30s | the grace period for in-flight requests at shutdown |

Exactly one of `Addr` and `Listener` is required. A `Listener`, such as one
from systemd socket activation or a test's `net.Listen("tcp",
"127.0.0.1:0")`, is served as is, and `Run` closes it. TLS is not
supported: the apps run behind Caddy, which terminates it.

`ErrorLog` receives `net/http`'s own errors at warn level; nil uses
`slog.Default`. `OnShutdown` is called when shutdown begins.

### Why these defaults

The apps sit behind Caddy on the same host, so a request's headers arrive
from Caddy in one burst; Caddy forwards the body as the client sends it,
however slowly. The defaults are chosen to work with `httpregistry`'s
per-endpoint `RequestPolicy.Timeout` (default 30s), which bounds the
handler's work with a context deadline and sets the connection's write
deadline, but sets no read deadline.

- **`ReadHeaderTimeout` 10s** stops a connection that opens and never
  finishes its headers. Ten seconds is far more than a proxy on the same
  host needs.
- **`ReadTimeout` 60s** is now the only bound on a client that trickles the
  request body, since the registry's timeout does not cover reads. It is
  counted from the request's first byte, so it is longer than the registry's
  default timeout: for an ordinary request the endpoint's timeout, which
  ends the handler's work, comes first, and the read timeout only cuts off a
  body still arriving after that. A body read it cuts off fails with a
  timeout `net.Error`, which an `httpregistry` binding reports as an
  `InputError`; the registry's write deadline lets that answer reach the
  client. An endpoint that accepts long uploads declares `NoTimeout`, which
  clears the read deadline for that request, and enforces its own limit. An
  endpoint with a timeout longer than 60s that also reads a slow body needs
  a larger `ReadTimeout` too. Once the body is read, the read timeout
  passing does not cancel the request or affect the response.
- **`WriteTimeout` 60s** is set, though for routed requests it never
  applies: `net/http` sets it before the handler runs, and an `httpregistry`
  endpoint replaces it with its own write deadline (twice its timeout from
  arrival, 60s by default) once routed. It governs the responses no endpoint
  enters, such as unmatched requests, `ServeMux` redirects, and rejections
  by global stages, and any handler not served through a registry. An
  endpoint declaring `NoTimeout` clears it for event streams and long
  downloads. A non-registry handler that streams needs `NoTimeout` here.
- **`IdleTimeout` 3m** is longer than Caddy's default 2m idle timeout for
  upstream connections. If the backend closed idle connections first, Caddy
  could send a request on a connection the backend was closing and answer
  the client with a 502. Without it, `net/http` would fall back to the
  60s `ReadTimeout`.
- **`MaxHeaderBytes` 64 KiB** is far below `net/http`'s 1 MiB default and
  well above what the apps' cookies, bearer tokens, and Caddy's
  `X-Forwarded-*` headers need. A larger request gets a 431.
- **`ShutdownTimeout` 30s** equals the registry's default endpoint timeout,
  so a request that started just before shutdown can reach its own deadline
  and answer. It fits within systemd's default 90s stop timeout; a
  container runtime that waits less, such as Docker's 10s, needs a shorter
  one.

## Graceful shutdown

When `ctx` is done or a signal arrives, `Run`:

1. stops accepting connections (`http.Server.Shutdown`);
2. calls `OnShutdown`, if set, on its own goroutine;
3. closes idle connections, and waits up to `ShutdownTimeout` for in-flight requests to finish, then for
   their connections to go idle;
4. if the grace period expires, or a second SIGINT or SIGTERM arrives,
   cancels the context of every request still running and closes their
   connections.

"Second" counts every signal `Run` receives, including the one that started
the shutdown. When `ctx` started it, the next signal counts as the first,
because a `signal.NotifyContext` passed as `ctx` and `Run` each receive the
same SIGTERM, and `Run` may see `ctx` done before its own copy arrives.
That copy must not cut the drain short.

If serving fails, for example because the listener's `Accept` fails
permanently, `Run` shuts down the same way before returning. Connections
it had already accepted therefore stop serving before the caller tears
down what the handler depends on.

`Run` returns nil after a complete graceful shutdown. Otherwise it
returns every error that applies, joined:

- an error wrapping `ErrShutdownIncomplete` when it had to close
  connections, saying why: `grace period of 30s expired` or `received a
  second signal, interrupt`;
- `httpserver: serve: …` when serving failed. Only the bare
  `http.ErrServerClosed` that shutdown causes is expected. A listener whose
  `Accept` returns that sentinel, bare or wrapped, before shutdown is still
  reported;
- `httpserver: close listener: …` when closing the listener failed. Shutdown,
  a forced close, or `Serve` itself may close it, depending on timing.
  `Run` records the result of the one close, so the error is never lost
  and never mistaken for an incomplete drain.

It returns `httpserver: listen …` when it cannot listen, and `ErrRunCalled`
if called again. It does not wait for handlers whose connections it closed
to return.

A request's context carries `ctx`'s values but is not canceled when `ctx`
is: cancelling `ctx` starts the drain rather than aborting in-flight work.
It is canceled only when shutdown gives up on the request.

Shutdown does not wait for hijacked connections, such as WebSockets, and
an event stream never finishes on its own, so it holds shutdown for the
whole grace period. End both from `OnShutdown`, for example by closing a
channel the stream handlers select on.

`IgnoreSignals` stops `Run` from handling signals, leaving `ctx` as the only
way to stop it, for tests and for apps that handle signals themselves.
Signal handling is registered only while `Run` runs.
