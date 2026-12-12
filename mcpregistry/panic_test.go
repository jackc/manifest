package mcpregistry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/jackc/manifest/mcpregistry"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

type panicOperation struct{}

func (panicOperation) Name() string        { return "panicking_action" }
func (panicOperation) Description() string { return "Panics." }
func (panicOperation) Call(context.Context, *host, params) (output, error) {
	panic("operation boom")
}

type panicRawOperation struct{}

func (panicRawOperation) Name() string        { return "panicking_raw_action" }
func (panicRawOperation) Description() string { return "Panics." }
func (panicRawOperation) InvokeJSON(context.Context, *rawHost, []byte) (any, error) {
	panic("raw boom")
}

type panicInput struct{}

func (*panicInput) UnmarshalJSON([]byte) error { panic("input codec boom") }

type panicOutput struct{}

func (panicOutput) MarshalJSON() ([]byte, error) { panic("output codec boom") }

type panicOutputOperation struct{ operation }

func (panicOutputOperation) Call(context.Context, *host, params) (panicOutput, error) {
	return panicOutput{}, nil
}

// The SDK decodes arguments before the typed callback and encodes its output
// after the callback has returned. Both must be inside the recovery boundary.
func TestTypedCodecPanicsAreRecovered(t *testing.T) {
	r := registry(mcpregistry.Stage{Name: "caller", Prepare: func(ctx context.Context, _ *mcp.CallToolRequest) (context.Context, error) {
		return context.WithValue(ctx, callerKey{}, "prepared"), nil
	}})
	object := map[string]any{"type": "object"}
	r.Register(mcpregistry.Spec[metadata]{Tool: mcp.Tool{Name: "decode", InputSchema: object}}, mcpregistry.Typed(func(context.Context, *mcp.CallToolRequest, panicInput) (*mcp.CallToolResult, any, error) {
		return nil, nil, nil
	}))
	r.Register(mcpregistry.Spec[metadata]{Tool: mcp.Tool{Name: "encode", OutputSchema: object}}, mcpregistry.Bind(panicOutputOperation{}, &host{}, binding()))
	r.Register(mcpregistry.Spec[metadata]{Tool: mcp.Tool{Name: "echo"}}, mcpregistry.Bind(operation{}, &host{}, binding()))

	type report struct {
		mcpregistry.Panic
		caller string
	}
	reports := make(chan report, 2)
	r.OnPanic(func(ctx context.Context, p mcpregistry.Panic) {
		caller, _ := ctx.Value(callerKey{}).(string)
		reports <- report{p, caller}
	})
	server := r.Server()
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			return next(context.WithValue(ctx, callerKey{}, "received"), method, req)
		}
	})
	cs := connect(t, server)
	for _, tc := range []struct{ tool, value, caller string }{
		{"decode", "input codec boom", "received"},
		{"encode", "output codec boom", "prepared"},
	} {
		result := call(t, cs, tc.tool, params{Value: "x"}, nil)
		require.True(t, result.IsError)
		require.Equal(t, "internal error", textOf(t, result))
		require.NotContains(t, wireJSON(t, result), tc.value)
		require.Len(t, reports, 1)
		got := <-reports
		require.Equal(t, tc.tool, got.Tool)
		require.Equal(t, tc.value, got.Value)
		require.Equal(t, tc.caller, got.caller)
		require.Contains(t, string(got.Stack), "panic_test.go")

		ok := call(t, cs, "echo", params{Value: "still serving"}, nil)
		require.False(t, ok.IsError)
		require.Equal(t, "still serving", ok.StructuredContent.(map[string]any)["value"])
	}
}

func TestRawResultFailures(t *testing.T) {
	r := registry(mcpregistry.Stage{Name: "caller", Prepare: func(ctx context.Context, _ *mcp.CallToolRequest) (context.Context, error) {
		return context.WithValue(ctx, callerKey{}, "prepared"), nil
	}})
	type report struct {
		mcpregistry.Panic
		caller any
	}
	reports := make(chan report, 2)
	r.OnPanic(func(ctx context.Context, p mcpregistry.Panic) {
		reports <- report{p, ctx.Value(callerKey{})}
	})
	for _, name := range []string{"nil", "error", "panic"} {
		makeResult := func() *mcp.CallToolResult {
			switch name {
			case "nil":
				return nil
			case "error":
				return &mcp.CallToolResult{StructuredContent: json.RawMessage("invalid")}
			default:
				return &mcp.CallToolResult{StructuredContent: panicOutput{}}
			}
		}
		spec := mcpregistry.Spec[metadata]{Tool: mcp.Tool{Name: "custom-" + name, InputSchema: map[string]any{"type": "object"}}}
		r.Register(spec, mcpregistry.Custom(func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return makeResult(), nil
		}))
		spec.Tool.Name = "raw-" + name
		r.Register(spec, mcpregistry.BindRaw(rawOperation{}, &rawHost{}, mcpregistry.RawBinding{
			Binding: binding(),
			Result: mcpregistry.ResultPolicy{Name: "format", Format: func(context.Context, any) (*mcp.CallToolResult, error) {
				return makeResult(), nil
			}},
		}))
	}
	r.Register(mcpregistry.Spec[metadata]{Tool: mcp.Tool{Name: "echo"}}, mcpregistry.Bind(operation{}, &host{}, binding()))
	cs := connect(t, r.Server())
	for _, name := range []string{"custom-nil", "raw-nil", "custom-error", "raw-error", "custom-panic", "raw-panic"} {
		t.Run(name, func(t *testing.T) {
			// An encoding error after the SDK handler returns can leave the client waiting.
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name})
			require.NoError(t, err)
			require.True(t, result.IsError)
			want := "internal error"
			if name == "raw-error" {
				want = "safe failure" // The binding's error policy maps encoding errors.
			}
			require.Equal(t, want, textOf(t, result))
			if name == "custom-panic" || name == "raw-panic" {
				require.Len(t, reports, 1)
				got := <-reports
				require.Equal(t, name, got.Tool)
				require.Equal(t, "output codec boom", got.Value)
				require.Equal(t, "prepared", got.caller)
			}
			require.Empty(t, reports)
			require.False(t, call(t, cs, "echo", params{Value: "ok"}, nil).IsError)
		})
	}
}

