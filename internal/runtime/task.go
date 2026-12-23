package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"ssh-remote-mcp/internal/storage"
	"ssh-remote-mcp/pkg/protocol"
)

// TaskManager owns asynchronous shell tasks. Task processes run in their own
// process groups and are never bound to an HTTP request context or to the SSH
// tunnel: only explicit cancel, timeout, or the process exiting ends a task.
type TaskManager struct {
	db    *storage.DB
	opts  Options
	guard *PathGuard
	log   zerolog.Logger

	mu       sync.Mutex
	tasks    map[string]*managedTask
	sem      chan struct{}
	closing  bool
	stopCh   chan struct{}
	closeOne sync.Once
}

type managedTask struct {
	tm          *TaskManager
	id          string
	interactive bool
	adopted     bool

	mu               sync.Mutex
	inputMu          sync.Mutex
	status           string
	pid              int
	identity         string
	stdin            io.WriteCloser
	cmd              *exec.Cmd
	stdout           *SegmentWriter
	stderr           *SegmentWriter
	done             chan struct{}
	finalized        bool
	cancelRequested  bool
	timeoutRequested bool
	timer            *time.Timer
	finalStatus      string

	// protected by tm.mu
	slotHeld bool
	released bool
}

type taskRow struct {
	ID              string
	Type            string
	Status          string
	Command         string
	Shell           string
	WorkingDir      string
	Interactive     bool
	PID             int
	Identity        string
	ExitCode        *int
	StdoutPath      string
	StderrPath      string
	Error           string
	TimeoutMs       int64
	MaxOutputSize   int64
	StdoutTruncated bool
	StderrTruncated bool
	CreatedAt       time.Time
	StartedAt       *time.Time
	FinishedAt      *time.Time
}

// NewTaskManager opens the task database (already migrated by the caller),
// recovers tasks from a previous agent run, prunes old tasks and starts the
// periodic pruner.
func NewTaskManager(db *storage.DB, guard *PathGuard, opts Options, log zerolog.Logger) (*TaskManager, error) {
	tm := &TaskManager{
		db:     db,
		opts:   opts,
		guard:  guard,
		log:    log,
		tasks:  make(map[string]*managedTask),
		sem:    make(chan struct{}, opts.MaxConcurrentTasks),
		stopCh: make(chan struct{}),
	}
	if err := os.MkdirAll(filepath.Join(opts.DataDir, "data", "tasks"), 0o700); err != nil {
		return nil, fmt.Errorf("create task data dir: %w", err)
	}
	if err := tm.recoverTasks(); err != nil {
		return nil, fmt.Errorf("recover tasks: %w", err)
	}
	_ = tm.pruneTasks()
	go tm.pruneLoop()
	return tm, nil
}

func (tm *TaskManager) taskDir(id string) string {
	return filepath.Join(tm.opts.DataDir, "data", "tasks", id)
}

func (tm *TaskManager) pruneLoop() {
	interval := 10 * time.Minute
	if tm.opts.TaskRetention > 0 && tm.opts.TaskRetention/4 < interval {
		interval = tm.opts.TaskRetention / 4
		if interval < time.Minute {
			interval = time.Minute
		}
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-tm.stopCh:
			return
		case <-ticker.C:
			_ = tm.pruneTasks()
		}
	}
}

// Close stops background maintenance. Running task processes are left alive
// so they survive an agent restart and can be adopted on the next start.
func (tm *TaskManager) Close() {
	tm.closeOne.Do(func() {
		tm.mu.Lock()
		tm.closing = true
		tm.mu.Unlock()
		close(tm.stopCh)
	})
}

func (tm *TaskManager) get(id string) *managedTask {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.tasks[id]
}

