package integration

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/internal/remote"
	"ssh-remote-mcp/pkg/protocol"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func freeLocalPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

func waitAgentHealth(t *testing.T, client *remote.Client, base, token string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		h, err := client.Health(ctx, base, token)
		cancel()
		if err == nil && h.Status == "ok" {
			return
		}
		lastErr = err
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("remote_tool did not become healthy: %v", lastErr)
}

// TestRemoteToolProcessRestartRecovery builds and runs the real remote_tool
// binary, kills it, restarts it and verifies that a running task process is
// adopted using its PID start-time identity.
func TestRemoteToolProcessRestartRecovery(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping process integration test in short mode")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "remote_tool")
	build := exec.Command("go", "build", "-o", bin, "./cmd/remote_tool")
	build.Dir = repoRoot(t)
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := build.CombinedOutput()
	require.NoError(t, err, string(out))

	port := freeLocalPort(t)
	dataDir := filepath.Join(dir, "agent")
	token := "process-test-token-0123456789abcdef"
	tokenFile := filepath.Join(dataDir, "config", "token")
	require.NoError(t, os.MkdirAll(filepath.Dir(tokenFile), 0o700))
	require.NoError(t, os.WriteFile(tokenFile, []byte(token+"\n"), 0o600))
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf(`listen: "127.0.0.1:%d"
data_dir: %q
token_file: %q
log_file: %q
allowed_roots: ["/"]
kill_grace_ms: 300
`, port, dataDir, tokenFile, filepath.Join(dataDir, "logs", "agent.log"))
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfg), 0o600))

	base := remote.AgentBaseURL(port)
	client := remote.NewClient(4 << 20)
	ctx := context.Background()

	startAgent := func() *exec.Cmd {
		cmd := exec.Command(bin, "--config", cfgPath)
		logFile, err := os.OpenFile(filepath.Join(dir, "agent-stdio.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		require.NoError(t, err)
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		require.NoError(t, cmd.Start())
		waitAgentHealth(t, client, base, token, 8*time.Second)
		return cmd
	}
	stopAgent := func(cmd *exec.Cmd, sig syscall.Signal) {
		if cmd == nil || cmd.Process == nil {
			return
		}
		_ = cmd.Process.Signal(sig)
		done := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}

	agent := startAgent()
	defer func() { stopAgent(agent, syscall.SIGKILL) }()

	// A second instance on the same data directory must refuse to start.
	second := exec.Command(bin, "--config", cfgPath)
	secondOut, secondErr := second.CombinedOutput()
	require.Error(t, secondErr, "second remote_tool instance must exit with an error: %s", string(secondOut))
	require.Contains(t, string(secondOut), "already running")

	// Start a task that outlives the agent process.
	created, err := client.CreateTask(ctx, base, token, protocol.TaskCreateRequest{
		Command: `echo task-started; sleep 4; echo task-finished`, TimeoutMs: 30000,
	})
	require.NoError(t, err)
	taskID := created.TaskID

	require.Eventually(t, func() bool {
		o, err := client.GetTaskOutput(ctx, base, token, taskID, "stdout", 0, 1024)
		return err == nil && strings.Contains(o.Content, "task-started")
	}, 3*time.Second, 50*time.Millisecond)

	// Kill the agent abruptly; the task process must survive.
	stopAgent(agent, syscall.SIGKILL)
	agent = nil

	agent = startAgent()

	// The restarted agent must have adopted the still-running task.
	info, err := client.GetTask(ctx, base, token, taskID)
	require.NoError(t, err)
	require.Equal(t, protocol.TaskRunning, info.Status, "task should still be running after agent restart: %+v", info)

	// When the adopted process exits, the task is finalized with an unknown
	// exit code and the output captured before the restart stays readable.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		info, err = client.GetTask(ctx, base, token, taskID)
		require.NoError(t, err)
		if protocol.IsTerminalTaskStatus(info.Status) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	require.Equal(t, protocol.TaskFailed, info.Status)
	require.Contains(t, info.Error, "agent was restarted")
	require.Nil(t, info.ExitCode)

	output, err := client.GetTaskOutput(ctx, base, token, taskID, "stdout", 0, 1024)
	require.NoError(t, err)
	require.Contains(t, output.Content, "task-started")
	require.True(t, output.EOF)

	// A graceful SIGTERM shutdown exits cleanly.
	stopAgent(agent, syscall.SIGTERM)
	agent = nil
	// Restart once more to confirm the data directory is reusable.
	agent = startAgent()
	h, err := client.Health(ctx, base, token)
	require.NoError(t, err)
	require.Equal(t, protocol.Version, h.Version)
}
