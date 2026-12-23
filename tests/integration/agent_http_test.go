package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/internal/agentapi"
	"ssh-remote-mcp/internal/remote"
	"ssh-remote-mcp/internal/runtime"
	"ssh-remote-mcp/internal/storage"
	"ssh-remote-mcp/internal/tools"
	"ssh-remote-mcp/migrations"
	"ssh-remote-mcp/pkg/protocol"
)

const testAgentToken = "integration-test-agent-token"

type agentFixture struct {
	server *httptest.Server
	client *remote.Client
	base   string
	root   string
	opts   runtime.Options
}

// startAgentFixture starts the real agent HTTP stack (runtime, native tools,
// task manager and agentapi) on a real local HTTP listener.
func startAgentFixture(t *testing.T, mutate func(*runtime.Options)) *agentFixture {
	t.Helper()
	root := t.TempDir()
	workRoot := filepath.Join(root, "work")
	require.NoError(t, os.MkdirAll(workRoot, 0o755))
	opts := runtime.Options{
		DataDir:            filepath.Join(root, "data"),
		AllowedRoots:       []string{workRoot},
		OutputSegmentSize:  128,
		KillGrace:          250 * time.Millisecond,
		MaxConcurrentTasks: 4,
		MaxConcurrentTools: 4,
		MaxOutputReadSize:  512,
	}
	opts.ApplyDefaults()
	if mutate != nil {
		mutate(&opts)
	}
	db, err := storage.Open(filepath.Join(opts.DataDir, "remote_tool.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.Migrate(context.Background(), migrations.FS, "remote"))
	guard, err := runtime.NewPathGuard(opts.AllowedRoots)
	require.NoError(t, err)
	reg := runtime.NewRegistry()
	require.NoError(t, tools.RegisterAll(reg, guard))
	executor := runtime.NewExecutor(reg, guard, opts)
	shells := runtime.NewShellExecutor(guard, opts)
	tasks, err := runtime.NewTaskManager(db, guard, opts, zerolog.Nop())
	require.NoError(t, err)
	t.Cleanup(tasks.Close)
	api := agentapi.New(agentapi.Options{
		Token: testAgentToken, DataDir: opts.DataDir, Listen: "127.0.0.1:0", MaxBodyBytes: 1 << 20, Runtime: opts,
	}, reg, executor, shells, tasks, zerolog.Nop())
	ts := httptest.NewServer(api.Handler())
	t.Cleanup(ts.Close)
	return &agentFixture{
		server: ts, client: remote.NewClient(8 << 20), base: ts.URL + "/api/v1", root: workRoot, opts: opts,
	}
}

func rawRequest(t *testing.T, method, url, token string, body []byte, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	require.NoError(t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, data
}

func parseEnvelope(t *testing.T, data []byte) protocol.Response {
	t.Helper()
	var env protocol.Response
	require.NoError(t, json.Unmarshal(data, &env), string(data))
	return env
}

func TestAgentAPIAuthenticationAndEnvelope(t *testing.T) {
	f := startAgentFixture(t, nil)

	// Missing token.
	resp, data := rawRequest(t, http.MethodGet, f.base+"/health", "", nil, map[string]string{"X-Request-ID": "req-test-1"})
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	require.Equal(t, "req-test-1", resp.Header.Get("X-Request-ID"))
	env := parseEnvelope(t, data)
	require.False(t, env.Success)
	require.True(t, len(env.Data) == 0 || string(env.Data) == "null")
	require.NotNil(t, env.Error)
	require.Equal(t, protocol.CodeUnauthorized, env.Error.Code)
	require.Equal(t, "req-test-1", env.RequestID)

	// Wrong token.
	resp, data = rawRequest(t, http.MethodGet, f.base+"/health", "wrong-token", nil, nil)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	require.Equal(t, protocol.CodeUnauthorized, parseEnvelope(t, data).Error.Code)

	// Correct token: health.
	resp, data = rawRequest(t, http.MethodGet, f.base+"/health", testAgentToken, nil, map[string]string{"X-Request-ID": "req-test-2"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	env = parseEnvelope(t, data)
	require.True(t, env.Success)
	require.Equal(t, "req-test-2", env.RequestID)
	var health protocol.HealthData
	require.NoError(t, env.DecodeData(&health))
	require.Equal(t, "ok", health.Status)
	require.Equal(t, "0.1.0", health.Version)
	require.Equal(t, protocol.ProtocolVersion, health.ProtocolVersion)
	require.Equal(t, "v1", health.APIVersion)
	require.Equal(t, "linux", health.OS)
	require.Greater(t, health.PID, 0)

	// Info.
	info, err := f.client.Info(context.Background(), f.base, testAgentToken)
	require.NoError(t, err)
	require.Equal(t, "ok", info.Agent.Status)
	require.NotEmpty(t, info.System.Hostname)
	require.Equal(t, f.opts.DataDir, info.DataDir)
	require.Contains(t, info.Capabilities, "async_tasks")
	require.Equal(t, float64(4), info.Limits["max_concurrent_tasks"])

	// Tools list.
	defs, err := f.client.Tools(context.Background(), f.base, testAgentToken)
	require.NoError(t, err)
	names := map[string]bool{}
	for _, d := range defs {
		names[d.Name] = true
		require.NotEmpty(t, d.Description)
		require.NotEmpty(t, d.InputSchema)
	}
	require.Len(t, defs, 13)
	for _, n := range []string{"grep", "find", "read_file", "write_file", "edit_file", "list_dir", "file_stat", "ps", "kill", "system_info", "disk_usage", "git_status", "git_diff"} {
		require.True(t, names[n], "missing tool %s", n)
	}

	// Unknown route / method errors still use the envelope.
	resp, data = rawRequest(t, http.MethodGet, f.base+"/nope", testAgentToken, nil, nil)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.False(t, parseEnvelope(t, data).Success)
	resp, data = rawRequest(t, http.MethodDelete, f.base+"/health", testAgentToken, nil, nil)
	require.False(t, parseEnvelope(t, data).Success)

	// Invalid JSON and oversized bodies.
	resp, data = rawRequest(t, http.MethodPost, f.base+"/tools/execute", testAgentToken, []byte(`{bad`), nil)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Equal(t, protocol.CodeInvalidArgument, parseEnvelope(t, data).Error.Code)

	big := []byte(`{"command":"` + strings.Repeat("x", 2<<20) + `"}`)
	resp, data = rawRequest(t, http.MethodPost, f.base+"/shell/execute", testAgentToken, big, nil)
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	require.Equal(t, protocol.CodeResourceLimit, parseEnvelope(t, data).Error.Code)
}

func TestAgentAPINativeToolsAndShell(t *testing.T) {
	f := startAgentFixture(t, nil)
	ctx := context.Background()

	logPath := filepath.Join(f.root, "app.log")
	writeData, err := f.client.ExecuteTool(ctx, f.base, testAgentToken, protocol.ToolExecuteRequest{
		RequestID: "req-write-1", Tool: "write_file",
		Arguments: json.RawMessage(`{"path":"` + logPath + `","content":"INFO ok\nERROR one\nERROR two\n","mode":"0640"}`),
	})
	require.NoError(t, err)
	require.Equal(t, "write_file", writeData.Tool)
	require.Equal(t, 0, writeData.ExitCode)
	require.Contains(t, string(writeData.Result), `"bytes_written":28`)

	// Response request_id mirrors body request_id.
	resp, raw := rawRequest(t, http.MethodPost, f.base+"/tools/execute", testAgentToken,
		[]byte(`{"request_id":"req-body-id","tool":"grep","arguments":{"pattern":"ERROR","path":"`+f.root+`"}}`), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	env := parseEnvelope(t, raw)
	require.Equal(t, "req-body-id", env.RequestID)
	var grepData protocol.ToolExecuteData
	require.NoError(t, env.DecodeData(&grepData))
	var grepRes struct {
		Matches []struct {
			File    string `json:"file"`
			Line    int    `json:"line"`
			Content string `json:"content"`
		} `json:"matches"`
		Total     int  `json:"total"`
		Truncated bool `json:"truncated"`
	}
	require.NoError(t, json.Unmarshal(grepData.Result, &grepRes))
	require.Equal(t, 2, grepRes.Total)
	require.Equal(t, logPath, grepRes.Matches[0].File)
	require.Equal(t, 2, grepRes.Matches[0].Line)
	require.Equal(t, "ERROR one", grepRes.Matches[0].Content)

	// Invalid tool and invalid arguments.
	_, err = f.client.ExecuteTool(ctx, f.base, testAgentToken, protocol.ToolExecuteRequest{Tool: "nope"})
	require.Equal(t, protocol.CodeToolNotFound, protocol.ErrorCode(err))
	_, err = f.client.ExecuteTool(ctx, f.base, testAgentToken, protocol.ToolExecuteRequest{Tool: "grep", Arguments: json.RawMessage(`{"pattern":"x"}`)})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	// Path outside allowed roots is denied by the real HTTP path.
	_, err = f.client.ExecuteTool(ctx, f.base, testAgentToken, protocol.ToolExecuteRequest{
		Tool: "read_file", Arguments: json.RawMessage(`{"path":"/etc/passwd"}`),
	})
	require.Equal(t, protocol.CodePermissionDenied, protocol.ErrorCode(err))

	// Sync shell success with non-zero exit code.
	shellRes, err := f.client.ShellExecute(ctx, f.base, testAgentToken, protocol.ShellRequest{
		Command: `printf 'out\n'; printf 'err\n' >&2; exit 5`,
	})
	require.NoError(t, err)
	require.Equal(t, 5, shellRes.ExitCode)
	require.Equal(t, "out\n", shellRes.Stdout)
	require.Equal(t, "err\n", shellRes.Stderr)
	require.False(t, shellRes.TimedOut)

	// Sync shell timeout returns TASK_TIMEOUT with partial output details.
	_, err = f.client.ShellExecute(ctx, f.base, testAgentToken, protocol.ShellRequest{
		Command: `echo partial; sleep 10 & sleep 10 & wait`, TimeoutMs: 200,
	})
	var apiErr *protocol.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, protocol.CodeTaskTimeout, apiErr.Code)
	require.Contains(t, apiErr.Details["stdout"], "partial")

	// Sync shell rejects interactive mode.
	_, err = f.client.ShellExecute(ctx, f.base, testAgentToken, protocol.ShellRequest{Command: "true", Interactive: true})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
}

func TestAgentAPITasksOverHTTP(t *testing.T) {
	f := startAgentFixture(t, nil)
	ctx := context.Background()

	// Async task with stdout/stderr separation.
	created, err := f.client.CreateTask(ctx, f.base, testAgentToken, protocol.TaskCreateRequest{
		Command: `echo out1; echo err1 >&2; sleep 0.1; echo out2`,
	})
	require.NoError(t, err)
	require.Equal(t, protocol.TaskRunning, created.Status)
	taskID := created.TaskID
	require.True(t, strings.HasPrefix(taskID, "task-"))

	info := waitTaskTerminal(t, f, taskID)
	require.Equal(t, protocol.TaskCompleted, info.Status)
	require.NotNil(t, info.ExitCode)
	require.Equal(t, 0, *info.ExitCode)

	out, err := f.client.GetTaskOutput(ctx, f.base, testAgentToken, taskID, "stdout", 0, 1024)
	require.NoError(t, err)
	require.Equal(t, "out1\nout2\n", out.Content)
	require.True(t, out.EOF)
	require.False(t, out.Truncated)

	// Paginated read with a small limit.
	page1, err := f.client.GetTaskOutput(ctx, f.base, testAgentToken, taskID, "stdout", 0, 4)
	require.NoError(t, err)
	require.Equal(t, "out1", page1.Content)
	require.Equal(t, int64(4), page1.NextOffset)
	require.False(t, page1.EOF)
	page2, err := f.client.GetTaskOutput(ctx, f.base, testAgentToken, taskID, "stdout", page1.NextOffset, 1024)
	require.NoError(t, err)
	require.Equal(t, "\nout2\n", page2.Content)
	require.True(t, page2.EOF)

	errOut, err := f.client.GetTaskOutput(ctx, f.base, testAgentToken, taskID, "stderr", 0, 1024)
	require.NoError(t, err)
	require.Equal(t, "err1\n", errOut.Content)

	// stdin input to a running task.
	created, err = f.client.CreateTask(ctx, f.base, testAgentToken, protocol.TaskCreateRequest{Command: `read x; echo "got:$x"`})
	require.NoError(t, err)
	time.Sleep(150 * time.Millisecond)
	in, err := f.client.TaskInput(ctx, f.base, testAgentToken, created.TaskID, "abc\n")
	require.NoError(t, err)
	require.Equal(t, 4, in.Written)
	info = waitTaskTerminal(t, f, created.TaskID)
	require.Equal(t, protocol.TaskCompleted, info.Status)
	out, err = f.client.GetTaskOutput(ctx, f.base, testAgentToken, created.TaskID, "stdout", 0, 1024)
	require.NoError(t, err)
	require.Equal(t, "got:abc\n", out.Content)

	// Cancel terminates the process group.
	created, err = f.client.CreateTask(ctx, f.base, testAgentToken, protocol.TaskCreateRequest{Command: `sleep 30 & sleep 30 & wait`})
	require.NoError(t, err)
	time.Sleep(200 * time.Millisecond)
	cancel, err := f.client.CancelTask(ctx, f.base, testAgentToken, created.TaskID)
	require.NoError(t, err)
	require.Equal(t, protocol.TaskCancelling, cancel.Status)
	info = waitTaskTerminal(t, f, created.TaskID)
	require.Equal(t, protocol.TaskCancelled, info.Status)

	// Task timeout.
	created, err = f.client.CreateTask(ctx, f.base, testAgentToken, protocol.TaskCreateRequest{Command: `echo start; sleep 20`, TimeoutMs: 200})
	require.NoError(t, err)
	info = waitTaskTerminal(t, f, created.TaskID)
	require.Equal(t, protocol.TaskTimeout, info.Status)

	// Unknown task and invalid arguments.
	_, err = f.client.GetTask(ctx, f.base, testAgentToken, "task-missing")
	require.Equal(t, protocol.CodeTaskNotFound, protocol.ErrorCode(err))
	_, err = f.client.GetTaskOutput(ctx, f.base, testAgentToken, "task-missing", "stdout", 0, 10)
	require.Equal(t, protocol.CodeTaskNotFound, protocol.ErrorCode(err))
	_, err = f.client.CancelTask(ctx, f.base, testAgentToken, "task-missing")
	require.Equal(t, protocol.CodeTaskNotFound, protocol.ErrorCode(err))
	_, err = f.client.CreateTask(ctx, f.base, testAgentToken, protocol.TaskCreateRequest{Command: ""})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	// Output truncation over HTTP.
	created, err = f.client.CreateTask(ctx, f.base, testAgentToken, protocol.TaskCreateRequest{
		Command: `for i in $(seq 1 100); do echo "line-$i"; done`, MaxOutputSize: 300,
	})
	require.NoError(t, err)
	info = waitTaskTerminal(t, f, created.TaskID)
	require.Equal(t, protocol.TaskCompleted, info.Status)
	var collected strings.Builder
	var offset int64
	truncated := false
	for i := 0; i < 100; i++ {
		page, err := f.client.GetTaskOutput(ctx, f.base, testAgentToken, created.TaskID, "stdout", offset, 100)
		require.NoError(t, err)
		collected.WriteString(page.Content)
		require.GreaterOrEqual(t, page.NextOffset, offset)
		offset = page.NextOffset
		truncated = page.Truncated
		if page.EOF {
			break
		}
	}
	require.LessOrEqual(t, collected.Len(), 300)
	require.True(t, truncated)
	require.True(t, strings.HasPrefix(collected.String(), "line-1\n"))

	// List tasks endpoint.
	tasks, err := f.client.ListTasks(ctx, f.base, testAgentToken, 50)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(tasks), 5)
}

func waitTaskTerminal(t *testing.T, f *agentFixture, taskID string) *protocol.TaskInfo {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	var last *protocol.TaskInfo
	for time.Now().Before(deadline) {
		info, err := f.client.GetTask(context.Background(), f.base, testAgentToken, taskID)
		require.NoError(t, err)
		last = info
		if protocol.IsTerminalTaskStatus(info.Status) {
			return info
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("task %s did not finish: %+v", taskID, last)
	return nil
}
