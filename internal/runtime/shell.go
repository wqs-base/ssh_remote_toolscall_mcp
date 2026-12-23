package runtime

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"ssh-remote-mcp/pkg/protocol"
)

type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int64
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.limit - int64(b.buf.Len())
	if remaining <= 0 {
		if len(p) > 0 {
			b.truncated = true
		}
		return len(p), nil
	}
	if int64(len(p)) > remaining {
		b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *limitedBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

// ShellExecutor runs synchronous shell commands with enforced timeouts,
// output limits and concurrency limits.
type ShellExecutor struct {
	guard            *PathGuard
	sem              chan struct{}
	defaultTimeout   time.Duration
	maxTimeout       time.Duration
	defaultMaxOutput int64
	maxOutputCap     int64
	killGrace        time.Duration
}

// NewShellExecutor creates a synchronous shell executor.
func NewShellExecutor(guard *PathGuard, opts Options) *ShellExecutor {
	return &ShellExecutor{
		guard:            guard,
		sem:              make(chan struct{}, opts.MaxConcurrentTools),
		defaultTimeout:   opts.DefaultShellTimeout,
		maxTimeout:       opts.MaxShellTimeout,
		defaultMaxOutput: opts.DefaultMaxOutputSize,
		maxOutputCap:     opts.MaxOutputSizeCap,
		killGrace:        opts.KillGrace,
	}
}

// Execute runs a synchronous shell command. A non-zero exit code is reported
// as a normal result; timeouts are reported as TASK_TIMEOUT errors.
func (e *ShellExecutor) Execute(ctx context.Context, req protocol.ShellRequest) (*protocol.ShellResult, error) {
	if req.Command == "" {
		return nil, protocol.NewAPIError(protocol.CodeInvalidArgument, "command is required")
	}
	if req.Interactive {
		return nil, protocol.NewAPIError(protocol.CodeInvalidArgument, "interactive shell requires POST /api/v1/tasks with interactive=true")
	}
	timeout := e.defaultTimeout
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}
	if timeout > e.maxTimeout {
		timeout = e.maxTimeout
	}
	maxOutput := e.defaultMaxOutput
	if req.MaxOutputSize > 0 {
		maxOutput = req.MaxOutputSize
	}
	if maxOutput > e.maxOutputCap {
		maxOutput = e.maxOutputCap
	}
	shellPath, err := ResolveShell(req.Shell)
	if err != nil {
		return nil, err
	}
	workingDir, err := ResolveWorkingDir(e.guard, req.WorkingDir)
	if err != nil {
		return nil, err
	}
	env, err := BuildEnv(req.Environment)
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
			return nil, protocol.NewAPIErrorf(protocol.CodeTaskTimeout, "shell command timed out after %s", timeout)
		}
		return nil, protocol.NewAPIError(protocol.CodeInternalError, "request cancelled")
	}

	proc, err := StartNonInteractive(shellPath, req.Command, workingDir, env)
	if err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "start shell: %v", err)
	}
	stdout := &limitedBuffer{limit: maxOutput}
	stderr := &limitedBuffer{limit: maxOutput}
	var copyWG sync.WaitGroup
	copyWG.Add(2)
	go func() {
		defer copyWG.Done()
		_, _ = io.Copy(stdout, proc.StdoutR)
	}()
	go func() {
		defer copyWG.Done()
		_, _ = io.Copy(stderr, proc.StderrR)
	}()

	started := time.Now()
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = proc.Cmd.Wait()
		close(done)
	}()

	timedOut := false
	select {
	case <-done:
	case <-execCtx.Done():
		timedOut = errors.Is(execCtx.Err(), context.DeadlineExceeded)
		_ = proc.Stdin.Close()
		TerminateProcessGroup(proc.PID, e.killGrace, done)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	_ = proc.Stdin.Close()

	// Give the copiers a moment to drain buffered pipe data, then unblock them
	// (a background grandchild may still hold the write end of the pipes).
	copyDone := make(chan struct{})
	go func() {
		copyWG.Wait()
		close(copyDone)
	}()
	select {
	case <-copyDone:
	case <-time.After(500 * time.Millisecond):
		_ = proc.StdoutR.Close()
		_ = proc.StderrR.Close()
		<-copyDone
	}
	_ = proc.StdoutR.Close()
	_ = proc.StderrR.Close()
	elapsed := time.Since(started)

	if timedOut {
		return nil, protocol.NewAPIErrorf(protocol.CodeTaskTimeout, "shell command timed out after %s", timeout).
			WithDetails(map[string]any{
				"stdout":      stdout.String(),
				"stderr":      stderr.String(),
				"truncated":   stdout.Truncated() || stderr.Truncated(),
				"duration_ms": elapsed.Milliseconds(),
			})
	}
	if execCtx.Err() != nil && !errors.Is(execCtx.Err(), context.DeadlineExceeded) {
		return nil, protocol.NewAPIError(protocol.CodeInternalError, "request cancelled")
	}
	return &protocol.ShellResult{
		ExitCode:   ExitCodeFromErr(waitErr),
		Stdout:     stdout.String(),
		Stderr:     stderr.String(),
		DurationMs: elapsed.Milliseconds(),
		Truncated:  stdout.Truncated() || stderr.Truncated(),
	}, nil
}
