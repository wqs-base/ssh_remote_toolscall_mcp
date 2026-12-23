package process

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/pkg/protocol"
)

func TestPSTool(t *testing.T) {
	tool := NewPS()
	res, err := tool.Execute(context.Background(), json.RawMessage(`{"filter":"","sort":"pid","limit":5}`))
	require.NoError(t, err)
	var out PSResult
	require.NoError(t, json.Unmarshal(res.Data, &out))
	require.Equal(t, 5, len(out.Processes))
	require.Greater(t, out.Total, 5)
	require.True(t, out.Truncated)
	require.Equal(t, 1, out.Processes[0].PID)

	// Filter by our own PID and check fields.
	pid := os.Getpid()
	raw, _ := json.Marshal(map[string]any{"filter": strconv.Itoa(pid), "limit": 1000})
	res, err = tool.Execute(context.Background(), raw)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res.Data, &out))
	found := false
	for _, p := range out.Processes {
		if p.PID == pid {
			found = true
			require.NotEmpty(t, p.Name)
			require.NotEmpty(t, p.Command)
			require.NotEmpty(t, p.State)
			require.Greater(t, p.StartTimeTicks, uint64(0))
		}
	}
	require.True(t, found)

	// Sort by mem does not fail.
	res, err = tool.Execute(context.Background(), json.RawMessage(`{"sort":"mem","limit":3}`))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res.Data, &out))
	require.Len(t, out.Processes, 3)

	// Invalid sort.
	_, err = tool.Execute(context.Background(), json.RawMessage(`{"sort":"bogus"}`))
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
}

func TestKillTool(t *testing.T) {
	tool := NewKill()
	ctx := context.Background()

	// Refuse pid <= 1 and self.
	_, err := tool.Execute(ctx, json.RawMessage(`{"pid":1}`))
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
	self := map[string]any{"pid": os.Getpid()}
	raw, _ := json.Marshal(self)
	_, err = tool.Execute(ctx, raw)
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	// Missing process.
	_, err = tool.Execute(ctx, json.RawMessage(`{"pid":999999}`))
	require.Equal(t, protocol.CodeToolExecutionFailed, protocol.ErrorCode(err))

	// Start a child, verify identity mismatch is rejected, then kill it.
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	pid := cmd.Process.Pid
	identity, err := processIdentity(pid)
	require.NoError(t, err)

	raw, _ = json.Marshal(map[string]any{"pid": pid, "signal": "TERM", "start_identity": "starttime:1"})
	_, err = tool.Execute(ctx, raw)
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	raw, _ = json.Marshal(map[string]any{"pid": pid, "signal": "TERM", "start_identity": identity})
	res, err := tool.Execute(ctx, raw)
	require.NoError(t, err)
	var kr KillResult
	require.NoError(t, json.Unmarshal(res.Data, &kr))
	require.True(t, kr.Delivered)
	require.Equal(t, "TERM", kr.Signal)
	require.Equal(t, identity, kr.StartIdentity)

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("child process was not terminated")
	}

	// Invalid signal.
	_, err = tool.Execute(ctx, json.RawMessage(`{"pid":999999,"signal":"NOPE"}`))
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
}

func processIdentity(pid int) (string, error) {
	st, _, err := readProcStatFull(pid)
	if err != nil {
		return "", err
	}
	return "starttime:" + strconv.FormatUint(st.StartTime, 10), nil
}
