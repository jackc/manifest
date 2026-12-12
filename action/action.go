// Package action provides typed action catalogs and middleware dispatch.
// Applications supply their dependencies and metadata; the package assigns
// no policy meaning to metadata.
package action

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
)

var ErrUnknownAction = errors.New("unknown action")

// ErrWrongRegistry means an action was invoked through a dispatcher for a
// different registry. No middleware, validation, or handler runs in this case.
var ErrWrongRegistry = errors.New("action belongs to a different registry")

type ValidationError struct {
	Action string
	Err    error
}

func (e *ValidationError) Error() string { return fmt.Sprintf("%s: %v", e.Action, e.Err) }
func (e *ValidationError) Unwrap() error { return e.Err }

// Info is the descriptive view of an action used by middleware and other
// observers. It does not expose invocation or depend on application services.
type Info[M any] interface {
	Name() string
	Description() string
	Metadata() M
}

// Invocation describes the current call. Middleware can normalize fields
// through Params, a non-nil *P. Passing a different Action or Params pointer
// to the next handler returns an error before that handler runs.
type Invocation[M any] struct {
	Action Info[M]
	Params any
}
type (
	Handler[M any]    func(context.Context, Invocation[M]) (any, error)
	Middleware[M any] func(Handler[M]) Handler[M]
)

// AnyAction is the type-erased view used by catalogs and dynamic callers.
// D is the application dependency type and M is its metadata type.
type AnyAction[D, M any] interface {
	Info[M]
	// NewParams returns a pointer to a zero parameter value, ready for decoding.
	NewParams() any
	// NewResult returns a pointer to a zero result value. It describes the
	// result type, for example to generate a schema; it is never invoked.
	NewResult() any
	// Invoke requires a non-nil pointer of the type returned by NewParams.
	// It rejects invalid parameter destinations before entering middleware.
	Invoke(context.Context, *Dispatcher[D, M], D, any) (any, error)
}

// Definition describes an action. The parameter type P must be a struct.
// Use struct{} for actions that take no parameters.
// If *P implements Validate() error, the dispatcher calls it inside middleware
// before passing the resulting value to Handler. A pointer receiver can
// normalize fields in place. A validation error prevents Handler from running.
type Definition[D, M, P, R any] struct {
	Name        string
	Description string
	Metadata    M
	Handler     func(context.Context, D, P) (R, error)
}

type Action[D, M, P, R any] struct {
	registry *Registry[D, M]
	def      Definition[D, M, P, R]
}

// Registry owns a catalog independently of other registries. Its zero value
// is ready for use. A Registry must not be copied after first use.
type Registry[D, M any] struct {
	mu      sync.RWMutex
	actions map[string]AnyAction[D, M]
}

// Define registers an action. It panics if the name is empty or duplicated,
// the handler is missing, or the parameter type P is not a struct.
func (registry *Registry[D, M]) Define[P, R any](def Definition[D, M, P, R]) *Action[D, M, P, R] {
	if def.Name == "" || def.Handler == nil {
		panic("action: action name and handler are required")
	}
	if typ := reflect.TypeFor[P](); typ.Kind() != reflect.Struct {
		panic(fmt.Sprintf("action: parameter type for %q must be a struct, got %v", def.Name, typ))
	}
	a := &Action[D, M, P, R]{registry: registry, def: def}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if _, exists := registry.actions[def.Name]; exists {
		panic("action: duplicate action " + def.Name)
	}
	if registry.actions == nil {
		registry.actions = make(map[string]AnyAction[D, M])
	}
	registry.actions[def.Name] = a
	return a
}

func (r *Registry[D, M]) Lookup(name string) (AnyAction[D, M], bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.actions[name]
	return a, ok
}

// Catalog returns a snapshot sorted by action name.
func (r *Registry[D, M]) Catalog() []AnyAction[D, M] {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a := slices.Collect(maps.Values(r.actions))
	slices.SortFunc(a, func(a, b AnyAction[D, M]) int { return strings.Compare(a.Name(), b.Name()) })
	return a
}

// Entry describes one action in an Inventory.
type Entry[M any] struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Metadata    M      `json:"metadata"`
}

// Inventory is a versioned description of a registry's catalog.
type Inventory[M any] struct {
	SchemaVersion int        `json:"schema_version"`
	Actions       []Entry[M] `json:"actions"`
}

// Inventory returns a snapshot sorted by action name, without invoking
// actions or requiring dependencies. Metadata is copied by value; callers
// must treat any referenced application data as immutable.
func (r *Registry[D, M]) Inventory() Inventory[M] {
	catalog := r.Catalog()
	actions := make([]Entry[M], len(catalog))
	for i, a := range catalog {
		actions[i] = Entry[M]{Name: a.Name(), Description: a.Description(), Metadata: a.Metadata()}
	}
	return Inventory[M]{SchemaVersion: 1, Actions: actions}
}

