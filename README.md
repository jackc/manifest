# Manifest

Manifest provides Go building blocks for legible, verifiable backend applications.
Its declarations drive execution and expose application structure for inspection.
Applications own their dependencies, metadata, and policy semantics.

## Packages

- `github.com/jackc/manifest/action`: typed action catalogs, middleware dispatch,
  parameter validation, dynamic JSON invocation, and a versioned inventory of
  each catalog's names, descriptions, and metadata. Registries and dispatchers
  are explicit instances; dependencies are supplied per invocation. A
  `Catalog` finds each call's dispatcher through its dependencies, so its
  actions bind to the HTTP and MCP registries without an application wrapper.
- `github.com/jackc/manifest/httpregistry`: HTTP routing, optionally within
  application-resolved zones, metadata compilation,
  per-endpoint request body limits, timeouts, cross-origin protection, and
  named rate limits, client IPs behind trusted proxies, response buffering, Cache-Control, ETags, gzip, security headers, request IDs, panic recovery, per-request
  log records, typed operation bindings, and inventories
  derived from the same declarations that serve requests. Its security
  headers cover only responses the registry serves: an SPA whose HTML Caddy
  serves needs those headers in the Caddy config. See the [HTTP registry contract](httpregistry/README.md).
- `github.com/jackc/manifest/mcpregistry`: explicit MCP tool registration, typed
  and raw operation bindings, context policies, and an inventory of those same
  declarations. See the [MCP registry contract](mcpregistry/README.md).
- `github.com/jackc/manifest/mcphttp`: bearer-token middleware and SDK handler
  options for an MCP Streamable HTTP endpoint. The middleware checks the
  origin, calls the application's token verifier, and issues RFC 6750 challenges.
  For per-user POST limits, configure an `httpregistry` rate-limit key that reads
  the verified identity and attach a named limit to POST. See the
  [MCP over HTTP contract](mcphttp/README.md).
- `github.com/jackc/manifest/httpserver`: runs a handler, usually a
  registry's, with server timeouts and header limits chosen to fit the
  registry's per-endpoint timeouts, and graceful shutdown on SIGINT, SIGTERM,
  or context cancellation within a grace period. See the
  [HTTP server contract](httpserver/README.md).

The packages are independent by default. HTTP and MCP bindings accept
structural operation interfaces, so applications can adapt their action
pipeline without coupling either registry to a particular catalog or
application host. Where one package needs a value another provides, it takes
a callback, and the application connects the two.

Independence is a default, not an absolute. A package may import another
Manifest package when its developer approves it because the alternative would
make the interface or architecture worse. Each package's architecture test
calls `internal/archtest.CheckImports`, which rejects any Manifest import not
listed as an exception. Each exception records its reason, and an unused one
fails the test, so the list stays accurate. No package has one today.

Inspectable declarations establish wiring and parameter mappings. Behavioral
tests provide evidence that application handlers and policies implement their
stated semantics; inventory metadata alone does not prove those semantics.

## Action parameters

The action's parameter type `P` must be a struct. Use `struct{}` for an action
with no parameters. Both `Registry.Define` and `Catalog.Define` panic for any
other type, including a pointer to a struct. Fields inside the struct and
the action's result may still be pointers.

Manifest checks `*P` for a `Validate() error` method inside middleware.
Both value and pointer receivers work. Use a pointer receiver to normalize
fields before the handler runs. For example, `func (p *Params) Validate() error`
can trim `p.Name`. On success the handler receives the normalized value.
A validation error skips the handler.

Middleware can normalize fields in place through `inv.Params.(*Params)` before
calling `next`. It must forward the same action and parameter pointer. If
middleware replaces either, `next` returns an error before later middleware,
validation, or the handler runs.

`Call` validates a shallow copy of the caller's parameters. Assigning to
`p.Name` leaves the caller's field unchanged, while edits to shared maps or
slice elements can be visible to the caller. `InvokeJSON` validates the
decoded parameters. Direct `Invoke` validates the supplied `*P` in place.
Use `NewParams()` to allocate it. If the pointer is nil or the supplied value
has the wrong type, `Invoke` returns an error before middleware runs.

## Requirements and installation

Go 1.27.2 or later is required. Manifest uses generic methods and
`encoding/json/v2`.

```sh
go get github.com/jackc/manifest
```

## Development

```sh
go test -race ./...
go vet ./...
```

Manifest was extracted from [Logger4Life](https://github.com/jackc/logger4life).
The initial API is evolving.
