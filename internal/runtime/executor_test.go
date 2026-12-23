package runtime

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/pkg/protocol"
)

type fakeTool struct {
	name string
	run  func(ctx context.Context, args json.RawMessage) (*protocol.ToolResult, error)
}

func (f *fakeTool) Name() string        { return f.name }
func (f *fakeTool) Description() string { return "fake tool" }
func (f *fakeTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"sleep_ms":{"type":"integer","minimum":0},"fail":{"type":"boolean"},"msg":{"type":"string"}},"additionalProperties":false}`)
}
func (f *fakeTool) Execute(ctx context.Context, args json.RawMessage) (*protocol.ToolResult, error) {
	return f.run(ctx, args)
}

func testOptions() Options {
	opts := Options{DataDir: "/tmp", AllowedRoots: []string{"/"}, MaxConcurrentTools: 2}
	opts.ApplyDefaults()
	return opts
}

func TestRegistryAndExecutor(t *testing.T) {
	reg := NewRegistry()
	ft := &fakeTool{name: "echo", run: func(ctx context.Context, args json.RawMessage) (*protocol.ToolResult, error) {
		var a struct {
			SleepMs int    `json:"sleep_ms"`
			Fail    bool   `json:"fail"`
			Msg     string `json:"msg"`
		}
		_ = json.Unmarshal(args, &a)
		if a.Fail {
			return nil, protocol.NewAPIError(protocol.CodePermissionDenied, "not allowed")
		}
		if a.SleepMs > 0 {
			select {
			case <-time.After(time.Duration(a.SleepMs) * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		data, _ := json.Marshal(map[string]string{"msg": a.Msg})
		return &protocol.ToolResult{Success: true, Data: data}, nil
	}}
	require.NoError(t, reg.Register(ft))
	require.Error(t, reg.Register(ft), "duplicate registration must fail")
	require.Error(t, reg.Register(&fakeTool{name: ""}))
	require.Equal(t, []string{"echo"}, reg.Names())
	require.Len(t, reg.Definitions(), 1)

	guard, err := NewPathGuard([]string{"/"})
	require.NoError(t, err)
	opts := testOptions()
	exec := NewExecutor(reg, guard, opts)

	data, err := exec.Execute(context.Background(), protocol.ToolExecuteRequest{Tool: "echo", Arguments: json.RawMessage(`{"msg":"hi"}`)})
	require.NoError(t, err)
	require.Equal(t, "echo", data.Tool)
	require.Equal(t, 0, data.ExitCode)
	require.JSONEq(t, `{"msg":"hi"}`, string(data.Result))
	require.GreaterOrEqual(t, data.Metadata.DurationMs, int64(0))

	// Unknown tool.
	_, err = exec.Execute(context.Background(), protocol.ToolExecuteRequest{Tool: "nope"})
	require.Equal(t, protocol.CodeToolNotFound, protocol.ErrorCode(err))

	// Schema violation.
	_, err = exec.Execute(context.Background(), protocol.ToolExecuteRequest{Tool: "echo", Arguments: json.RawMessage(`{"unknown":1}`)})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	// Tool error is propagated with its code.
	_, err = exec.Execute(context.Background(), protocol.ToolExecuteRequest{Tool: "echo", Arguments: json.RawMessage(`{"fail":true}`)})
	require.Equal(t, protocol.CodePermissionDenied, protocol.ErrorCode(err))

	// Timeout is enforced.
	start := time.Now()
	_, err = exec.Execute(context.Background(), protocol.ToolExecuteRequest{Tool: "echo", Arguments: json.RawMessage(`{"sleep_ms":500}`), TimeoutMs: 50})
	require.Equal(t, protocol.CodeTaskTimeout, protocol.ErrorCode(err))
	require.Less(t, time.Since(start), 400*time.Millisecond)
}

func TestExecutorConcurrencyLimit(t *testing.T) {
	reg := NewRegistry()
	require.NoError(t, reg.Register(&fakeTool{name: "sleep", run: func(ctx context.Context, args json.RawMessage) (*protocol.ToolResult, error) {
		select {
		case <-time.After(150 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &protocol.ToolResult{Success: true, Data: json.RawMessage(`{}`)}, nil
	}}))
	guard, _ := NewPathGuard([]string{"/"})
	opts := testOptions()
	opts.MaxConcurrentTools = 1
	exec := NewExecutor(reg, guard, opts)

	start := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := exec.Execute(context.Background(), protocol.ToolExecuteRequest{Tool: "sleep", TimeoutMs: 2000})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.GreaterOrEqual(t, time.Since(start), 280*time.Millisecond, "calls must be serialized by the semaphore")
}
