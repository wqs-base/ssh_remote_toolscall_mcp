package runtime

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/creack/pty"

	"ssh-remote-mcp/pkg/protocol"
)

// ResolveShell resolves the shell executable to use. An empty name defaults to
// /bin/bash when present, otherwise /bin/sh.
func ResolveShell(requested string) (string, error) {
	if requested == "" {
		for _, candidate := range []string{"/bin/bash", "/bin/sh"} {
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate, nil
			}
		}
		return "", protocol.NewAPIError(protocol.CodeToolExecutionFailed, "no shell found at /bin/bash or /bin/sh")
	}
	if strings.ContainsRune(requested, 0) {
		return "", protocol.NewAPIError(protocol.CodeInvalidArgument, "shell contains NUL byte")
	}
	if strings.Contains(requested, "/") {
		if !filepath.IsAbs(requested) {
			return "", protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "shell must be an absolute path: %q", requested)
		}
		clean := filepath.Clean(requested)
		info, err := os.Stat(clean)
		if err != nil {
			return "", protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "shell not available: %s", clean)
		}
		if info.IsDir() {
			return "", protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "shell is a directory: %s", clean)
		}
		return clean, nil
	}
	resolved, err := exec.LookPath(requested)
	if err != nil {
		return "", protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "shell %q not found in PATH", requested)
	}
	if abs, err := filepath.Abs(resolved); err == nil {
		resolved = abs
	}
	return resolved, nil
}

// BuildEnv merges overrides into the agent's environment. Overrides win over
// inherited variables with the same name.
func BuildEnv(overrides map[string]string) ([]string, error) {
	env := os.Environ()
	if len(overrides) == 0 {
		return env, nil
	}
	keys := make([]string, 0, len(overrides))
	for k, v := range overrides {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid environment variable name %q", k)
		}
		if strings.ContainsRune(v, 0) {
			return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "environment variable %q contains NUL byte", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+overrides[k])
	}
	return env, nil
}

// ResolveWorkingDir validates an optional working directory. An empty value
// returns the user's home directory.
func ResolveWorkingDir(guard *PathGuard, dir string) (string, error) {
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", nil
		}
		return home, nil
	}
	resolved, err := guard.Resolve(dir, true)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", mapPathError(err, resolved)
	}
	if !info.IsDir() {
		return "", protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "working_dir is not a directory: %s", resolved)
	}
	return resolved, nil
}

// NonInteractiveProcess holds the parent-side ends of a started process.
type NonInteractiveProcess struct {
	Cmd     *exec.Cmd
	PID     int
	Stdin   *os.File
	StdoutR *os.File
	StderrR *os.File
}

// StartNonInteractive starts a shell command with separate stdin/stdout/stderr
// pipes and its own process group. The child does not receive a PTY.
func StartNonInteractive(shellPath, command, dir string, env []string) (*NonInteractiveProcess, error) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		return nil, err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		stdoutR.Close()
		stdoutW.Close()
		return nil, err
	}
	cmd := exec.Command(shellPath, "-c", command)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		stdinR.Close()
		stdinW.Close()
		stdoutR.Close()
		stdoutW.Close()
		stderrR.Close()
		stderrW.Close()
		return nil, err
	}
	// The child owns duplicates of the other ends; close them in the parent.
	stdinR.Close()
	stdoutW.Close()
	stderrW.Close()
	return &NonInteractiveProcess{
		Cmd:     cmd,
		PID:     cmd.Process.Pid,
		Stdin:   stdinW,
		StdoutR: stdoutR,
		StderrR: stderrR,
	}, nil
}

// InteractiveProcess holds a PTY-backed process.
type InteractiveProcess struct {
	Cmd *exec.Cmd
	PID int
	PTY *os.File
}

// StartInteractive starts a shell command attached to a new PTY. The master
// side is used both to read combined output and to write stdin.
func StartInteractive(shellPath, command, dir string, env []string) (*InteractiveProcess, error) {
	cmd := exec.Command(shellPath, "-c", command)
	cmd.Dir = dir
	cmd.Env = append(append([]string{}, env...), "TERM=xterm-256color")
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
	if err != nil {
		return nil, err
	}
	return &InteractiveProcess{Cmd: cmd, PID: cmd.Process.Pid, PTY: ptmx}, nil
}

// ExitCodeFromErr extracts the exit code from a Wait error. A signalled
// process yields 128+signal.
func ExitCodeFromErr(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				return 128 + int(ws.Signal())
			}
			return ws.ExitStatus()
		}
		return exitErr.ExitCode()
	}
	return -1
}