// The SDK runs each request on its own goroutine without recovering, so a tool
// panic must become a tool error rather than stop the server.
func TestToolPanicsAreRecoveredForEveryEndpointKind(t *testing.T) {
	var mu sync.Mutex
	var reports []mcpregistry.Panic
	var callers []string
	r := registry(mcpregistry.Stage{Name: "caller", Prepare: func(ctx context.Context, req *mcp.CallToolRequest) (context.Context, error) {
		if req.Params.Meta["mode"] == "stage-panic" {
			panic("stage boom")
		}
		return context.WithValue(ctx, callerKey{}, "prepared"), nil
	}}, mcpregistry.Stage{Name: "next", Prepare: func(ctx context.Context, req *mcp.CallToolRequest) (context.Context, error) {
		if req.Params.Meta["mode"] == "later-stage-panic" {
			panic("later stage boom")
		}
		return ctx, nil
	}})
	r.OnPanic(func(ctx context.Context, p mcpregistry.Panic) {
		mu.Lock()
		defer mu.Unlock()
		reports = append(reports, p)
		caller, _ := ctx.Value(callerKey{}).(string)
		callers = append(callers, caller)
	})
	object := map[string]any{"type": "object"}
	r.Register(mcpregistry.Spec[metadata]{Tool: mcp.Tool{Name: "bind"}}, mcpregistry.Bind(panicOperation{}, &host{}, binding()))
	r.Register(mcpregistry.Spec[metadata]{Tool: mcp.Tool{Name: "typed"}}, mcpregistry.Typed(func(context.Context, *mcp.CallToolRequest, params) (*mcp.CallToolResult, output, error) {
		panic("typed boom")
	}))
	r.Register(mcpregistry.Spec[metadata]{Tool: mcp.Tool{Name: "raw", InputSchema: object}}, mcpregistry.BindRaw(panicRawOperation{}, &rawHost{}, mcpregistry.RawBinding{Binding: binding()}))
	r.Register(mcpregistry.Spec[metadata]{Tool: mcp.Tool{Name: "custom", InputSchema: object}}, mcpregistry.Custom(func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		panic("custom boom")
	}))
	require.Equal(t, "custom", r.Inventory().Recovered)
	cs := connect(t, r.Server())
	for name, value := range map[string]string{"bind": "operation boom", "typed": "typed boom", "raw": "raw boom", "custom": "custom boom"} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				mode, value, caller string
			}{
				{"", value, "prepared"},
				{"stage-panic", "stage boom", ""},
				{"later-stage-panic", "later stage boom", "prepared"},
			} {
				mu.Lock()
				reports, callers = nil, nil
				mu.Unlock()
				result := call(t, cs, name, params{Value: "x"}, mcp.Meta{"mode": tc.mode})
				require.True(t, result.IsError, tc.mode)
				require.Equal(t, "internal error", textOf(t, result), "the panic value is never sent to the client")
				mu.Lock()
				require.Len(t, reports, 1, tc.mode)
				require.Equal(t, name, reports[0].Tool)
				require.Equal(t, tc.value, reports[0].Value)
				require.Contains(t, string(reports[0].Stack), "panic_test.go", "the stack is the panicking goroutine's")
				require.Equal(t, []string{tc.caller}, callers, "the report sees stages that completed")
				mu.Unlock()
			}
		})
	}
}

func TestToolPanicDefaultsToSlogAndOnPanicIsDeclaredBeforeServing(t *testing.T) {
	var out bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&out, nil)))
	defer slog.SetDefault(previous)
	r := registry()
	r.Register(mcpregistry.Spec[metadata]{Tool: mcp.Tool{Name: "bind"}}, mcpregistry.Bind(panicOperation{}, &host{}, binding()))
	require.Equal(t, "default", r.Inventory().Recovered)
	data, err := json.Marshal(r.Inventory())
	require.NoError(t, err)
	require.Contains(t, string(data), `"schema_version":2,"recovered":"default"`)
	cs := connect(t, r.Server())
	require.Equal(t, "internal error", textOf(t, call(t, cs, "bind", params{Value: "x"}, nil)))
	var record map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &record))
	require.Equal(t, "ERROR", record["level"])
	require.Equal(t, "mcpregistry: panic calling tool bind: operation boom", record["msg"])
	require.Contains(t, record["stack"], "panicOperation.Call")
	require.Panics(t, func() { r.OnPanic(func(context.Context, mcpregistry.Panic) {}) }, "registration is frozen")
	require.Panics(t, func() { registry().OnPanic(nil) })
}