func (tm *TaskManager) acquireSlot() bool {
	select {
	case tm.sem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (tm *TaskManager) releaseTask(t *managedTask) {
	tm.mu.Lock()
	if cur, ok := tm.tasks[t.id]; ok && cur == t {
		delete(tm.tasks, t.id)
	}
	release := t.slotHeld && !t.released
	if release {
		t.released = true
	}
	tm.mu.Unlock()
	if release {
		<-tm.sem
	}
}

// CreateTask starts a new asynchronous shell task.
func (tm *TaskManager) CreateTask(ctx context.Context, req protocol.TaskCreateRequest) (*protocol.TaskCreateData, error) {
	taskType := req.Type
	if taskType == "" {
		taskType = "shell"
	}
	if taskType != "shell" {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "unsupported task type %q (only \"shell\" is supported)", taskType)
	}
	if strings.TrimSpace(req.Command) == "" {
		return nil, protocol.NewAPIError(protocol.CodeInvalidArgument, "command is required")
	}
	shellPath, err := ResolveShell(req.Shell)
	if err != nil {
		return nil, err
	}
	workingDir, err := ResolveWorkingDir(tm.guard, req.WorkingDir)
	if err != nil {
		return nil, err
	}
	env, err := BuildEnv(req.Environment)
	if err != nil {
		return nil, err
	}

	timeout := tm.opts.DefaultTaskTimeout
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}
	if timeout > tm.opts.MaxTaskTimeout {
		timeout = tm.opts.MaxTaskTimeout
	}
	maxOutput := tm.opts.DefaultMaxOutputSize
	if req.MaxOutputSize > 0 {
		maxOutput = req.MaxOutputSize
	}
	if maxOutput > tm.opts.MaxOutputSizeCap {
		maxOutput = tm.opts.MaxOutputSizeCap
	}

	tm.mu.Lock()
	closing := tm.closing
	tm.mu.Unlock()
	if closing {
		return nil, protocol.NewAPIError(protocol.CodeResourceLimit, "agent is shutting down; new tasks are not accepted")
	}
	if !tm.acquireSlot() {
		return nil, protocol.NewAPIErrorf(protocol.CodeResourceLimit,
			"maximum concurrent tasks (%d) reached", tm.opts.MaxConcurrentTasks)
	}
	slotOwned := true
	defer func() {
		if slotOwned {
			<-tm.sem
		}
	}()

	id := "task-" + uuid.NewString()
	dir := tm.taskDir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInternalError, "create task directory: %v", err)
	}
	stdoutPath := filepath.Join(dir, "stdout.log")
	stderrPath := filepath.Join(dir, "stderr.log")
	now := time.Now().UTC()
	row := &taskRow{
		ID:            id,
		Type:          taskType,
		Status:        protocol.TaskPending,
		Command:       req.Command,
		Shell:         shellPath,
		WorkingDir:    workingDir,
		Interactive:   req.Interactive,
		StdoutPath:    stdoutPath,
		StderrPath:    stderrPath,
		TimeoutMs:     timeout.Milliseconds(),
		MaxOutputSize: maxOutput,
		CreatedAt:     now,
	}
	if err := tm.insertRow(ctx, row); err != nil {
		_ = os.RemoveAll(dir)
		return nil, protocol.NewAPIErrorf(protocol.CodeInternalError, "persist task: %v", err)
	}

	t := &managedTask{
		tm:          tm,
		id:          id,
		interactive: req.Interactive,
		status:      protocol.TaskPending,
		done:        make(chan struct{}),
		slotHeld:    true,
	}
	tm.mu.Lock()
	tm.tasks[id] = t
	tm.mu.Unlock()
	slotOwned = false // ownership transferred to t

	var (
		copyDone     chan struct{}
		closeReaders func()
	)

	if req.Interactive {
		proc, err := StartInteractive(shellPath, req.Command, workingDir, env)
		if err != nil {
			tm.failToStart(t, row, fmt.Errorf("start shell: %w", err))
			return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "start shell: %v", err)
		}
		writer, err := NewSegmentWriter(stdoutPath, tm.opts.OutputSegmentSize, maxOutput)
		if err != nil {
			_ = proc.Cmd.Process.Kill()
			tm.failToStart(t, row, fmt.Errorf("open stdout: %w", err))
			return nil, protocol.NewAPIErrorf(protocol.CodeInternalError, "open stdout: %v", err)
		}
		t.mu.Lock()
		t.cmd = proc.Cmd
		t.pid = proc.PID
		t.stdin = proc.PTY
		t.stdout = writer
		t.mu.Unlock()
		done := make(chan struct{})
		var once sync.Once
		closeReaders = func() {
			once.Do(func() { _ = proc.PTY.Close() })
		}
		go func() {
			_, _ = io.Copy(writer, proc.PTY)
			close(done)
		}()
		copyDone = done
		go tm.supervise(t, proc.Cmd, copyDone, closeReaders)
	} else {
		proc, err := StartNonInteractive(shellPath, req.Command, workingDir, env)
		if err != nil {
			tm.failToStart(t, row, fmt.Errorf("start shell: %w", err))
			return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "start shell: %v", err)
		}
		stdoutW, err := NewSegmentWriter(stdoutPath, tm.opts.OutputSegmentSize, maxOutput)
		if err != nil {
			_ = proc.Cmd.Process.Kill()
			tm.failToStart(t, row, fmt.Errorf("open stdout: %w", err))
			return nil, protocol.NewAPIErrorf(protocol.CodeInternalError, "open stdout: %v", err)
		}
		stderrW, err := NewSegmentWriter(stderrPath, tm.opts.OutputSegmentSize, maxOutput)
		if err != nil {
			_ = proc.Cmd.Process.Kill()
			_ = stdoutW.Close()
			tm.failToStart(t, row, fmt.Errorf("open stderr: %w", err))
			return nil, protocol.NewAPIErrorf(protocol.CodeInternalError, "open stderr: %v", err)
		}
		t.mu.Lock()
		t.cmd = proc.Cmd
		t.pid = proc.PID
		t.stdin = proc.Stdin
		t.stdout = stdoutW
		t.stderr = stderrW
		t.mu.Unlock()
		var copyWG sync.WaitGroup
		copyWG.Add(2)
		go func() {
			defer copyWG.Done()
			_, _ = io.Copy(stdoutW, proc.StdoutR)
		}()
		go func() {
			defer copyWG.Done()
			_, _ = io.Copy(stderrW, proc.StderrR)
		}()
		done := make(chan struct{})
		go func() {
			copyWG.Wait()
			close(done)
		}()
		copyDone = done
		var once sync.Once
		closeReaders = func() {
			once.Do(func() {
				_ = proc.StdoutR.Close()
				_ = proc.StderrR.Close()
			})
		}
		go tm.supervise(t, proc.Cmd, copyDone, closeReaders)
	}

	identity, _ := ProcessIdentity(t.pid)
	startedAt := time.Now().UTC()
	if err := tm.markRunning(ctx, id, t.pid, identity, startedAt); err != nil {
		tm.log.Warn().Err(err).Str("task_id", id).Msg("persist task start state failed")
	}
	t.mu.Lock()
	t.status = protocol.TaskRunning
	t.identity = identity
	t.mu.Unlock()
	tm.recordEvent(id, protocol.EventTaskStarted, map[string]any{"pid": t.pid})

	if timeout > 0 {
		t.mu.Lock()
		t.timer = time.AfterFunc(timeout, func() { tm.handleTimeout(t) })
		t.mu.Unlock()
	}
	return &protocol.TaskCreateData{TaskID: id, Status: protocol.TaskRunning}, nil
}