// ProcStat is a subset of the fields in /proc/<pid>/stat.
type ProcStat struct {
	State     string
	PPID      int
	Pgrp      int
	Session   int
	Utime     uint64
	Stime     uint64
	StartTime uint64
	RSSPages  int64
}

// ReadProcStat parses /proc/<pid>/stat.
func ReadProcStat(pid int) (*ProcStat, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("invalid pid %d", pid)
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return nil, err
	}
	return parseProcStat(string(data))
}

func parseProcStat(raw string) (*ProcStat, error) {
	open := strings.IndexByte(raw, '(')
	closeIdx := strings.LastIndexByte(raw, ')')
	if open < 0 || closeIdx < 0 || closeIdx < open || closeIdx+1 >= len(raw) {
		return nil, errors.New("malformed /proc stat")
	}
	fields := strings.Fields(raw[closeIdx+1:])
	if len(fields) < 22 {
		return nil, errors.New("short /proc stat")
	}
	ps := &ProcStat{State: fields[0]}
	ps.PPID, _ = strconv.Atoi(fields[1])
	ps.Pgrp, _ = strconv.Atoi(fields[2])
	ps.Session, _ = strconv.Atoi(fields[3])
	ps.Utime, _ = strconv.ParseUint(fields[11], 10, 64)
	ps.Stime, _ = strconv.ParseUint(fields[12], 10, 64)
	ps.StartTime, _ = strconv.ParseUint(fields[19], 10, 64)
	ps.RSSPages, _ = strconv.ParseInt(fields[21], 10, 64)
	return ps, nil
}

// ProcessIdentity returns a stable identity string for a process based on its
// start time in clock ticks, which protects against PID reuse.
func ProcessIdentity(pid int) (string, error) {
	st, err := ReadProcStat(pid)
	if err != nil {
		return "", err
	}
	return "starttime:" + strconv.FormatUint(st.StartTime, 10), nil
}

// ProcessAliveWithIdentity reports whether pid exists, is not a zombie, and
// matches the recorded start-time identity.
func ProcessAliveWithIdentity(pid int, identity string) bool {
	if pid <= 1 || identity == "" {
		return false
	}
	st, err := ReadProcStat(pid)
	if err != nil {
		return false
	}
	if st.State == "Z" || st.State == "X" {
		return false
	}
	return "starttime:"+strconv.FormatUint(st.StartTime, 10) == identity
}

// KillProcessGroup sends sig to the process group led by pid, falling back to
// the single process if the group no longer exists.
func KillProcessGroup(pid int, sig syscall.Signal) error {
	if pid <= 1 {
		return fmt.Errorf("refusing to signal pid %d", pid)
	}
	err := syscall.Kill(-pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		err = syscall.Kill(pid, sig)
	}
	return err
}

// TerminateProcessGroup sends SIGTERM, waits up to grace for done to close,
// then sends SIGKILL. done may be nil, in which case it waits grace after
// SIGTERM before escalating.
func TerminateProcessGroup(pid int, grace time.Duration, done <-chan struct{}) {
	_ = KillProcessGroup(pid, syscall.SIGTERM)
	if grace <= 0 {
		grace = 3 * time.Second
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	if done != nil {
		select {
		case <-done:
			return
		case <-timer.C:
		}
	} else {
		<-timer.C
	}
	_ = KillProcessGroup(pid, syscall.SIGKILL)
}

// ParseSignal maps a signal name or number to a syscall.Signal.
func ParseSignal(name string) (syscall.Signal, error) {
	s := strings.ToUpper(strings.TrimSpace(name))
	if s == "" {
		return syscall.SIGTERM, nil
	}
	s = strings.TrimPrefix(s, "SIG")
	switch s {
	case "TERM":
		return syscall.SIGTERM, nil
	case "KILL":
		return syscall.SIGKILL, nil
	case "INT":
		return syscall.SIGINT, nil
	case "HUP":
		return syscall.SIGHUP, nil
	case "QUIT":
		return syscall.SIGQUIT, nil
	case "USR1":
		return syscall.SIGUSR1, nil
	case "USR2":
		return syscall.SIGUSR2, nil
	case "STOP":
		return syscall.SIGSTOP, nil
	case "CONT":
		return syscall.SIGCONT, nil
	case "ALRM":
		return syscall.SIGALRM, nil
	case "PIPE":
		return syscall.SIGPIPE, nil
	case "CHLD":
		return syscall.SIGCHLD, nil
	}
	if n, err := strconv.Atoi(s); err == nil && n > 0 && n <= 64 {
		return syscall.Signal(n), nil
	}
	return 0, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "unsupported signal %q", name)
}