func (a *Action[D, M, P, R]) Name() string        { return a.def.Name }
func (a *Action[D, M, P, R]) Description() string { return a.def.Description }
func (a *Action[D, M, P, R]) Metadata() M         { return a.def.Metadata }
func (a *Action[D, M, P, R]) NewParams() any      { return new(P) }
func (a *Action[D, M, P, R]) NewResult() any      { return new(R) }

// Call invokes the action with this call's dependencies and parameters. The
// dispatcher must use the registry in which the action was defined.
// Validation operates on a shallow copy of p, so referenced data may be shared
// with the caller.
func (a *Action[D, M, P, R]) Call(ctx context.Context, d *Dispatcher[D, M], dependencies D, p P) (R, error) {
	var zero R
	v, err := a.Invoke(ctx, d, dependencies, &p)
	if err != nil {
		return zero, err
	}
	// A nil interface has no dynamic type for the assertion below. Only an
	// interface result type has a zero value that remains nil when boxed in any.
	if v == nil && any(zero) == nil {
		return zero, nil
	}
	r, ok := v.(R)
	if !ok {
		return zero, fmt.Errorf("action: action %q returned %T", a.Name(), v)
	}
	return r, nil
}

// Invoke takes a non-nil *P, such as the value returned by NewParams.
// Validation can modify the supplied parameters in place.
func (a *Action[D, M, P, R]) Invoke(ctx context.Context, d *Dispatcher[D, M], dependencies D, raw any) (any, error) {
	if a.registry != d.registry {
		return nil, ErrWrongRegistry
	}
	p, ok := raw.(*P)
	if !ok {
		return nil, fmt.Errorf("action: action %q parameters have type %T", a.Name(), raw)
	}
	if p == nil {
		return nil, fmt.Errorf("action: action %q parameters are a nil %T", a.Name(), p)
	}
	inner := func(ctx context.Context, _ Invocation[M]) (any, error) {
		if v, ok := any(p).(interface{ Validate() error }); ok {
			if err := v.Validate(); err != nil {
				return nil, &ValidationError{Action: a.Name(), Err: err}
			}
		}
		return a.def.Handler(ctx, dependencies, *p)
	}
	return d.run(ctx, Invocation[M]{Action: a, Params: p}, inner)
}

// Dispatcher binds a registry to middleware. Application dependencies are
// supplied on each invocation and are not retained by the dispatcher.
// A registry can have multiple dispatchers with different middleware.
// The first middleware is the outermost wrapper.
type Dispatcher[D, M any] struct {
	registry   *Registry[D, M]
	middleware []Middleware[M]
}

func NewDispatcher[D, M any](registry *Registry[D, M], middleware ...Middleware[M]) *Dispatcher[D, M] {
	return &Dispatcher[D, M]{registry: registry, middleware: append([]Middleware[M](nil), middleware...)}
}

func (d *Dispatcher[D, M]) run(ctx context.Context, inv Invocation[M], h Handler[M]) (any, error) {
	// The terminal handler captures this invocation's dependencies and parameters.
	// Reusing a composed chain would require a different call-state contract.
	for i := len(d.middleware) - 1; i >= 0; i-- {
		next := h
		h = d.middleware[i](func(ctx context.Context, forwarded Invocation[M]) (any, error) {
			// Check each handoff so later middleware sees the same action
			// and parameter pointer as validation and the terminal handler.
			if forwarded.Action != inv.Action {
				return nil, fmt.Errorf("action: middleware replaced action %q", inv.Action.Name())
			}
			if forwarded.Params != inv.Params {
				return nil, fmt.Errorf("action: middleware replaced parameters for %q", inv.Action.Name())
			}
			return next(ctx, forwarded)
		})
	}
	return h(ctx, inv)
}

// InvokeJSON resolves an action and decodes parameters before entering
// middleware. JSON v2 rejects unknown fields, duplicate names, invalid Unicode,
// and trailing data, and matches field names case-sensitively. Parameter
// validation runs inside middleware, as it does for typed calls.
func (d *Dispatcher[D, M]) InvokeJSON(ctx context.Context, dependencies D, name string, data []byte) (any, error) {
	a, ok := d.registry.Lookup(name)
	if !ok {
		return nil, ErrUnknownAction
	}
	p := a.NewParams()
	if err := decodeParams(name, data, p); err != nil {
		return nil, err
	}
	return a.Invoke(ctx, d, dependencies, p)
}

// decodeParams is the strict JSON v2 decoding InvokeJSON documents.
func decodeParams(action string, data []byte, p any) error {
	if err := json.Unmarshal(data, p, json.RejectUnknownMembers(true)); err != nil {
		return &ValidationError{Action: action, Err: err}
	}
	return nil
}
