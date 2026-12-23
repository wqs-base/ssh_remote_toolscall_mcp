package system

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/internal/runtime"
)

func TestSystemInfoTool(t *testing.T) {
	tool := NewSystemInfo()
	res, err := tool.Execute(context.Background(), json.RawMessage(`{}`))
	require.NoError(t, err)
	var info map[string]any
	require.NoError(t, json.Unmarshal(res.Data, &info))
	require.Equal(t, "linux", info["os"])
	require.NotEmpty(t, info["hostname"])
	require.NotEmpty(t, info["arch"])
	require.NotEmpty(t, info["user"])
	require.NotEmpty(t, info["kernel_release"])
	require.Greater(t, info["num_cpu"].(float64), float64(0))
	require.Greater(t, info["mem_total_bytes"].(float64), float64(0))
}

func TestDiskUsageTool(t *testing.T) {
	guard, err := runtime.NewPathGuard([]string{"/"})
	require.NoError(t, err)
	tool := NewDiskUsage(guard)

	res, err := tool.Execute(context.Background(), json.RawMessage(`{"path":"/"}`))
	require.NoError(t, err)
	var du DiskUsageResult
	require.NoError(t, json.Unmarshal(res.Data, &du))
	require.Equal(t, "/", du.Path)
	require.Greater(t, du.TotalBytes, uint64(0))
	require.LessOrEqual(t, du.UsedBytes, du.TotalBytes)
	require.GreaterOrEqual(t, du.UsedPercent, float64(0))
	require.LessOrEqual(t, du.UsedPercent, float64(100))
	require.NotEmpty(t, du.FSType)

	// Default path.
	res, err = tool.Execute(context.Background(), json.RawMessage(`{}`))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res.Data, &du))
	require.Equal(t, "/", du.Path)

	// Restricted guard denies outside paths.
	root := t.TempDir()
	restricted, err := runtime.NewPathGuard([]string{root})
	require.NoError(t, err)
	rt := NewDiskUsage(restricted)
	_, err = rt.Execute(context.Background(), json.RawMessage(`{"path":"/etc"}`))
	require.Error(t, err)
	res, err = rt.Execute(context.Background(), json.RawMessage(`{"path":"`+root+`"}`))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res.Data, &du))
	require.Equal(t, root, du.Path)
}