func (tm *TaskManager) failToStart(t *managedTask, row *taskRow, cause error) {
	t.mu.Lock()
	t.finalized = true
	t.status = protocol.TaskFailed
	t.mu.Unlock()
	now := time.Now().UTC()
	_ = tm.finalizeRow(row.ID, protocol.TaskFailed, nil, now, cause.Error(), false, false)
	tm.recordEvent(row.ID, protocol.EventTaskFailed, map[string]any{"error": cause.Error()})
	close(t.done)
	tm.releaseTask(t)
}

func (tm *TaskManager) supervise(t *managedTask, cmd *exec.Cmd, copyDone <-chan struct{}, closeReaders func()) {
	waitErr := cmd.Wait()
	select {
	case <-copyDone:
	case <-time.After(500 * time.Millisecond):
		closeReaders()
		select {
		case <-copyDone:
		case <-time.After(500 * time.Millisecond):
		}
	}
	closeReaders()
	tm.finalizeTask(t, waitErr)
}

func (tm *TaskManager) finalizeTask(t *managedTask, waitErr error) {
	t.mu.Lock()
	if t.finalized {
		t.mu.Unlock()
		return
	}
	t.finalized = true
	status := protocol.TaskCompleted
	errMsg := ""
	switch {
	case t.cancelRequested:
		status = protocol.TaskCancelled
		errMsg = "task cancelled"
	case t.timeoutRequested:
		status = protocol.TaskTimeout
		errMsg = "task timed out"
	case waitErr != nil:
		status = protocol.TaskFailed
		errMsg = waitErr.Error()
	}
	var exitPtr *int
	if !t.adopted {
		code := ExitCodeFromErr(waitErr)
		if code >= 0 {
			exitPtr = &code
		}
	}
	if t.timer != nil {
		t.timer.Stop()
	}
	stdoutTrunc := t.stdout != nil && t.stdout.Truncated()
	stderrTrunc := t.stderr != nil && t.stderr.Truncated()
	if t.stdout != nil {
		_ = t.stdout.Close()
	}
	if t.stderr != nil {
		_ = t.stderr.Close()
	}
	if t.stdin != nil {
		_ = t.stdin.Close()
	}
	t.status = status
	t.finalStatus = status
	pid := t.pid
	t.mu.Unlock()

	finished := time.Now().UTC()
	_ = tm.finalizeRow(t.id, status, exitPtr, finished, errMsg, stdoutTrunc, stderrTrunc)
	eventType := protocol.EventTaskCompleted
	switch status {
	case protocol.TaskFailed:
		eventType = protocol.EventTaskFailed
	case protocol.TaskCancelled:
		eventType = protocol.EventTaskCancelled
	case protocol.TaskTimeout:
		eventType = protocol.EventTaskTimeout
	}
	payload := map[string]any{"status": status, "pid": pid}
	if exitPtr != nil {
		payload["exit_code"] = *exitPtr
	}
	if errMsg != "" {
		payload["error"] = errMsg
	}
	tm.recordEvent(t.id, eventType, payload)
	if stdoutTrunc || stderrTrunc {
		tm.recordEvent(t.id, protocol.EventTaskOutputTruncate, map[string]any{
			"stdout_truncated": stdoutTrunc,
			"stderr_truncated": stderrTrunc,
		})
	}
	close(t.done)
	tm.releaseTask(t)
}

