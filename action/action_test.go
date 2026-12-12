package action_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/manifest/action"
)

// These application types deliberately have no dependency on Logger4Life's
// core or its action policies.
type (
	dependencies struct{ prefix string }
	metadata     struct{ Category string }
	params       struct {
		Value string `json:"value"`
	}
)

func TestIndependentRegistriesAndDispatchers(t *testing.T) {
	var first, second action.Registry[dependencies, metadata]
	define := func(registry *action.Registry[dependencies, metadata], category string) *action.Action[dependencies, metadata, params, string] {
		return registry.Define(action.Definition[dependencies, metadata, params, string]{
			Name: "echo", Description: "Return a prefixed value.", Metadata: metadata{Category: category},
			Handler: func(_ context.Context, deps dependencies, p params) (string, error) {
				return deps.prefix + p.Value, nil
			},
		})
	}
	a := define(&first, "first")
	b := define(&second, "second")
	for _, tc := range []struct {
		registry *action.Registry[dependencies, metadata]
		action   *action.Action[dependencies, metadata, params, string]
		category string
	}{{&first, a, "first"}, {&second, b, "second"}} {
		found, ok := tc.registry.Lookup("echo")
		if !ok || found != tc.action || found.Metadata().Category != tc.category {
			t.Fatalf("Lookup(echo) = %v, %t", found, ok)
		}
		catalog := tc.registry.Catalog()
		if len(catalog) != 1 || catalog[0] != tc.action {
			t.Fatalf("Catalog() = %v", catalog)
		}
		if _, ok := found.NewParams().(*params); !ok {
			t.Fatalf("NewParams() = %T", found.NewParams())
		}
		if _, ok := found.NewResult().(*string); !ok {
			t.Fatalf("NewResult() = %T", found.NewResult())
		}
	}

	// A single dispatcher can serve different dependencies on successive calls.
	var seen metadata
	dispatcher := action.NewDispatcher(&first,
		func(next action.Handler[metadata]) action.Handler[metadata] {
			return func(ctx context.Context, inv action.Invocation[metadata]) (any, error) {
				seen = inv.Action.Metadata()
				return next(ctx, inv)
			}
		})
	for _, prefix := range []string{"one:", "two:", "one:"} {
		deps := dependencies{prefix: prefix}
		seen = metadata{}
		got, err := a.Call(context.Background(), dispatcher, deps, params{Value: "typed"})
		if err != nil || got != prefix+"typed" || seen.Category != "first" {
			t.Fatalf("Call() = %q, %v; metadata = %#v", got, err, seen)
		}
		seen = metadata{}
		result, err := dispatcher.InvokeJSON(context.Background(), deps, "echo", []byte(`{"value":"json"}`))
		if err != nil || result != prefix+"json" || seen.Category != "first" {
			t.Fatalf("InvokeJSON() = %v, %v; metadata = %#v", result, err, seen)
		}
	}
	// Dispatchers sharing a registry may have different middleware.
	seen = metadata{}
	plain := action.NewDispatcher(&first)
	if got, err := a.Call(context.Background(), plain, dependencies{prefix: "plain:"}, params{Value: "value"}); err != nil || got != "plain:value" {
		t.Fatalf("Call through second dispatcher = %q, %v", got, err)
	}
	if seen != (metadata{}) {
		t.Fatal("second dispatcher used the first dispatcher's middleware")
	}
	if _, ok := first.Lookup("missing"); ok {
		t.Fatal("Lookup found an unregistered action")
	}
}

type validatedParams struct {
	validationCalls *int
}

func (p *validatedParams) Validate() error {
	*p.validationCalls++
	return nil
}

