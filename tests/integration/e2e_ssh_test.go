package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/internal/app"
	"ssh-remote-mcp/internal/config"
	"ssh-remote-mcp/internal/host"
	"ssh-remote-mcp/pkg/protocol"
)

// sshTestEnv holds the real SSH target configuration from environment
// variables. Credentials are never logged or written into the repository.
type sshTestEnv struct {
	Host        string
	Port        int
	User        string
	Password    string
	KeyPath     string
	KnownHosts  string
	Fingerprint string
}

func loadSSHEnv(t *testing.T) *sshTestEnv {
	t.Helper()
	hostAddr := os.Getenv("SSH_TEST_HOST")
	if hostAddr == "" {
		t.Skip("SSH_TEST_HOST not set; skipping real SSH end-to-end test")
	}
	port := 22
	if v := os.Getenv("SSH_TEST_PORT"); v != "" {
		p, err := strconv.Atoi(v)
		require.NoError(t, err)
		port = p
	}
	user := os.Getenv("SSH_TEST_USER")
	if user == "" {
		user = "root"
	}
	password := os.Getenv("SSH_TEST_PASSWORD")
	keyPath := os.Getenv("SSH_TEST_KEY_PATH")
	if password == "" && keyPath == "" {
		t.Skip("SSH_TEST_PASSWORD or SSH_TEST_KEY_PATH not set; skipping real SSH end-to-end test")
	}
	return &sshTestEnv{
		Host:        hostAddr,
		Port:        port,
		User:        user,
		Password:    password,
		KeyPath:     keyPath,
		KnownHosts:  os.Getenv("SSH_TEST_KNOWN_HOSTS"),
		Fingerprint: os.Getenv("SSH_TEST_FINGERPRINT"),
	}
}

// ---------------------------------------------------------------------------
// MCP test client

type e2eMCP struct {
	t   *testing.T
	url string
	id  int
}

func (c *e2eMCP) rpc(method string, params any) map[string]any {
	c.t.Helper()
	c.id++
	body := map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method, "params": params}
	raw, err := json.Marshal(body)
	require.NoError(c.t, err)
	req, err := http.NewRequest(http.MethodPost, c.url, bytes.NewReader(raw))
	require.NoError(c.t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("X-Request-ID", fmt.Sprintf("e2e-req-%d", c.id))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(c.t, err)
	require.Equal(c.t, http.StatusOK, resp.StatusCode, string(data))
	var out map[string]any
	require.NoError(c.t, json.Unmarshal(data, &out), string(data))
	return out
}

// callRaw invokes a tool and returns (structured data, error text, isError).
func (c *e2eMCP) callRaw(name string, args map[string]any) (map[string]any, string, bool) {
	c.t.Helper()
	resp := c.rpc("tools/call", map[string]any{"name": name, "arguments": args})
	if e, ok := resp["error"]; ok {
		b, _ := json.Marshal(e)
		return nil, string(b), true
	}
	result, ok := resp["result"].(map[string]any)
	require.True(c.t, ok, "unexpected MCP response: %v", resp)
	isError, _ := result["isError"].(bool)
	content, _ := result["content"].([]any)
	text := ""
	if len(content) > 0 {
		if first, ok := content[0].(map[string]any); ok {
			text, _ = first["text"].(string)
		}
	}
	if isError {
		return nil, text, true
	}
	if sc, ok := result["structuredContent"].(map[string]any); ok {
		return sc, "", false
	}
	if len(content) > 1 {
		if second, ok := content[1].(map[string]any); ok {
			var out map[string]any
			if err := json.Unmarshal([]byte(second["text"].(string)), &out); err == nil {
				return out, "", false
			}
		}
	}
	return nil, "", false
}

func (c *e2eMCP) mustCall(name string, args map[string]any) map[string]any {
	c.t.Helper()
	data, errText, isErr := c.callRaw(name, args)
	require.False(c.t, isErr, "%s failed: %s", name, errText)
	return data
}

