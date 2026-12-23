package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"ssh-remote-mcp/internal/ssh"
)

// readPIDFile reads the remote agent PID file. It returns 0 when the file is
// missing or malformed.
func (m *Manager) readPIDFile(ctx context.Context, conn *ssh.Connection, l *layout) int {
	data, err := ssh.SFTPReadFile(ctx, conn.Client, l.PID)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		return 0
	}
	return pid
}

// processMatches verifies that pid is alive and its command line refers to the
// managed remote_tool binary. This guards against PID reuse.
func (m *Manager) processMatches(ctx context.Context, conn *ssh.Connection, l *layout, pid int) bool {
	if pid <= 1 {
		return false
	}
	stdout, _, code, err := ssh.ExecCommand(ctx, conn.Client, fmt.Sprintf("cat /proc/%d/cmdline", pid), m.cfg.CommandTimeout)
	if err != nil || code != 0 {
		return false
	}
	cmdline := strings.ReplaceAll(stdout, "\x00", " ")
	return strings.Contains(cmdline, l.Bin)
}

// runningPID returns the verified PID of a running managed agent, or 0.
func (m *Manager) runningPID(ctx context.Context, conn *ssh.Connection, l *layout) (int, error) {
	pid := m.readPIDFile(ctx, conn, l)
	if pid == 0 {
		return 0, nil
	}
	if !m.processMatches(ctx, conn, l, pid) {
		return 0, nil
	}
	return pid, nil
}

// stopProcess terminates the managed agent process (SIGTERM then SIGKILL) and
// cleans up a stale PID file.
func (m *Manager) stopProcess(ctx context.Context, conn *ssh.Connection, l *layout) error {
	pid, err := m.runningPID(ctx, conn, l)
	if err != nil {
		return err
	}
	if pid == 0 {
		_ = m.removeRemote(ctx, conn, l.PID)
		return nil
	}
	_, _, _, _ = ssh.ExecCommand(ctx, conn.Client, fmt.Sprintf("kill -TERM %d", pid), m.cfg.CommandTimeout)
	deadline := time.Now().Add(m.cfg.StopTimeout)
	for time.Now().Before(deadline) {
		if !m.processMatches(ctx, conn, l, pid) {
			_ = m.removeRemote(ctx, conn, l.PID)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	_, _, _, _ = ssh.ExecCommand(ctx, conn.Client, fmt.Sprintf("kill -KILL %d", pid), m.cfg.CommandTimeout)
	for i := 0; i < 20; i++ {
		if !m.processMatches(ctx, conn, l, pid) {
			_ = m.removeRemote(ctx, conn, l.PID)
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("remote_tool process %d did not exit after SIGKILL", pid)
}

// launchCommand builds the detached launch command. stdin/stdout/stderr are
// fully redirected and setsid creates a new session, so the agent does not
// depend on the SSH session staying open.
func launchCommand(l *layout) string {
	inner := "cd " + ssh.ShellQuote(l.Base) +
		" && nohup setsid " + ssh.ShellQuote(l.Bin) +
		" --config " + ssh.ShellQuote(l.Config) +
		" >> " + ssh.ShellQuote(l.Log) + " 2>&1 < /dev/null &"
	return "sh -c " + ssh.ShellQuote(inner)
}

// startAndWait launches the agent and waits until the health endpoint reports
// ready through the tunnel.
func (m *Manager) startAndWait(ctx context.Context, conn *ssh.Connection, l *layout, baseURL, token string) error {
	stdout, stderr, code, err := ssh.ExecCommand(ctx, conn.Client, launchCommand(l), m.cfg.CommandTimeout)
	if err != nil {
		return fmt.Errorf("launch remote_tool: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("launch remote_tool failed (exit %d): %s %s", code, strings.TrimSpace(stderr), strings.TrimSpace(stdout))
	}
	deadline := time.Now().Add(m.cfg.StartTimeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		h, err := m.checkHealth(ctx, baseURL, token)
		if err == nil {
			_ = h
			return nil
		}
		lastErr = err
		// If no process appeared after a short grace period, stop waiting.
		if time.Until(deadline) < m.cfg.StartTimeout-2*time.Second {
			if pid, _ := m.runningPID(ctx, conn, l); pid == 0 {
				// Process may have exited immediately (e.g. lock held, config error).
				if exists, _ := ssh.SFTPExists(ctx, conn.Client, l.PID); !exists {
					break
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	tail := m.logTail(ctx, conn, l)
	if tail != "" {
		return fmt.Errorf("remote_tool did not become healthy within %s: %v; log tail: %s", m.cfg.StartTimeout, lastErr, tail)
	}
	return fmt.Errorf("remote_tool did not become healthy within %s: %v", m.cfg.StartTimeout, lastErr)
}

// logTail returns the last part of the remote agent log for diagnostics.
func (m *Manager) logTail(ctx context.Context, conn *ssh.Connection, l *layout) string {
	data, err := ssh.SFTPReadFile(ctx, conn.Client, l.Log)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ""
		}
		return ""
	}
	const maxTail = 1200
	if len(data) > maxTail {
		data = data[len(data)-maxTail:]
	}
	return strings.TrimSpace(string(data))
}