func TestInvocationRejectsAnotherRegistryBeforeExecution(t *testing.T) {
	var first, second action.Registry[dependencies, metadata]
	var handlerCalls, middlewareCalls, validationCalls int
	firstAction := first.Define(action.Definition[dependencies, metadata, validatedParams, string]{
		Name: "same_name",
		Handler: func(context.Context, dependencies, validatedParams) (string, error) {
			handlerCalls++
			return "first", nil
		},
	})
	second.Define(action.Definition[dependencies, metadata, params, string]{
		Name: "same_name",
		Handler: func(_ context.Context, deps dependencies, p params) (string, error) {
			return deps.prefix + p.Value, nil
		},
	})
	dispatcher := action.NewDispatcher(&second,
		func(next action.Handler[metadata]) action.Handler[metadata] {
			return func(ctx context.Context, inv action.Invocation[metadata]) (any, error) {
				middlewareCalls++
				return next(ctx, inv)
			}
		})
	ctx := context.Background()
	deps := dependencies{prefix: "second:"}
	p := validatedParams{validationCalls: &validationCalls}
	if got, err := firstAction.Call(ctx, dispatcher, deps, p); !errors.Is(err, action.ErrWrongRegistry) || got != "" {
		t.Fatalf("Call with wrong registry = %q, %v", got, err)
	}
	var erased action.AnyAction[dependencies, metadata] = firstAction
	for _, raw := range []any{&p, "wrong parameter type", (*validatedParams)(nil)} {
		if got, err := erased.Invoke(ctx, dispatcher, deps, raw); !errors.Is(err, action.ErrWrongRegistry) || got != nil {
			t.Fatalf("Invoke with wrong registry = %v, %v", got, err)
		}
	}
	if handlerCalls != 0 || middlewareCalls != 0 || validationCalls != 0 {
		t.Fatalf("wrong registry executed handler=%d middleware=%d validation=%d", handlerCalls, middlewareCalls, validationCalls)
	}
	// JSON lookup resolves the second registry's action despite the shared name.
	got, err := dispatcher.InvokeJSON(ctx, deps, "same_name", []byte(`{"value":"json"}`))
	if err != nil || got != "second:json" || middlewareCalls != 1 || handlerCalls != 0 {
		t.Fatalf("InvokeJSON = %v, %v; middleware=%d first handler=%d", got, err, middlewareCalls, handlerCalls)
	}
	if _, err := dispatcher.InvokeJSON(ctx, deps, "missing", []byte(`{}`)); !errors.Is(err, action.ErrUnknownAction) {
		t.Fatalf("InvokeJSON with unknown action = %v", err)
	}
	// The action still executes normally through its own registry.
	got, err = firstAction.Call(ctx, action.NewDispatcher(&first), deps, p)
	if err != nil || got != "first" || handlerCalls != 1 || validationCalls != 1 {
		t.Fatalf("Call with own registry = %v, %v; handler=%d validation=%d", got, err, handlerCalls, validationCalls)
	}
}

func TestInvokeRejectsInvalidParamsBeforeMiddleware(t *testing.T) {
	var registry action.Registry[dependencies, metadata]
	registry.Define(action.Definition[dependencies, metadata, params, string]{
		Name: "echo",
		Handler: func(_ context.Context, _ dependencies, p params) (string, error) {
			return p.Value, nil
		},
	})
	echo, _ := registry.Lookup("echo")
	d := action.NewDispatcher(&registry, func(action.Handler[metadata]) action.Handler[metadata] {
		return func(context.Context, action.Invocation[metadata]) (any, error) {
			t.Fatal("invalid parameters reached middleware")
			return nil, nil
		}
	})
	for _, raw := range []any{nil, params{}, (*params)(nil)} {
		got, err := echo.Invoke(t.Context(), d, dependencies{}, raw)
		var validation *action.ValidationError
		if got != nil || err == nil || errors.As(err, &validation) || !strings.Contains(err.Error(), echo.Name()) {
			t.Errorf("Invoke with %#v = %v, %v, want nil and a caller error naming the action", raw, got, err)
		}
	}
}