func (c *e2eMCP) callExpectError(name string, args map[string]any) string {
	c.t.Helper()
	_, errText, isErr := c.callRaw(name, args)
	require.True(c.t, isErr, "%s should have failed", name)
	return errText
}

func decodeInto[T any](t *testing.T, data map[string]any) T {
	t.Helper()
	raw, err := json.Marshal(data)
	require.NoError(t, err)
	var out T
	require.NoError(t, json.Unmarshal(raw, &out), string(raw))
	return out
}

type toolExec struct {
	Tool     string          `json:"tool"`
	ExitCode int             `json:"exit_code"`
	Result   json.RawMessage `json:"result"`
	Metadata struct {
		DurationMs int64 `json:"duration_ms"`
		Truncated  bool  `json:"truncated"`
	} `json:"metadata"`
}

// ---------------------------------------------------------------------------
// App instance helpers

type e2eInstance struct {
	app    *app.App
	ts     *httptest.Server
	mcp    *e2eMCP
	closed bool
}

func (i *e2eInstance) Close() {
	if i.closed {
		return
	}
	i.closed = true
	i.ts.Close()
	i.app.Close()
}

func buildBinariesForTest(t *testing.T) string {
	t.Helper()
	if dir := os.Getenv("SSH_TEST_BINARIES_DIR"); dir != "" {
		return dir
	}
	root := repoRoot(t)
	dir := t.TempDir()
	dist := filepath.Join(root, "dist")
	allCopied := true
	for _, arch := range []string{"amd64", "arm64"} {
		src := filepath.Join(dist, "remote_tool-linux-"+arch)
		dst := filepath.Join(dir, "remote_tool-linux-"+arch)
		data, err := os.ReadFile(src)
		if err != nil {
			allCopied = false
			break
		}
		require.NoError(t, os.WriteFile(dst, data, 0o755))
	}
	if allCopied {
		return dir
	}
	for _, arch := range []string{"amd64", "arm64"} {
		out := filepath.Join(dir, "remote_tool-linux-"+arch)
		cmd := exec.Command("go", "build", "-trimpath", "-o", out, "./cmd/remote_tool")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
		buildOut, err := cmd.CombinedOutput()
		require.NoError(t, err, string(buildOut))
	}
	return dir
}

func newE2EInstance(t *testing.T, env *sshTestEnv, dataDir, binariesDir string) *e2eInstance {
	t.Helper()
	cfg := config.Default()
	cfg.Storage.DataDir = dataDir
	cfg.Agent.BinariesDir = binariesDir
	cfg.Agent.StartTimeout = config.Duration(6 * time.Second)
	cfg.Agent.StopTimeout = config.Duration(3 * time.Second)
	cfg.Agent.HealthTimeout = config.Duration(2 * time.Second)
	cfg.Agent.HealthEvery = config.Duration(time.Hour)
	cfg.SSH.ConnectTimeout = config.Duration(8 * time.Second)
	cfg.SSH.KeepaliveInterval = config.Duration(5 * time.Second)
	cfg.SSH.KeepaliveTimeout = config.Duration(2 * time.Second)
	cfg.Logging.Level = "error"
	if env.KnownHosts != "" {
		cfg.SSH.KnownHostsPath = env.KnownHosts
	}
	paths, err := cfg.Resolve()
	require.NoError(t, err)
	a, err := app.New(cfg, paths)
	require.NoError(t, err)
	ts := httptest.NewServer(a.Router())
	inst := &e2eInstance{app: a, ts: ts, mcp: &e2eMCP{t: t, url: ts.URL + "/mcp"}}
	t.Cleanup(inst.Close)
	return inst
}

