package runtime

import (
	"context"
	"errors"
	"time"

	"ssh-remote-mcp/pkg/protocol"
)

// Executor enforces timeouts and concurrency limits for native tool calls.
type Executor struct {
	registry       *Registry
	sem            chan struct{}
	defaultTimeout time.Duration
	maxTimeout     time.Duration
	guard          *PathGuard
}

// NewExecutor creates a tool executor for the registry.
func NewExecutor(registry *Registry, guard *PathGuard, opts Options) *Executor {
	return &Executor{
		registry:       registry,
		sem:            make(chan struct{}, opts.MaxConcurrentTools),
		defaultTimeout: opts.DefaultToolTimeout,
		maxTimeout:     opts.MaxToolTimeout,
		guard:          guard,
	}
}

// Guard exposes the shared path guard.
func (e *Executor) Guard() *PathGuard { return e.guard }

// Registry exposes the tool registry.
func (e *Executor) Registry() *Registry { return e.registry }

// Execute validates and runs a native tool call, returning the protocol data
// payload or a structured APIError.
func (e *Executor) Execute(ctx context.Context, req protocol.ToolExecuteRequest) (*protocol.ToolExecuteData, error) {
	timeout := e.defaultTimeout
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}
	if timeout > e.maxTimeout {
		timeout = e.maxTimeout
	}
	tool, err := e.registry.Prepare(req.Tool, req.Arguments)
	if err != nil {
		return nil, err
	}

	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	select {
	case e.sem <- struct{}{}:
		defer func() { <-e.sem }()
	case <-execCtx.Done():
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			return nil, protocol.NewAPIErrorf(protocol.CodeTaskTimeout, "tool %q timed out after %s", req.Tool, timeout)
		}
		return nil, protocol.NewAPIError(protocol.CodeInternalError, "request cancelled")
	}

	started := time.Now()
	res, err := tool.Execute(execCtx, req.Arguments)
	elapsed := time.Since(started)
	if err != nil {
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			return nil, protocol.NewAPIErrorf(protocol.CodeTaskTimeout, "tool %q timed out after %s", req.Tool, timeout)
		}
		if errors.Is(execCtx.Err(), context.Canceled) {
			return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "tool %q cancelled by client", req.Tool)
		}
		return nil, err
	}
	if res == nil {
		return nil, protocol.NewAPIError(protocol.CodeInternalError, "tool returned nil result")
	}
	if res.Error != nil {
		code := res.Error.Code
		if code == "" {
			code = protocol.CodeToolExecutionFailed
		}
		return nil, protocol.NewAPIError(code, res.Error.Message)
	}
	res.Metadata.DurationMs = elapsed.Milliseconds()
	if len(res.Data) == 0 {
		res.Data = []byte("{}")
	}
	return &protocol.ToolExecuteData{
		Tool:     req.Tool,
		ExitCode: 0,
		Result:   res.Data,
		Metadata: res.Metadata,
	}, nil
}