func TestDefineRejectsNonStructParams(t *testing.T) {
	type alias = *params
	type namedPointer *params
	type userID int
	testRejectedParams[*normalizingParams](t)
	testRejectedParams[alias](t)
	testRejectedParams[namedPointer](t)
	testRejectedParams[userID](t)
	testRejectedParams[string](t)
	testRejectedParams[[]params](t)
	testRejectedParams[[1]params](t)
	testRejectedParams[map[string]any](t)
	testRejectedParams[any](t)
}

func testRejectedParams[P any](t *testing.T) {
	t.Helper()
	var registry action.Registry[dependencies, metadata]
	typ := reflect.TypeFor[P]()
	defer func() {
		want := `action: parameter type for "echo" must be a struct, got ` + typ.String()
		if got := recover(); got != want {
			t.Errorf("Define with %v: panic = %v, want %q", typ, got, want)
		}
		if _, ok := registry.Lookup("echo"); ok {
			t.Errorf("Define registered non-struct parameter type %v", typ)
		}
	}()
	registry.Define(action.Definition[dependencies, metadata, P, string]{
		Name:    "echo",
		Handler: func(context.Context, dependencies, P) (string, error) { return "", nil },
	})
}

type normalizingParams struct {
	Value string `json:"value"`
}

func (p *normalizingParams) Validate() error {
	p.Value = strings.TrimSpace(p.Value)
	return nil
}

func TestHandlerReceivesNormalizedParams(t *testing.T) {
	var registry action.Registry[dependencies, metadata]
	echo := registry.Define(action.Definition[dependencies, metadata, normalizingParams, string]{
		Name: "echo",
		Handler: func(_ context.Context, _ dependencies, p normalizingParams) (string, error) {
			return p.Value, nil
		},
	})
	d := action.NewDispatcher(&registry)
	ctx := t.Context()
	p := normalizingParams{Value: "  typed  "}
	if got, err := echo.Call(ctx, d, dependencies{}, p); err != nil || got != "typed" {
		t.Errorf("Call = %q, %v", got, err)
	}
	if p.Value != "  typed  " {
		t.Errorf("Call changed the caller's value to %q", p.Value)
	}
	if got, err := d.InvokeJSON(ctx, dependencies{}, "echo", []byte(`{"value":"  json  "}`)); err != nil || got != "json" {
		t.Errorf("InvokeJSON = %v, %v", got, err)
	}
	if got, err := echo.Invoke(ctx, d, dependencies{}, &p); err != nil || got != "typed" || p.Value != "typed" {
		t.Errorf("Invoke = %v, %v, caller's value = %q", got, err, p.Value)
	}

	// Middleware and validation both normalize the supplied pointer.
	d = action.NewDispatcher(&registry, func(next action.Handler[metadata]) action.Handler[metadata] {
		return func(ctx context.Context, inv action.Invocation[metadata]) (any, error) {
			inv.Params.(*normalizingParams).Value = "  updated  "
			return next(ctx, inv)
		}
	})
	if got, err := echo.Invoke(ctx, d, dependencies{}, &p); err != nil || got != "updated" || p.Value != "updated" {
		t.Errorf("Invoke with middleware = %v, %v, caller's value = %q", got, err, p.Value)
	}
}

