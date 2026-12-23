package find

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/internal/runtime"
	"ssh-remote-mcp/pkg/protocol"
)

func TestFind(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "a", "b", "c"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "top.txt"), []byte("1"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "a", "one.txt"), []byte("1"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "a", "two.log"), []byte("1"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "a", "b", "c", "deep.txt"), []byte("1"), 0o644))
	require.NoError(t, os.Symlink(filepath.Join(root, "top.txt"), filepath.Join(root, "a", "link.txt")))

	guard, err := runtime.NewPathGuard([]string{root})
	require.NoError(t, err)
	tool := New(guard)
	run := func(args map[string]any) (*Result, *protocol.ToolResult, error) {
		raw, _ := json.Marshal(args)
		res, err := tool.Execute(context.Background(), raw)
		if err != nil {
			return nil, nil, err
		}
		var out Result
		require.NoError(t, json.Unmarshal(res.Data, &out))
		return &out, res, nil
	}

	out, _, err := run(map[string]any{"path": root, "name": "*.txt", "type": "file"})
	require.NoError(t, err)
	require.Equal(t, 3, out.Total)
	require.ElementsMatch(t, []string{
		filepath.Join(root, "top.txt"),
		filepath.Join(root, "a", "one.txt"),
		filepath.Join(root, "a", "b", "c", "deep.txt"),
	}, out.Paths)

	out, _, err = run(map[string]any{"path": root, "type": "dir"})
	require.NoError(t, err)
	require.Equal(t, 4, out.Total, "root and its three subdirectories")
	require.Contains(t, out.Paths, root)

	out, _, err = run(map[string]any{"path": root, "type": "symlink"})
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Join(root, "a", "link.txt")}, out.Paths)

	out, _, err = run(map[string]any{"path": root, "name": "*.txt", "max_depth": 2})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{filepath.Join(root, "top.txt"), filepath.Join(root, "a", "one.txt"), filepath.Join(root, "a", "link.txt")}, out.Paths)

	out, res, err := run(map[string]any{"path": root, "type": "file", "max_results": 2})
	require.NoError(t, err)
	require.Equal(t, 2, out.Total)
	require.True(t, out.Truncated)
	require.True(t, res.Metadata.Truncated)

	// Single file root.
	out, _, err = run(map[string]any{"path": filepath.Join(root, "top.txt"), "name": "*.txt"})
	require.NoError(t, err)
	require.Equal(t, 1, out.Total)

	// Invalid type/name.
	_, _, err = run(map[string]any{"path": root, "type": "socket"})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
	_, _, err = run(map[string]any{"path": root, "name": "["})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
	_, _, err = run(map[string]any{"path": "/etc"})
	require.Equal(t, protocol.CodePermissionDenied, protocol.ErrorCode(err))
}