func (tm *TaskManager) handleTimeout(t *managedTask) {
	t.mu.Lock()
	if t.finalized || t.timeoutRequested {
		t.mu.Unlock()
		return
	}
	t.timeoutRequested = true
	pid := t.pid
	t.mu.Unlock()
	go TerminateProcessGroup(pid, tm.opts.KillGrace, t.done)
}

// Cancel requests cancellation of a task, terminating its whole process group.
func (tm *TaskManager) Cancel(id string) (*protocol.TaskCancelData, error) {
	t := tm.get(id)
	if t == nil {
		row, err := tm.getRow(id)
		if err != nil {
			return nil, tm.mapRowErr(err)
		}
		if protocol.IsTerminalTaskStatus(row.Status) {
			return &protocol.TaskCancelData{TaskID: id, Status: row.Status}, nil
		}
		// A non-terminal row without an in-memory task can only be left over
		// from a shutdown in progress; terminate the recorded process if alive.
		if row.PID > 1 && ProcessAliveWithIdentity(row.PID, row.Identity) {
			_ = KillProcessGroup(row.PID, syscall.SIGTERM)
		}
		now := time.Now().UTC()
		_ = tm.finalizeRow(id, protocol.TaskCancelled, nil, now, "task cancelled", row.StdoutTruncated, row.StderrTruncated)
		return &protocol.TaskCancelData{TaskID: id, Status: protocol.TaskCancelled}, nil
	}
	t.mu.Lock()
	if t.finalized {
		status := t.finalStatus
		t.mu.Unlock()
		return &protocol.TaskCancelData{TaskID: id, Status: status}, nil
	}
	if t.cancelRequested {
		t.mu.Unlock()
		return &protocol.TaskCancelData{TaskID: id, Status: protocol.TaskCancelling}, nil
	}
	t.cancelRequested = true
	t.status = protocol.TaskCancelling
	pid := t.pid
	t.mu.Unlock()

	_ = tm.updateStatus(id, protocol.TaskCancelling)
	tm.recordEvent(id, "task.cancelling", map[string]any{"pid": pid})
	go TerminateProcessGroup(pid, tm.opts.KillGrace, t.done)
	return &protocol.TaskCancelData{TaskID: id, Status: protocol.TaskCancelling}, nil
}