func TestMiddlewareCannotReplaceInvocationFields(t *testing.T) {
	var registry action.Registry[dependencies, metadata]
	def := action.Definition[dependencies, metadata, normalizingParams, string]{
		Name: "echo",
		Handler: func(_ context.Context, _ dependencies, p normalizingParams) (string, error) {
			return p.Value, nil
		},
	}
	echo := registry.Define(def)
	def.Name = "other"
	other := registry.Define(def)
	for name, replace := range map[string]func(*action.Invocation[metadata]){
		"action":     func(inv *action.Invocation[metadata]) { inv.Action = other },
		"parameters": func(inv *action.Invocation[metadata]) { inv.Params = &normalizingParams{Value: "new"} },
		"nil":        func(inv *action.Invocation[metadata]) { inv.Params = nil },
		"wrong type": func(inv *action.Invocation[metadata]) { inv.Params = []string{"new"} },
	} {
		t.Run(name, func(t *testing.T) {
			change := func(next action.Handler[metadata]) action.Handler[metadata] {
				return func(ctx context.Context, inv action.Invocation[metadata]) (any, error) {
					replace(&inv)
					return next(ctx, inv)
				}
			}
			observe := func(action.Handler[metadata]) action.Handler[metadata] {
				return func(context.Context, action.Invocation[metadata]) (any, error) {
					t.Fatal("replaced invocation reached later middleware")
					return nil, nil
				}
			}
			for _, d := range []*action.Dispatcher[dependencies, metadata]{
				action.NewDispatcher(&registry, change, observe),
				action.NewDispatcher(&registry, change),
			} {
				p := normalizingParams{Value: "  original  "}
				got, err := echo.Invoke(t.Context(), d, dependencies{}, &p)
				var validation *action.ValidationError
				if got != nil || err == nil || errors.As(err, &validation) || !strings.Contains(err.Error(), echo.Name()) {
					t.Errorf("Invoke = %v, %v, want nil and a middleware error naming the action", got, err)
				}
				if p.Value != "  original  " {
					t.Errorf("validation ran on original parameters, got %q", p.Value)
				}
			}
		})
	}
}

func TestDuplicateNamesAreRejectedWithinARegistry(t *testing.T) {
	var registry action.Registry[struct{}, struct{}]
	def := action.Definition[struct{}, struct{}, struct{}, struct{}]{
		Name: "duplicate",
		Handler: func(context.Context, struct{}, struct{}) (struct{}, error) {
			return struct{}{}, nil
		},
	}
	registry.Define(def)
	defer func() {
		if recover() == nil {
			t.Fatal("duplicate registration did not panic")
		}
	}()
	registry.Define(def)
}

func TestInvokeJSONRejectsInvalidInputBeforeDispatch(t *testing.T) {
	var registry action.Registry[struct{}, struct{}]
	handlerCalls, middlewareCalls := 0, 0
	registry.Define(action.Definition[struct{}, struct{}, params, string]{
		Name: "json",
		Handler: func(_ context.Context, _ struct{}, p params) (string, error) {
			handlerCalls++
			return p.Value, nil
		},
	})
	dispatcher := action.NewDispatcher(&registry, func(next action.Handler[struct{}]) action.Handler[struct{}] {
		return func(ctx context.Context, inv action.Invocation[struct{}]) (any, error) {
			middlewareCalls++
			return next(ctx, inv)
		}
	})
	for _, data := range []string{
		`{"value":"first"}{"value":"second"}`,
		`{"value":"first"} null`,
		`{"value":"first"} true`,
		`{"value":"first"} garbage`,
		`{"value":"first"} {`,
		`{"Value":"case alias"}`,
		`{"extra":true}`,
		`{"value":"first","value":"second"}`,
		`{"value":"\ud800"}`,
		"{\"value\":\"\xff\"}",
	} {
		t.Run(data, func(t *testing.T) {
			_, err := dispatcher.InvokeJSON(context.Background(), struct{}{}, "json", []byte(data))
			var validation *action.ValidationError
			if !errors.As(err, &validation) || validation.Action != "json" {
				t.Fatalf("expected named validation error, got %v", err)
			}
			if handlerCalls != 0 || middlewareCalls != 0 {
				t.Fatal("malformed input entered the invocation pipeline")
			}
		})
	}
	result, err := dispatcher.InvokeJSON(context.Background(), struct{}{}, "json", []byte("{\"value\":\"ok\"} \n\t"))
	if err != nil || result != "ok" || handlerCalls != 1 || middlewareCalls != 1 {
		t.Fatalf("trailing whitespace should be accepted: result=%v error=%v calls=%d/%d", result, err, handlerCalls, middlewareCalls)
	}
}

