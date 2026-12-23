package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/pkg/protocol"
)

func newTestShellExecutor(t *testing.T, mutate func(*Options)) *ShellExecutor {
	t.Helper()
	opts := testOptions()
	opts.DataDir = t.TempDir()
	if mutate != nil {
		mutate(&opts)
	}
	guard, err := NewPathGuard(opts.AllowedRoots)
	require.NoError(t, err)
	return NewShellExecutor(guard, opts)
}

func TestShellExecuteBasic(t *testing.T) {
	se := newTestShellExecutor(t, nil)
	res, err := se.Execute(context.Background(), protocol.ShellRequest{Command: `echo out-line; echo err-line >&2; exit 3`})
	require.NoError(t, err)
	require.Equal(t, 3, res.ExitCode)
	require.Equal(t, "out-line\n", res.Stdout)
	require.Equal(t, "err-line\n", res.Stderr)
	require.False(t, res.Truncated)
	require.False(t, res.TimedOut)
}

func TestShellExecuteWorkingDirAndEnv(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "work")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	se := newTestShellExecutor(t, func(o *Options) { o.AllowedRoots = []string{root} })
	res, err := se.Execute(context.Background(), protocol.ShellRequest{
		Command:    `pwd; echo "$MY_VAR"`,
		WorkingDir: sub,
		Environment: map[string]string{
			"MY_VAR": "hello-env",
		},
	})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode)
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	require.Equal(t, sub, lines[0])
	require.Equal(t, "hello-env", lines[1])

	// Working directory outside allowed roots is rejected.
	_, err = se.Execute(context.Background(), protocol.ShellRequest{Command: "true", WorkingDir: "/tmp"})
	require.Equal(t, protocol.CodePermissionDenied, protocol.ErrorCode(err))
}

func TestShellExecuteTimeoutKillsProcessGroup(t *testing.T) {
	se := newTestShellExecutor(t, func(o *Options) { o.KillGrace = 300 * time.Millisecond })
	start := time.Now()
	res, err := se.Execute(context.Background(), protocol.ShellRequest{Command: `echo before; sleep 30 & sleep 30 & wait`, TimeoutMs: 250})
	require.Nil(t, res)
	require.Equal(t, protocol.CodeTaskTimeout, protocol.ErrorCode(err))
	require.Less(t, time.Since(start), 3*time.Second)
	var ae *protocol.APIError
	require.ErrorAs(t, err, &ae)
	require.Contains(t, ae.Details["stdout"], "before")
	require.Equal(t, false, ae.Details["truncated"])
}

func TestShellExecuteOutputLimit(t *testing.T) {
	se := newTestShellExecutor(t, nil)
	res, err := se.Execute(context.Background(), protocol.ShellRequest{Command: `seq 1 5000`, MaxOutputSize: 100})
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode)
	require.True(t, res.Truncated)
	require.LessOrEqual(t, len(res.Stdout), 100)
}

func TestShellExecuteValidation(t *testing.T) {
	se := newTestShellExecutor(t, nil)
	_, err := se.Execute(context.Background(), protocol.ShellRequest{Command: ""})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	_, err = se.Execute(context.Background(), protocol.ShellRequest{Command: "true", Interactive: true})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	_, err = se.Execute(context.Background(), protocol.ShellRequest{Command: "true", Shell: "/no/such/shell"})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	_, err = se.Execute(context.Background(), protocol.ShellRequest{Command: "true", WorkingDir: "/definitely/not/a/dir"})
	require.Equal(t, protocol.CodeToolExecutionFailed, protocol.ErrorCode(err))
}

func TestParseSignalAndProcessHelpers(t *testing.T) {
	sig, err := ParseSignal("")
	require.NoError(t, err)
	require.Equal(t, "terminated", sig.String())
	sig, err = ParseSignal("kill")
	require.NoError(t, err)
	require.Equal(t, "killed", sig.String())
	sig, err = ParseSignal("SIGUSR1")
	require.NoError(t, err)
	require.Equal(t, "user defined signal 1", sig.String())
	sig, err = ParseSignal("9")
	require.NoError(t, err)
	require.Equal(t, "killed", sig.String())
	_, err = ParseSignal("bogus")
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	identity, err := ProcessIdentity(os.Getpid())
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(identity, "starttime:"))
	require.True(t, ProcessAliveWithIdentity(os.Getpid(), identity))
	require.False(t, ProcessAliveWithIdentity(os.Getpid(), "starttime:0"))
	require.False(t, ProcessAliveWithIdentity(1, "starttime:0"))
	require.False(t, ProcessAliveWithIdentity(0, identity))

	st, err := parseProcStat("1234 (my (weird) proc) S 1 1234 1234 0 -1 4194304 100 0 0 0 11 22 0 0 20 0 3 0 987654 1000 50")
	require.NoError(t, err)
	require.Equal(t, "S", st.State)
	require.Equal(t, 1, st.PPID)
	require.Equal(t, 1234, st.Pgrp)
	require.Equal(t, uint64(11), st.Utime)
	require.Equal(t, uint64(22), st.Stime)
	require.Equal(t, uint64(987654), st.StartTime)
	require.Equal(t, int64(50), st.RSSPages)
	_, err = parseProcStat("malformed")
	require.Error(t, err)
}

func TestBuildEnv(t *testing.T) {
	env, err := BuildEnv(map[string]string{"ZZZ_TEST": "1", "AAA_TEST": "2"})
	require.NoError(t, err)
	require.Equal(t, "ZZZ_TEST=1", env[len(env)-1])
	require.Equal(t, "AAA_TEST=2", env[len(env)-2])
	_, err = BuildEnv(map[string]string{"BAD=KEY": "1"})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
	_, err = BuildEnv(map[string]string{"OK": "bad\x00value"})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
}

var _ = json.RawMessage{}