// Input writes data to a running task's stdin.
func (tm *TaskManager) Input(id, data string) (*protocol.TaskInputData, error) {
	t := tm.get(id)
	if t == nil {
		row, err := tm.getRow(id)
		if err != nil {
			return nil, tm.mapRowErr(err)
		}
		if protocol.IsTerminalTaskStatus(row.Status) {
			return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "task %s is already %s", id, row.Status)
		}
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "task %s stdin is not available", id)
	}
	t.mu.Lock()
	if t.finalized || (t.status != protocol.TaskRunning && t.status != protocol.TaskPending) {
		status := t.status
		t.mu.Unlock()
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "task %s is not running (status %s)", id, status)
	}
	in := t.stdin
	adopted := t.adopted
	t.mu.Unlock()
	if adopted || in == nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "task %s stdin is not available", id)
	}
	t.inputMu.Lock()
	defer t.inputMu.Unlock()
	n, err := in.Write([]byte(data))
	if err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "write task stdin: %v", err)
	}
	return &protocol.TaskInputData{TaskID: id, Written: n}, nil
}

// GetTask returns the persisted state of a task.
func (tm *TaskManager) GetTask(id string) (*protocol.TaskInfo, error) {
	row, err := tm.getRow(id)
	if err != nil {
		return nil, tm.mapRowErr(err)
	}
	return row.toInfo(), nil
}

// ListTasks returns recent tasks, newest first.
func (tm *TaskManager) ListTasks(limit int) ([]protocol.TaskInfo, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := tm.db.QueryContext(context.Background(), taskSelectColumns+` FROM tasks ORDER BY created_at DESC, rowid DESC LIMIT ?`, limit)
	if err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInternalError, "list tasks: %v", err)
	}
	defer rows.Close()
	out := []protocol.TaskInfo{}
	for rows.Next() {
		row, err := scanTaskRow(rows)
		if err != nil {
			return nil, protocol.NewAPIErrorf(protocol.CodeInternalError, "scan task: %v", err)
		}
		out = append(out, *row.toInfo())
	}
	return out, rows.Err()
}

// GetOutput reads a byte range of a task's stdout or stderr stream.
func (tm *TaskManager) GetOutput(id, stream string, offset, limit int64) (*protocol.TaskOutputData, error) {
	if stream == "" {
		stream = "stdout"
	}
	if stream != "stdout" && stream != "stderr" {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "stream must be \"stdout\" or \"stderr\", got %q", stream)
	}
	if offset < 0 {
		return nil, protocol.NewAPIError(protocol.CodeInvalidArgument, "offset must be >= 0")
	}
	if limit <= 0 {
		limit = 64 << 10
	}
	if limit > tm.opts.MaxOutputReadSize {
		limit = tm.opts.MaxOutputReadSize
	}
	row, err := tm.getRow(id)
	if err != nil {
		return nil, tm.mapRowErr(err)
	}
	base := row.StdoutPath
	truncated := row.StdoutTruncated
	if stream == "stderr" {
		base = row.StderrPath
		truncated = row.StderrTruncated
	}
	if base == "" {
		base = filepath.Join(tm.taskDir(id), stream+".log")
	}
	reader := NewOutputReader(base, tm.opts.OutputSegmentSize)
	data, next, total, err := reader.Read(offset, limit)
	if err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInternalError, "read task output: %v", err)
	}
	eof := next >= total && protocol.IsTerminalTaskStatus(row.Status)
	if t := tm.get(id); t != nil {
		t.mu.Lock()
		if !t.finalized {
			eof = false
		}
		t.mu.Unlock()
		t.mu.Lock()
		var writer *SegmentWriter
		if stream == "stdout" {
			writer = t.stdout
		} else {
			writer = t.stderr
		}
		t.mu.Unlock()
		if writer != nil {
			truncated = writer.Truncated()
		}
	}
	return &protocol.TaskOutputData{
		TaskID:     id,
		Stream:     stream,
		Offset:     offset,
		NextOffset: next,
		Content:    string(data),
		EOF:        eof,
		Truncated:  truncated,
	}, nil
}