func TestCallPreservesSuccessfulResults(t *testing.T) {
	t.Run("nil any", func(t *testing.T) { testSuccessfulResult[any](t, nil) })
	t.Run("nil nonempty interface", func(t *testing.T) { testSuccessfulResult[error](t, nil) })
	t.Run("typed nil pointer", func(t *testing.T) { testSuccessfulResult[*string](t, nil) })
	t.Run("concrete result", func(t *testing.T) { testSuccessfulResult(t, "result") })
}

func testSuccessfulResult[R any](t *testing.T, result R) {
	t.Helper()
	var registry action.Registry[struct{}, struct{}]
	op := registry.Define(action.Definition[struct{}, struct{}, struct{}, R]{
		Name: "result",
		Handler: func(context.Context, struct{}, struct{}) (R, error) {
			return result, nil
		},
	})
	dispatcher := action.NewDispatcher(&registry)
	got, err := op.Call(context.Background(), dispatcher, struct{}{}, struct{}{})
	if err != nil || !reflect.DeepEqual(got, result) {
		t.Fatalf("Call() = %#v, %v; want %#v, nil", got, err, result)
	}
	dynamic, err := dispatcher.InvokeJSON(context.Background(), struct{}{}, "result", []byte(`{}`))
	if err != nil || !reflect.DeepEqual(dynamic, got) {
		t.Fatalf("InvokeJSON() = %#v, %v; want %#v, nil", dynamic, err, got)
	}
}

func TestCallRejectsInvalidMiddlewareResults(t *testing.T) {
	for name, result := range map[string]any{"nil": nil, "wrong type": 42} {
		t.Run(name, func(t *testing.T) {
			var registry action.Registry[struct{}, struct{}]
			op := registry.Define(action.Definition[struct{}, struct{}, struct{}, string]{
				Name: "result",
				Handler: func(context.Context, struct{}, struct{}) (string, error) {
					return "valid", nil
				},
			})
			dispatcher := action.NewDispatcher(&registry, func(next action.Handler[struct{}]) action.Handler[struct{}] {
				return func(ctx context.Context, inv action.Invocation[struct{}]) (any, error) {
					return result, nil
				}
			})
			if got, err := op.Call(context.Background(), dispatcher, struct{}{}, struct{}{}); err == nil || got != "" {
				t.Fatalf("Call() = %q, %v; want zero result and type error", got, err)
			}
		})
	}
}

func TestInventoryDescribesCatalogWithoutInvoking(t *testing.T) {
	var registry action.Registry[dependencies, metadata]
	if got, _ := json.Marshal(registry.Inventory()); string(got) != `{"schema_version":1,"actions":[]}` {
		t.Fatalf("empty inventory = %s", got)
	}
	for _, name := range []string{"zeta", "alpha"} {
		registry.Define(action.Definition[dependencies, metadata, params, string]{
			Name: name, Description: "Describe " + name + ".", Metadata: metadata{Category: name + "-category"},
			Handler: func(context.Context, dependencies, params) (string, error) {
				t.Fatal("inventory invoked an action")
				return "", nil
			},
		})
	}
	inventory := registry.Inventory()
	got, err := json.Marshal(inventory)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"schema_version":1,"actions":[` +
		`{"name":"alpha","description":"Describe alpha.","metadata":{"Category":"alpha-category"}},` +
		`{"name":"zeta","description":"Describe zeta.","metadata":{"Category":"zeta-category"}}]}`
	if string(got) != want {
		t.Fatalf("inventory = %s\nwant        %s", got, want)
	}
	inventory.Actions[0].Metadata.Category = "changed"
	if a, _ := registry.Lookup("alpha"); a.Metadata().Category != "alpha-category" || registry.Inventory().Actions[0].Metadata.Category != "alpha-category" {
		t.Fatal("changing an inventory changed the registry")
	}
}