func (i *e2eInstance) addHostArgs(env *sshTestEnv, name string) map[string]any {
	hc := map[string]any{
		"name":              name,
		"host":              env.Host,
		"port":              env.Port,
		"username":          env.User,
		"auto_connect":      false,
		"remote_agent_port": 18765,
	}
	if env.Fingerprint != "" {
		hc["host_key_fingerprint"] = env.Fingerprint
	}
	if env.Password != "" {
		hc["auth_type"] = "password"
		hc["password"] = env.Password
	} else {
		hc["auth_type"] = "key"
		hc["private_key_path"] = env.KeyPath
	}
	return map[string]any{"host_config": hc}
}

// TestSSHEndToEnd exercises the full chain over a real SSH host:
// MCP add host -> ssh_connect (deploy/start agent, tunnel, health) -> native
// tools -> sync shell -> async tasks with disconnect/reconnect -> cancel ->
// timeout -> interactive input -> persistence -> agent upgrade rollback.
func TestSSHEndToEnd(t *testing.T) {
	env := loadSSHEnv(t)
	binariesDir := buildBinariesForTest(t)
	dataDir := filepath.Join(t.TempDir(), "local-data")

	inst := newE2EInstance(t, env, dataDir, binariesDir)

	// MCP handshake and tool list.
	initResp := inst.mcp.rpc("initialize", map[string]any{
		"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "e2e", "version": "1"},
	})
	require.Contains(t, initResp, "result")
	listResp := inst.mcp.rpc("tools/list", map[string]any{})
	toolsList := listResp["result"].(map[string]any)["tools"].([]any)
	require.Len(t, toolsList, 19)

	// --- Case A: add and connect host.
	hostName := fmt.Sprintf("e2e-%d", time.Now().Unix())
	added := inst.mcp.mustCall("ssh_add_host", inst.addHostArgs(env, hostName))
	hostInfo := added["host"].(map[string]any)
	hostID := hostInfo["id"].(string)
	require.NotEmpty(t, hostID)
	require.Equal(t, hostName, hostInfo["name"])
	require.NotContains(t, hostInfo, "password", "host response must not include the password field")
	if env.Password != "" && env.Password != env.User {
		require.NotContains(t, fmt.Sprint(added), env.Password, "password must not be echoed back")
	}

	connectData := inst.mcp.mustCall("ssh_connect", map[string]any{"host_id": hostID})
	status := decodeInto[host.Status](t, connectData)
	require.True(t, status.Ready)
	require.Equal(t, host.SSHConnected, status.SSHStatus)
	require.Equal(t, host.AgentRunning, status.AgentStatus)
	require.True(t, status.TunnelReady)
	require.True(t, status.HealthCheckPassed)
	require.Greater(t, status.LocalPort, 0)
	require.Equal(t, protocol.Version, status.AgentVersion)
	require.NotEmpty(t, status.InstallPath)

	// Status tool returns the same READY state.
	statusData := inst.mcp.mustCall("ssh_status", map[string]any{"host_id": hostID})
	require.True(t, statusData["ready"].(bool))

	// --- Case B: remote file tools.
	infoData := inst.mcp.mustCall("remote_system_info", map[string]any{"host_id": hostID})
	infoExec := decodeInto[toolExec](t, infoData)
	var sysInfo protocol.SystemInfoData
	require.NoError(t, json.Unmarshal(infoExec.Result, &sysInfo))
	require.Equal(t, "linux", sysInfo.OS)
	require.NotEmpty(t, sysInfo.Hostname)
	require.NotEmpty(t, sysInfo.Arch)

	remoteDir := fmt.Sprintf("/tmp/ssh-remote-mcp-e2e-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		if inst.closed {
			return
		}
		// Best-effort remote cleanup; ignore errors during teardown.
		inst.mcp.callRaw("remote_shell", map[string]any{"host_id": hostID, "command": "rm -rf " + remoteDir})
	})
	inst.mcp.mustCall("remote_shell", map[string]any{"host_id": hostID, "command": "mkdir -p " + remoteDir})

	logPath := remoteDir + "/app.log"
	writeData := inst.mcp.mustCall("remote_write_file", map[string]any{
		"host_id": hostID, "path": logPath, "content": "INFO ok\nERROR first\nWARN retry\nERROR second\n",
	})
	require.Contains(t, writeData["result"].(map[string]any), "bytes_written")

	grepData := inst.mcp.mustCall("remote_grep", map[string]any{
		"host_id": hostID, "pattern": "ERROR", "path": remoteDir, "max_results": 10,
	})
	grepExec := decodeInto[toolExec](t, grepData)
	var grepRes struct {
		Matches []struct {
			File    string `json:"file"`
			Line    int    `json:"line"`
			Content string `json:"content"`
		} `json:"matches"`
		Total     int  `json:"total"`
		Truncated bool `json:"truncated"`
	}
	require.NoError(t, json.Unmarshal(grepExec.Result, &grepRes))
	require.Equal(t, 2, grepRes.Total)
	require.Equal(t, logPath, grepRes.Matches[0].File)
	require.Equal(t, 2, grepRes.Matches[0].Line)
	require.Equal(t, "ERROR first", grepRes.Matches[0].Content)
	require.Equal(t, "ERROR second", grepRes.Matches[1].Content)

	findData := inst.mcp.mustCall("remote_find", map[string]any{"host_id": hostID, "path": remoteDir, "name": "*.log", "type": "file"})
	findExec := decodeInto[toolExec](t, findData)
	var findRes struct {
		Paths []string `json:"paths"`
		Total int      `json:"total"`
	}
	require.NoError(t, json.Unmarshal(findExec.Result, &findRes))
	require.Equal(t, []string{logPath}, findRes.Paths)

	readData := inst.mcp.mustCall("remote_read_file", map[string]any{"host_id": hostID, "path": logPath, "offset": 2, "limit": 2})
	readExec := decodeInto[toolExec](t, readData)
	var readRes struct {
		Content   string `json:"content"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
		EOF       bool   `json:"eof"`
	}
	require.NoError(t, json.Unmarshal(readExec.Result, &readRes))
	require.Equal(t, "ERROR first\nWARN retry", readRes.Content)
	require.Equal(t, 2, readRes.StartLine)
	require.Equal(t, 3, readRes.EndLine)
	require.False(t, readRes.EOF)

	// Generic remote_execute: edit_file, list_dir, ps, disk_usage, path checks.
	editData := inst.mcp.mustCall("remote_execute", map[string]any{
		"host_id": hostID, "tool": "edit_file",
		"arguments": map[string]any{"path": logPath, "old_text": "WARN retry", "new_text": "WARN retried"},
	})
	require.Equal(t, 0, decodeInto[toolExec](t, editData).ExitCode)

	listData := inst.mcp.mustCall("remote_list_dir", map[string]any{"host_id": hostID, "path": remoteDir})
	listExec := decodeInto[toolExec](t, listData)
	var listRes struct {
		Total   int `json:"total"`
		Entries []struct {
			Name string `json:"name"`
		} `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(listExec.Result, &listRes))
	require.Equal(t, 1, listRes.Total)
	require.Equal(t, "app.log", listRes.Entries[0].Name)

	psData := inst.mcp.mustCall("remote_execute", map[string]any{
		"host_id": hostID, "tool": "ps", "arguments": map[string]any{"filter": "remote_tool --config"},
	})
	psExec := decodeInto[toolExec](t, psData)
	var psRes struct {
		Processes []struct {
			PID     int    `json:"pid"`
			Name    string `json:"name"`
			Command string `json:"command"`
		} `json:"processes"`
	}
	require.NoError(t, json.Unmarshal(psExec.Result, &psRes))
	require.NotEmpty(t, psRes.Processes)
	require.Equal(t, "remote_tool", psRes.Processes[0].Name)

	diskData := inst.mcp.mustCall("remote_execute", map[string]any{
		"host_id": hostID, "tool": "disk_usage", "arguments": map[string]any{"path": "/"},
	})
	require.Equal(t, 0, decodeInto[toolExec](t, diskData).ExitCode)

	// Invalid arguments and missing tool map to MCP tool errors.
	errText := inst.mcp.callExpectError("remote_grep", map[string]any{"host_id": hostID, "pattern": "(", "path": remoteDir})
	require.Contains(t, errText, "INVALID_ARGUMENT")
	errText = inst.mcp.callExpectError("remote_execute", map[string]any{"host_id": hostID, "tool": "does_not_exist"})
	require.Contains(t, errText, "TOOL_NOT_FOUND")
	errText = inst.mcp.callExpectError("remote_read_file", map[string]any{"host_id": hostID, "path": "relative.txt"})
	require.Contains(t, errText, "INVALID_ARGUMENT")
	errText = inst.mcp.callExpectError("remote_task_status", map[string]any{"host_id": hostID, "task_id": "task-missing"})
	require.Contains(t, errText, "TASK_NOT_FOUND")

	// --- Sync shell.
	shellData := inst.mcp.mustCall("remote_shell", map[string]any{
		"host_id": hostID, "command": `printf 'out-line\n'; printf 'err-line\n' >&2; exit 4`,
	})
	shellRes := decodeInto[protocol.ShellResult](t, shellData)
	require.Equal(t, 4, shellRes.ExitCode)
	require.Equal(t, "out-line\n", shellRes.Stdout)
	require.Equal(t, "err-line\n", shellRes.Stderr)
	require.False(t, shellRes.Truncated)

	// --- Case C: long task, output polling, SSH disconnect, reconnect, resume.
	startData := inst.mcp.mustCall("remote_shell_start", map[string]any{
		"host_id":    hostID,
		"command":    `for i in $(seq 1 30); do echo "tick $i"; echo "err $i" >&2; sleep 0.2; done; echo ALLDONE`,
		"timeout_ms": 60000,
	})
	taskID := startData["task_id"].(string)
	require.NotEmpty(t, taskID)
	require.Equal(t, protocol.TaskRunning, startData["status"])

	require.Eventually(t, func() bool {
		out := inst.mcp.mustCall("remote_task_output", map[string]any{"host_id": hostID, "task_id": taskID, "offset": 0, "limit": 64})
		content, _ := out["content"].(string)
		return strings.Contains(content, "tick 1")
	}, 3*time.Second, 100*time.Millisecond)
	firstOut := inst.mcp.mustCall("remote_task_output", map[string]any{"host_id": hostID, "task_id": taskID, "stream": "stdout", "offset": 0, "limit": 32})
	require.False(t, firstOut["eof"].(bool))
	offset := int64(firstOut["next_offset"].(float64))
	require.Greater(t, offset, int64(0))

	disc := inst.mcp.mustCall("ssh_disconnect", map[string]any{"host_id": hostID})
	require.False(t, disc["ready"].(bool))
	require.Equal(t, host.SSHDisconnected, disc["ssh_status"])

	// Remote operations must fail while disconnected.
	errText = inst.mcp.callExpectError("remote_grep", map[string]any{"host_id": hostID, "pattern": "ERROR", "path": remoteDir})
	require.Contains(t, errText, "HOST_NOT_READY")

	time.Sleep(1200 * time.Millisecond)

	reconnect := inst.mcp.mustCall("ssh_connect", map[string]any{"host_id": hostID})
	require.True(t, reconnect["ready"].(bool))

	taskStatus := inst.mcp.mustCall("remote_task_status", map[string]any{"host_id": hostID, "task_id": taskID})
	require.Equal(t, protocol.TaskRunning, taskStatus["status"], "task must keep running across SSH disconnect")

	// Continue reading from the previous offset.
	nextOut := inst.mcp.mustCall("remote_task_output", map[string]any{"host_id": hostID, "task_id": taskID, "stream": "stdout", "offset": offset, "limit": 4096})
	require.GreaterOrEqual(t, int64(nextOut["next_offset"].(float64)), offset)

	// Wait for completion.
	deadline := time.Now().Add(15 * time.Second)
	finalStatus := ""
	for time.Now().Before(deadline) {
		st := inst.mcp.mustCall("remote_task_status", map[string]any{"host_id": hostID, "task_id": taskID})
		finalStatus, _ = st["status"].(string)
		if protocol.IsTerminalTaskStatus(finalStatus) {
			require.Equal(t, float64(0), st["exit_code"])
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	require.Equal(t, protocol.TaskCompleted, finalStatus)

	// Read the full stdout from the saved offset until EOF.
	var fullOut strings.Builder
	cursor := offset
	for i := 0; i < 100; i++ {
		out := inst.mcp.mustCall("remote_task_output", map[string]any{"host_id": hostID, "task_id": taskID, "stream": "stdout", "offset": cursor, "limit": 4096})
		content, _ := out["content"].(string)
		fullOut.WriteString(content)
		cursor = int64(out["next_offset"].(float64))
		if eof, _ := out["eof"].(bool); eof {
			break
		}
	}
	require.Contains(t, fullOut.String(), "tick 30")
	require.Contains(t, fullOut.String(), "ALLDONE")
	stderrOut := inst.mcp.mustCall("remote_task_output", map[string]any{"host_id": hostID, "task_id": taskID, "stream": "stderr", "offset": 0, "limit": 65536})
	require.Contains(t, stderrOut["content"], "err 1")
	require.True(t, stderrOut["eof"].(bool))

	// --- Cancel: whole process group must be terminated.
	cancelStart := inst.mcp.mustCall("remote_shell_start", map[string]any{
		"host_id": hostID, "command": `sleep 299.7 & sleep 299.7 & wait`,
	})
	cancelID := cancelStart["task_id"].(string)
	require.Eventually(t, func() bool {
		data := inst.mcp.mustCall("remote_execute", map[string]any{
			"host_id": hostID, "tool": "ps", "arguments": map[string]any{"filter": "sleep 299.7"},
		})
		exec := decodeInto[toolExec](t, data)
		var res struct {
			Processes []json.RawMessage `json:"processes"`
		}
		_ = json.Unmarshal(exec.Result, &res)
		return len(res.Processes) >= 2
	}, 3*time.Second, 100*time.Millisecond)

	cancelData := inst.mcp.mustCall("remote_task_cancel", map[string]any{"host_id": hostID, "task_id": cancelID})
	require.Equal(t, protocol.TaskCancelling, cancelData["status"])
	require.Eventually(t, func() bool {
		st := inst.mcp.mustCall("remote_task_status", map[string]any{"host_id": hostID, "task_id": cancelID})
		return st["status"] == protocol.TaskCancelled
	}, 8*time.Second, 100*time.Millisecond)
	require.Eventually(t, func() bool {
		data := inst.mcp.mustCall("remote_execute", map[string]any{
			"host_id": hostID, "tool": "ps", "arguments": map[string]any{"filter": "sleep 299.7"},
		})
		exec := decodeInto[toolExec](t, data)
		var res struct {
			Processes []json.RawMessage `json:"processes"`
		}
		_ = json.Unmarshal(exec.Result, &res)
		return len(res.Processes) == 0
	}, 3*time.Second, 100*time.Millisecond)

	// --- Task timeout.
	timeoutStart := inst.mcp.mustCall("remote_shell_start", map[string]any{
		"host_id": hostID, "command": `echo timeout-start; sleep 20`, "timeout_ms": 500,
	})
	timeoutID := timeoutStart["task_id"].(string)
	require.Eventually(t, func() bool {
		st := inst.mcp.mustCall("remote_task_status", map[string]any{"host_id": hostID, "task_id": timeoutID})
		return st["status"] == protocol.TaskTimeout
	}, 8*time.Second, 100*time.Millisecond)
	timeoutOut := inst.mcp.mustCall("remote_task_output", map[string]any{"host_id": hostID, "task_id": timeoutID})
	require.Contains(t, timeoutOut["content"], "timeout-start")

	// --- Non-interactive stdin and interactive PTY input.
	stdinStart := inst.mcp.mustCall("remote_shell_start", map[string]any{"host_id": hostID, "command": `read line; echo "got:$line"`})
	stdinID := stdinStart["task_id"].(string)
	require.Eventually(t, func() bool {
		_, errText, isErr := inst.mcp.callRaw("remote_task_input", map[string]any{"host_id": hostID, "task_id": stdinID, "data": "hello-stdin\n"})
		return !isErr && !strings.Contains(errText, "not running")
	}, 3*time.Second, 100*time.Millisecond)
	require.Eventually(t, func() bool {
		st := inst.mcp.mustCall("remote_task_status", map[string]any{"host_id": hostID, "task_id": stdinID})
		return st["status"] == protocol.TaskCompleted
	}, 5*time.Second, 100*time.Millisecond)
	stdinOut := inst.mcp.mustCall("remote_task_output", map[string]any{"host_id": hostID, "task_id": stdinID})
	require.Contains(t, stdinOut["content"], "got:hello-stdin")

	ptyStart := inst.mcp.mustCall("remote_shell_start", map[string]any{
		"host_id": hostID, "command": `read -p 'name? ' x; echo "hello-$x"`, "interactive": true,
	})
	ptyID := ptyStart["task_id"].(string)
	require.Eventually(t, func() bool {
		_, _, isErr := inst.mcp.callRaw("remote_task_input", map[string]any{"host_id": hostID, "task_id": ptyID, "data": "world\n"})
		return !isErr
	}, 3*time.Second, 100*time.Millisecond)
	require.Eventually(t, func() bool {
		st := inst.mcp.mustCall("remote_task_status", map[string]any{"host_id": hostID, "task_id": ptyID})
		return st["status"] == protocol.TaskCompleted
	}, 5*time.Second, 100*time.Millisecond)
	ptyOut := inst.mcp.mustCall("remote_task_output", map[string]any{"host_id": hostID, "task_id": ptyID})
	require.Contains(t, ptyOut["content"], "hello-world")

	// --- Output truncation and pagination.
	truncStart := inst.mcp.mustCall("remote_shell_start", map[string]any{
		"host_id": hostID, "command": `for i in $(seq 1 100); do echo "line-$i"; done`, "max_output_size": 300,
	})
	truncID := truncStart["task_id"].(string)
	require.Eventually(t, func() bool {
		st := inst.mcp.mustCall("remote_task_status", map[string]any{"host_id": hostID, "task_id": truncID})
		return st["status"] == protocol.TaskCompleted
	}, 5*time.Second, 100*time.Millisecond)
	var collected strings.Builder
	var cursor2 int64
	truncated := false
	for i := 0; i < 100; i++ {
		page := inst.mcp.mustCall("remote_task_output", map[string]any{"host_id": hostID, "task_id": truncID, "offset": cursor2, "limit": 100})
		content, _ := page["content"].(string)
		collected.WriteString(content)
		next := int64(page["next_offset"].(float64))
		require.GreaterOrEqual(t, next, cursor2)
		cursor2 = next
		truncated, _ = page["truncated"].(bool)
		if eof, _ := page["eof"].(bool); eof {
			break
		}
	}
	require.LessOrEqual(t, collected.Len(), 300)
	require.True(t, truncated)

	// Cleanup remote directory while connected.
	inst.mcp.mustCall("remote_shell", map[string]any{"host_id": hostID, "command": "rm -rf " + remoteDir})

	// --- Case D: persistence across local server restart.
	inst.Close()
	inst2 := newE2EInstance(t, env, dataDir, binariesDir)
	hostsData := inst2.mcp.mustCall("ssh_list_hosts", map[string]any{})
	hostsList := decodeInto[struct {
		Hosts []host.Status `json:"hosts"`
		Total int           `json:"total"`
	}](t, hostsData)
	require.Equal(t, 1, hostsList.Total)
	require.Equal(t, hostID, hostsList.Hosts[0].HostID)
	require.Equal(t, host.SSHDisconnected, hostsList.Hosts[0].SSHStatus)
	require.False(t, hostsList.Hosts[0].Ready)

	reconnected := inst2.mcp.mustCall("ssh_connect", map[string]any{"host_id": hostID})
	require.True(t, reconnected["ready"].(bool))
	inst2.mcp.mustCall("remote_shell", map[string]any{"host_id": hostID, "command": "mkdir -p /tmp/srm-e2e-persist && echo persist-ok > /tmp/srm-e2e-persist/check.txt"})
	grepPersist := inst2.mcp.mustCall("remote_grep", map[string]any{"host_id": hostID, "pattern": "persist-ok", "path": "/tmp/srm-e2e-persist"})
	persistExec := decodeInto[toolExec](t, grepPersist)
	require.Contains(t, string(persistExec.Result), "persist-ok")
	inst2.mcp.mustCall("remote_shell", map[string]any{"host_id": hostID, "command": "rm -rf /tmp/srm-e2e-persist"})

	// --- Agent upgrade rollback: a broken binary must be rolled back.
	rollbackBinDir := t.TempDir()
	goodArch := sysInfo.Arch
	require.Contains(t, []string{"amd64", "arm64"}, goodArch)
	for _, arch := range []string{"amd64", "arm64"} {
		data, err := os.ReadFile(filepath.Join(binariesDir, "remote_tool-linux-"+arch))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(rollbackBinDir, "remote_tool-linux-"+arch), data, 0o755))
	}
	inst2.Close()
	inst3 := newE2EInstance(t, env, dataDir, rollbackBinDir)
	// Existing agent is healthy and binary matches: connect without reinstall.
	rbConnect := inst3.mcp.mustCall("ssh_connect", map[string]any{"host_id": hostID})
	require.True(t, rbConnect["ready"].(bool))

	badBinary := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'remote_tool 9.9.9 protocol=1 api=v1'; exit 0; fi\necho 'broken agent binary' >&2\nexit 1\n"
	badPath := filepath.Join(rollbackBinDir, "remote_tool-linux-"+goodArch)
	require.NoError(t, os.WriteFile(badPath, []byte(badBinary), 0o755))

	// POST /api/v1/hosts/{id}/agent/install should fail and roll back.
	installResp, err := http.Post(inst3.ts.URL+"/api/v1/hosts/"+hostID+"/agent/install", "application/json", nil)
	require.NoError(t, err)
	installBody, _ := io.ReadAll(installResp.Body)
	installResp.Body.Close()
	require.NotEqual(t, http.StatusOK, installResp.StatusCode, string(installBody))
	require.Contains(t, string(installBody), "rolled back", "install response: %s", string(installBody))

	// Restore the good local binary (the remote binary was already rolled back
	// by the installer) and reconnect; the host must become READY again.
	goodData, err := os.ReadFile(filepath.Join(binariesDir, "remote_tool-linux-"+goodArch))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(badPath, goodData, 0o755))

	afterRollback := inst3.mcp.mustCall("ssh_connect", map[string]any{"host_id": hostID})
	require.True(t, afterRollback["ready"].(bool))
	require.Equal(t, protocol.Version, afterRollback["agent_version"])

	// Remove host and verify removal.
	removeData := inst3.mcp.mustCall("ssh_remove_host", map[string]any{"host_id": hostID})
	require.Equal(t, true, removeData["removed"])
	emptyList := inst3.mcp.mustCall("ssh_list_hosts", map[string]any{})
	require.Equal(t, float64(0), emptyList["total"])

}