func (tm *TaskManager) mapRowErr(err error) error {
	if errors.Is(err, storage.ErrNotFound) {
		return protocol.NewAPIError(protocol.CodeTaskNotFound, "task not found")
	}
	return protocol.NewAPIErrorf(protocol.CodeInternalError, "load task: %v", err)
}

const taskSelectColumns = `SELECT id, type, status, COALESCE(command, ''), COALESCE(shell, ''),
	COALESCE(working_dir, ''), interactive, COALESCE(pid, 0), COALESCE(process_start_identity, ''),
	exit_code, COALESCE(stdout_path, ''), COALESCE(stderr_path, ''), COALESCE(error, ''),
	timeout_ms, max_output_size, stdout_truncated, stderr_truncated, created_at, started_at, finished_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTaskRow(sc rowScanner) (*taskRow, error) {
	var r taskRow
	var interactive, stdoutTrunc, stderrTrunc int
	var exitCode sql.NullInt64
	var created string
	var started, finished sql.NullString
	err := sc.Scan(&r.ID, &r.Type, &r.Status, &r.Command, &r.Shell, &r.WorkingDir, &interactive,
		&r.PID, &r.Identity, &exitCode, &r.StdoutPath, &r.StderrPath, &r.Error,
		&r.TimeoutMs, &r.MaxOutputSize, &stdoutTrunc, &stderrTrunc, &created, &started, &finished)
	if err != nil {
		return nil, err
	}
	r.Interactive = interactive != 0
	r.StdoutTruncated = stdoutTrunc != 0
	r.StderrTruncated = stderrTrunc != 0
	if exitCode.Valid {
		v := int(exitCode.Int64)
		r.ExitCode = &v
	}
	r.CreatedAt = parseDBTime(created)
	if started.Valid && started.String != "" {
		if t := parseDBTime(started.String); !t.IsZero() {
			r.StartedAt = &t
		}
	}
	if finished.Valid && finished.String != "" {
		if t := parseDBTime(finished.String); !t.IsZero() {
			r.FinishedAt = &t
		}
	}
	return &r, nil
}

func (r *taskRow) toInfo() *protocol.TaskInfo {
	info := &protocol.TaskInfo{
		TaskID:      r.ID,
		Type:        r.Type,
		Status:      r.Status,
		Command:     r.Command,
		WorkingDir:  r.WorkingDir,
		PID:         r.PID,
		ExitCode:    r.ExitCode,
		CreatedAt:   r.CreatedAt.UTC().Format(time.RFC3339),
		StartedAt:   protocol.FormatTimePtr(r.StartedAt),
		FinishedAt:  protocol.FormatTimePtr(r.FinishedAt),
		TimeoutMs:   r.TimeoutMs,
		Interactive: r.Interactive,
		Error:       r.Error,
	}
	return info
}

func parseDBTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	for _, layout := range []string{"2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func (tm *TaskManager) insertRow(ctx context.Context, r *taskRow) error {
	interactive := 0
	if r.Interactive {
		interactive = 1
	}
	_, err := tm.db.ExecContext(ctx, `INSERT INTO tasks
		(id, type, status, command, shell, working_dir, environment, interactive, pid, process_start_identity,
		 exit_code, stdout_path, stderr_path, error, timeout_ms, max_output_size, stdout_truncated, stderr_truncated,
		 created_at, started_at, finished_at)
		VALUES (?, ?, ?, ?, ?, ?, NULL, ?, NULL, '', NULL, ?, ?, '', ?, ?, 0, 0, ?, NULL, NULL)`,
		r.ID, r.Type, r.Status, r.Command, r.Shell, r.WorkingDir, interactive,
		r.StdoutPath, r.StderrPath, r.TimeoutMs, r.MaxOutputSize, r.CreatedAt.UTC().Format(time.RFC3339))
	return err
}

func (tm *TaskManager) markRunning(ctx context.Context, id string, pid int, identity string, startedAt time.Time) error {
	_, err := tm.db.ExecContext(ctx, `UPDATE tasks SET status = ?, pid = ?, process_start_identity = ?, started_at = ? WHERE id = ?`,
		protocol.TaskRunning, pid, identity, startedAt.UTC().Format(time.RFC3339), id)
	return err
}

func (tm *TaskManager) updateStatus(id, status string) error {
	_, err := tm.db.ExecContext(context.Background(), `UPDATE tasks SET status = ? WHERE id = ?`, status, id)
	return err
}

func (tm *TaskManager) finalizeRow(id, status string, exitCode *int, finished time.Time, errMsg string, stdoutTrunc, stderrTrunc bool) error {
	var exitVal any
	if exitCode != nil {
		exitVal = *exitCode
	}
	var errVal any
	if errMsg != "" {
		errVal = errMsg
	}
	st, se := 0, 0
	if stdoutTrunc {
		st = 1
	}
	if stderrTrunc {
		se = 1
	}
	_, err := tm.db.ExecContext(context.Background(), `UPDATE tasks SET status = ?, exit_code = ?, finished_at = ?, error = ?,
		stdout_truncated = ?, stderr_truncated = ? WHERE id = ?`,
		status, exitVal, finished.UTC().Format(time.RFC3339), errVal, st, se, id)
	return err
}

func (tm *TaskManager) getRow(id string) (*taskRow, error) {
	row := tm.db.QueryRowContext(context.Background(), taskSelectColumns+` FROM tasks WHERE id = ?`, id)
	r, err := scanTaskRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, storage.ErrNotFound
	}
	return r, err
}

func (tm *TaskManager) recordEvent(taskID, eventType string, payload map[string]any) {
	var raw any
	if payload != nil {
		if b, err := json.Marshal(payload); err == nil {
			raw = string(b)
		}
	}
	_, _ = tm.db.ExecContext(context.Background(),
		`INSERT INTO task_events(task_id, event_type, payload, created_at) VALUES(?, ?, ?, ?)`,
		taskID, eventType, raw, time.Now().UTC().Format(time.RFC3339))
}

func (tm *TaskManager) recoverTasks() error {
	rows, err := tm.db.QueryContext(context.Background(), taskSelectColumns+` FROM tasks WHERE status IN (?, ?, ?) ORDER BY created_at`,
		protocol.TaskPending, protocol.TaskRunning, protocol.TaskCancelling)
	if err != nil {
		return err
	}
	var pending []*taskRow
	for rows.Next() {
		r, err := scanTaskRow(rows)
		if err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	now := time.Now().UTC()
	for _, row := range pending {
		switch row.Status {
		case protocol.TaskPending:
			_ = tm.finalizeRow(row.ID, protocol.TaskFailed, nil, now, "agent restarted before task started", false, false)
			tm.recordEvent(row.ID, protocol.EventTaskFailed, map[string]any{"error": "agent restarted before task started"})
		case protocol.TaskCancelling:
			if row.PID > 1 && ProcessAliveWithIdentity(row.PID, row.Identity) {
				tm.adoptTask(row, true, now)
			} else {
				_ = tm.finalizeRow(row.ID, protocol.TaskCancelled, nil, now, "task cancelled", row.StdoutTruncated, row.StderrTruncated)
				tm.recordEvent(row.ID, protocol.EventTaskCancelled, map[string]any{"status": protocol.TaskCancelled})
			}
		case protocol.TaskRunning:
			if row.PID > 1 && ProcessAliveWithIdentity(row.PID, row.Identity) {
				tm.adoptTask(row, false, now)
			} else {
				msg := "process not found after agent restart"
				_ = tm.finalizeRow(row.ID, protocol.TaskFailed, nil, now, msg, row.StdoutTruncated, row.StderrTruncated)
				tm.recordEvent(row.ID, protocol.EventTaskFailed, map[string]any{"error": msg})
			}
		}
	}
	return nil
}

// adoptTask attaches a monitor to a task process that survived an agent
// restart. The process identity (start time) has already been verified.
func (tm *TaskManager) adoptTask(row *taskRow, cancelling bool, now time.Time) {
	t := &managedTask{
		tm:              tm,
		id:              row.ID,
		interactive:     row.Interactive,
		adopted:         true,
		status:          row.Status,
		pid:             row.PID,
		identity:        row.Identity,
		done:            make(chan struct{}),
		cancelRequested: cancelling,
		slotHeld:        tm.acquireSlot(),
	}
	tm.mu.Lock()
	tm.tasks[row.ID] = t
	tm.mu.Unlock()
	tm.recordEvent(row.ID, "task.recovered", map[string]any{"pid": row.PID, "status": row.Status})
	go tm.monitorAdopted(t, row, now)
}

func (tm *TaskManager) monitorAdopted(t *managedTask, row *taskRow, adoptedAt time.Time) {
	t.mu.Lock()
	cancelRequested := t.cancelRequested
	t.mu.Unlock()
	if cancelRequested {
		go TerminateProcessGroup(t.pid, tm.opts.KillGrace, t.done)
	}
	var timeoutCh <-chan time.Time
	if row.TimeoutMs > 0 {
		start := row.CreatedAt
		if row.StartedAt != nil {
			start = *row.StartedAt
		}
		remaining := time.Until(start.Add(time.Duration(row.TimeoutMs) * time.Millisecond))
		if remaining <= 0 {
			t.mu.Lock()
			if !t.finalized && !t.cancelRequested {
				t.timeoutRequested = true
			}
			t.mu.Unlock()
			go TerminateProcessGroup(t.pid, tm.opts.KillGrace, t.done)
		} else {
			timer := time.NewTimer(remaining)
			defer timer.Stop()
			timeoutCh = timer.C
		}
	}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-tm.stopCh:
			return
		case <-t.done:
			return
		case <-timeoutCh:
			t.mu.Lock()
			if !t.finalized && !t.cancelRequested {
				t.timeoutRequested = true
			}
			t.mu.Unlock()
			timeoutCh = nil
			go TerminateProcessGroup(t.pid, tm.opts.KillGrace, t.done)
		case <-ticker.C:
			if !ProcessAliveWithIdentity(t.pid, t.identity) {
				tm.finalizeTask(t, errors.New("process exited while the agent was restarted; exit code unknown"))
				return
			}
		}
	}
}

// pruneTasks removes expired terminal tasks and enforces the retained task
// count cap, deleting their output directories as well.
func (tm *TaskManager) pruneTasks() error {
	ctx := context.Background()
	cutoff := time.Now().UTC().Add(-tm.opts.TaskRetention)
	rows, err := tm.db.QueryContext(ctx, `SELECT id FROM tasks WHERE finished_at IS NOT NULL AND finished_at < ?`, cutoff.UTC().Format(time.RFC3339))
	if err != nil {
		return err
	}
	var expired []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			expired = append(expired, id)
		}
	}
	rows.Close()

	// Enforce max retained count over terminal tasks, keeping the newest.
	rows, err = tm.db.QueryContext(ctx, `SELECT id FROM tasks WHERE finished_at IS NOT NULL
		ORDER BY finished_at DESC, rowid DESC LIMIT -1 OFFSET ?`, tm.opts.MaxTasksRetained)
	if err == nil {
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err == nil {
				expired = append(expired, id)
			}
		}
		rows.Close()
	}
	for _, id := range expired {
		if tm.get(id) != nil {
			continue
		}
		if _, err := tm.db.ExecContext(ctx, `DELETE FROM tasks WHERE id = ?`, id); err != nil {
			continue
		}
		_ = os.RemoveAll(tm.taskDir(id))
	}
	return nil
}
