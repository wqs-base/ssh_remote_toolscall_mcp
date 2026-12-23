package runtime

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/internal/storage"
	"ssh-remote-mcp/migrations"
	"ssh-remote-mcp/pkg/protocol"
)

func newTestTaskManager(t *testing.T, mutate func(*Options)) (*TaskManager, *storage.DB, Options) {
	t.Helper()
	dir := t.TempDir()
	opts := Options{DataDir: dir, AllowedRoots: []string{"/"}, MaxConcurrentTasks: 4, OutputSegmentSize: 64, MaxOutputReadSize: 1024, KillGrace: 300 * time.Millisecond}
	opts.ApplyDefaults()
	if mutate != nil {
		mutate(&opts)
	}
	db, err := storage.Open(filepath.Join(dir, "data", "remote_tool.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.Migrate(context.Background(), migrations.FS, "remote"))
	guard, err := NewPathGuard(opts.AllowedRoots)
	require.NoError(t, err)
	tm, err := NewTaskManager(db, guard, opts, zerolog.Nop())
	require.NoError(t, err)
	t.Cleanup(tm.Close)
	return tm, db, opts
}

func waitTerminal(t *testing.T, tm *TaskManager, id string, timeout time.Duration) *protocol.TaskInfo {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last *protocol.TaskInfo
	for time.Now().Before(deadline) {
		info, err := tm.GetTask(id)
		require.NoError(t, err)
		last = info
		if protocol.IsTerminalTaskStatus(info.Status) {
			return info
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("task %s did not reach terminal state: %+v", id, last)
	return nil
}

func readAllOutput(t *testing.T, tm *TaskManager, id, stream string) string {
	t.Helper()
	var b strings.Builder
	var offset int64
	for i := 0; i < 1000; i++ {
		out, err := tm.GetOutput(id, stream, offset, 100)
		require.NoError(t, err)
		b.WriteString(out.Content)
		require.GreaterOrEqual(t, out.NextOffset, offset)
		offset = out.NextOffset
		if out.EOF {
			break
		}
		if out.Content == "" {
			time.Sleep(20 * time.Millisecond)
		}
	}
	return b.String()
}

func TestTaskLifecycleAndOutputSeparation(t *testing.T) {
	tm, _, _ := newTestTaskManager(t, nil)
	ctx := context.Background()
	created, err := tm.CreateTask(ctx, protocol.TaskCreateRequest{Command: `echo out1; echo err1 >&2; sleep 0.1; echo out2`})
	require.NoError(t, err)
	require.NotEmpty(t, created.TaskID)
	require.Equal(t, protocol.TaskRunning, created.Status)

	info := waitTerminal(t, tm, created.TaskID, 5*time.Second)
	require.Equal(t, protocol.TaskCompleted, info.Status)
	require.NotNil(t, info.ExitCode)
	require.Equal(t, 0, *info.ExitCode)
	require.NotNil(t, info.StartedAt)
	require.NotNil(t, info.FinishedAt)

	stdout := readAllOutput(t, tm, created.TaskID, "stdout")
	stderr := readAllOutput(t, tm, created.TaskID, "stderr")
	require.Equal(t, "out1\nout2\n", stdout)
	require.Equal(t, "err1\n", stderr)

	out, err := tm.GetOutput(created.TaskID, "stdout", 0, 4)
	require.NoError(t, err)
	require.Equal(t, "out1", out.Content)
	require.Equal(t, int64(4), out.NextOffset)
	require.False(t, out.EOF)

	// Non-zero exit is a failed task.
	created, err = tm.CreateTask(ctx, protocol.TaskCreateRequest{Command: `echo boom >&2; exit 7`})
	require.NoError(t, err)
	info = waitTerminal(t, tm, created.TaskID, 5*time.Second)
	require.Equal(t, protocol.TaskFailed, info.Status)
	require.NotNil(t, info.ExitCode)
	require.Equal(t, 7, *info.ExitCode)
	require.Contains(t, readAllOutput(t, tm, created.TaskID, "stderr"), "boom")
}

func TestTaskInputAndInteractivePTY(t *testing.T) {
	tm, _, _ := newTestTaskManager(t, nil)
	ctx := context.Background()

	// Non-interactive stdin pipe.
	created, err := tm.CreateTask(ctx, protocol.TaskCreateRequest{Command: `read line; echo "got:$line"`})
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	in, err := tm.Input(created.TaskID, "hello\n")
	require.NoError(t, err)
	require.Equal(t, 6, in.Written)
	info := waitTerminal(t, tm, created.TaskID, 5*time.Second)
	require.Equal(t, protocol.TaskCompleted, info.Status)
	require.Contains(t, readAllOutput(t, tm, created.TaskID, "stdout"), "got:hello")

	// Interactive PTY.
	created, err = tm.CreateTask(ctx, protocol.TaskCreateRequest{Command: `read -p 'name? ' x; echo "hello-$x"`, Interactive: true})
	require.NoError(t, err)
	time.Sleep(150 * time.Millisecond)
	_, err = tm.Input(created.TaskID, "world\n")
	require.NoError(t, err)
	info = waitTerminal(t, tm, created.TaskID, 5*time.Second)
	require.Equal(t, protocol.TaskCompleted, info.Status)
	out := readAllOutput(t, tm, created.TaskID, "stdout")
	require.Contains(t, out, "hello-world")
	require.True(t, info.Interactive)
}

func TestTaskCancelKillsProcessGroup(t *testing.T) {
	tm, _, _ := newTestTaskManager(t, nil)
	ctx := context.Background()
	created, err := tm.CreateTask(ctx, protocol.TaskCreateRequest{Command: `sleep 30 & echo $!; sleep 30 & echo $!; wait`})
	require.NoError(t, err)

	// Wait for both child PIDs to be printed.
	var pids []int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(pids) < 2 {
		out, err := tm.GetOutput(created.TaskID, "stdout", 0, 1024)
		require.NoError(t, err)
		pids = pids[:0]
		for _, line := range strings.Fields(out.Content) {
			if pid, err := strconv.Atoi(line); err == nil {
				pids = append(pids, pid)
			}
		}
		if len(pids) < 2 {
			time.Sleep(25 * time.Millisecond)
		}
	}
	require.Len(t, pids, 2, "expected two child pids")

	res, err := tm.Cancel(created.TaskID)
	require.NoError(t, err)
	require.Equal(t, protocol.TaskCancelling, res.Status)
	info := waitTerminal(t, tm, created.TaskID, 5*time.Second)
	require.Equal(t, protocol.TaskCancelled, info.Status)
	require.NotNil(t, info.ExitCode)

	// Both children in the process group must be gone.
	for _, pid := range pids {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(pid, 0); err != nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		require.Error(t, syscall.Kill(pid, 0), "child pid %d should be terminated", pid)
	}

	// Cancelling a terminal task is idempotent and returns its final status.
	res, err = tm.Cancel(created.TaskID)
	require.NoError(t, err)
	require.Equal(t, protocol.TaskCancelled, res.Status)

	// Input to a finished task is rejected.
	_, err = tm.Input(created.TaskID, "x")
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
}

func TestTaskTimeout(t *testing.T) {
	tm, _, _ := newTestTaskManager(t, nil)
	ctx := context.Background()
	created, err := tm.CreateTask(ctx, protocol.TaskCreateRequest{Command: `echo start; sleep 30; echo never`, TimeoutMs: 200})
	require.NoError(t, err)
	info := waitTerminal(t, tm, created.TaskID, 5*time.Second)
	require.Equal(t, protocol.TaskTimeout, info.Status)
	require.Contains(t, readAllOutput(t, tm, created.TaskID, "stdout"), "start")
}

func TestTaskTruncationAndPagination(t *testing.T) {
	tm, _, _ := newTestTaskManager(t, func(o *Options) {
		o.OutputSegmentSize = 64
		o.MaxOutputSizeCap = 400
	})
	ctx := context.Background()
	created, err := tm.CreateTask(ctx, protocol.TaskCreateRequest{Command: `for i in $(seq 1 100); do echo "line-$i"; done`, MaxOutputSize: 250})
	require.NoError(t, err)
	info := waitTerminal(t, tm, created.TaskID, 5*time.Second)
	require.Equal(t, protocol.TaskCompleted, info.Status)

	var data strings.Builder
	var offset int64
	lastTruncated := false
	for i := 0; i < 100; i++ {
		out, err := tm.GetOutput(created.TaskID, "stdout", offset, 80)
		require.NoError(t, err)
		data.WriteString(out.Content)
		require.GreaterOrEqual(t, out.NextOffset, offset)
		offset = out.NextOffset
		lastTruncated = out.Truncated
		if out.EOF {
			break
		}
	}
	require.LessOrEqual(t, len(data.String()), 250)
	require.True(t, lastTruncated)
	require.True(t, strings.HasPrefix(data.String(), "line-1\n"))
}

func TestTaskValidationAndResourceLimit(t *testing.T) {
	tm, _, _ := newTestTaskManager(t, func(o *Options) { o.MaxConcurrentTasks = 1 })
	ctx := context.Background()

	_, err := tm.CreateTask(ctx, protocol.TaskCreateRequest{Command: ""})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
	_, err = tm.CreateTask(ctx, protocol.TaskCreateRequest{Type: "other", Command: "true"})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
	_, err = tm.CreateTask(ctx, protocol.TaskCreateRequest{Command: "true", WorkingDir: "relative"})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
	_, err = tm.CreateTask(ctx, protocol.TaskCreateRequest{Command: "true", Environment: map[string]string{"BAD=KEY": "x"}})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	_, err = tm.GetTask("task-missing")
	require.Equal(t, protocol.CodeTaskNotFound, protocol.ErrorCode(err))
	_, err = tm.GetOutput("task-missing", "stdout", 0, 10)
	require.Equal(t, protocol.CodeTaskNotFound, protocol.ErrorCode(err))
	_, err = tm.Cancel("task-missing")
	require.Equal(t, protocol.CodeTaskNotFound, protocol.ErrorCode(err))
	_, err = tm.Input("task-missing", "x")
	require.Equal(t, protocol.CodeTaskNotFound, protocol.ErrorCode(err))

	// Occupy the only task slot.
	first, err := tm.CreateTask(ctx, protocol.TaskCreateRequest{Command: "sleep 2"})
	require.NoError(t, err)
	_, err = tm.CreateTask(ctx, protocol.TaskCreateRequest{Command: "true"})
	require.Equal(t, protocol.CodeResourceLimit, protocol.ErrorCode(err))
	_, _ = tm.Cancel(first.TaskID)
	waitTerminal(t, tm, first.TaskID, 5*time.Second)

	// Invalid stream.
	_, err = tm.GetOutput(first.TaskID, "stdin", 0, 10)
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
}

func TestTaskRecoveryAdoptsVerifiedProcess(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DataDir: dir, AllowedRoots: []string{"/"}, KillGrace: 200 * time.Millisecond, OutputSegmentSize: 64}
	opts.ApplyDefaults()
	db, err := storage.Open(filepath.Join(dir, "data", "remote_tool.db"))
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.Migrate(context.Background(), migrations.FS, "remote"))

	// A process started outside the new TaskManager simulates one that
	// survived an agent restart.
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	identity, err := ProcessIdentity(cmd.Process.Pid)
	require.NoError(t, err)

	taskDir := filepath.Join(dir, "data", "tasks", "task-adopted")
	require.NoError(t, os.MkdirAll(taskDir, 0o700))
	stdoutPath := filepath.Join(taskDir, "stdout.log")
	stderrPath := filepath.Join(taskDir, "stderr.log")
	require.NoError(t, os.WriteFile(stdoutPath, []byte("before-restart\n"), 0o600))
	now := time.Now().UTC().Format(time.RFC3339)
	_, err = db.ExecContext(context.Background(), `INSERT INTO tasks
		(id, type, status, command, shell, working_dir, interactive, pid, process_start_identity, stdout_path, stderr_path, timeout_ms, max_output_size, created_at, started_at)
		VALUES (?, 'shell', 'running', 'sleep 30', '/bin/sh', '/tmp', 0, ?, ?, ?, ?, 60000, 1048576, ?, ?)`,
		"task-adopted", cmd.Process.Pid, identity, stdoutPath, stderrPath, now, now)
	require.NoError(t, err)
	// A second running task whose process does not exist must be marked failed.
	_, err = db.ExecContext(context.Background(), `INSERT INTO tasks
		(id, type, status, command, shell, working_dir, interactive, pid, process_start_identity, stdout_path, stderr_path, timeout_ms, max_output_size, created_at, started_at)
		VALUES ('task-dead', 'shell', 'running', 'true', '/bin/sh', '/tmp', 0, 999999, 'starttime:1', ?, ?, 60000, 1048576, ?, ?)`,
		filepath.Join(taskDir, "dead-out.log"), filepath.Join(taskDir, "dead-err.log"), now, now)
	require.NoError(t, err)
	// A pending task must be marked failed.
	_, err = db.ExecContext(context.Background(), `INSERT INTO tasks
		(id, type, status, command, shell, working_dir, interactive, stdout_path, stderr_path, timeout_ms, max_output_size, created_at)
		VALUES ('task-pending', 'shell', 'pending', 'true', '/bin/sh', '/tmp', 0, ?, ?, 60000, 1048576, ?)`,
		filepath.Join(taskDir, "pending-out.log"), filepath.Join(taskDir, "pending-err.log"), now)
	require.NoError(t, err)

	guard, err := NewPathGuard(opts.AllowedRoots)
	require.NoError(t, err)
	tm, err := NewTaskManager(db, guard, opts, zerolog.Nop())
	require.NoError(t, err)
	defer tm.Close()

	info, err := tm.GetTask("task-adopted")
	require.NoError(t, err)
	require.Equal(t, protocol.TaskRunning, info.Status)
	require.Equal(t, cmd.Process.Pid, info.PID)

	dead, err := tm.GetTask("task-dead")
	require.NoError(t, err)
	require.Equal(t, protocol.TaskFailed, dead.Status)
	require.Contains(t, dead.Error, "process not found after agent restart")

	pending, err := tm.GetTask("task-pending")
	require.NoError(t, err)
	require.Equal(t, protocol.TaskFailed, pending.Status)

	// Output written before the restart is still readable.
	out, err := tm.GetOutput("task-adopted", "stdout", 0, 100)
	require.NoError(t, err)
	require.Equal(t, "before-restart\n", out.Content)
	require.False(t, out.EOF)

	// Cancelling the adopted task terminates its process group.
	res, err := tm.Cancel("task-adopted")
	require.NoError(t, err)
	require.Equal(t, protocol.TaskCancelling, res.Status)
	info = waitTerminal(t, tm, "task-adopted", 5*time.Second)
	require.Equal(t, protocol.TaskCancelled, info.Status)
	require.False(t, ProcessAliveWithIdentity(cmd.Process.Pid, identity))
	_, _ = tm.GetOutput("task-adopted", "stdout", 0, 100)
}
