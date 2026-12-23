package grep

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

func TestGrep(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "app.log"), []byte("INFO ok\nERROR first\nWARN x\nERROR second\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "sub", "deep.log"), []byte("ERROR deep\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "sub", "other.txt"), []byte("ERROR txt\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "bin.log"), []byte("ERROR\x00binary\n"), 0o644))
	require.NoError(t, os.Symlink("/etc/passwd", filepath.Join(root, "escape.log")))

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

	// Recursive search skips binary files and symlinks.
	out, res, err := run(map[string]any{"pattern": "ERROR", "path": root})
	require.NoError(t, err)
	require.Equal(t, 4, out.Total)
	require.False(t, out.Truncated)
	require.False(t, res.Metadata.Truncated)
	files := map[string]bool{}
	for _, m := range out.Matches {
		files[m.File] = true
		require.NotEmpty(t, m.Content)
		require.Greater(t, m.Line, 0)
	}
	require.True(t, files[filepath.Join(root, "app.log")])
	require.True(t, files[filepath.Join(root, "sub", "deep.log")])
	require.True(t, files[filepath.Join(root, "sub", "other.txt")])
	require.False(t, files[filepath.Join(root, "bin.log")])
	require.False(t, files[filepath.Join(root, "escape.log")])

	// Non-recursive.
	out, _, err = run(map[string]any{"pattern": "ERROR", "path": root, "recursive": false})
	require.NoError(t, err)
	require.Equal(t, 2, out.Total)
	require.Equal(t, filepath.Join(root, "app.log"), out.Matches[0].File)
	require.Equal(t, 2, out.Matches[0].Line)
	require.Equal(t, "ERROR first", out.Matches[0].Content)

	// Include and exclude filters.
	out, _, err = run(map[string]any{"pattern": "ERROR", "path": root, "include": "*.log", "exclude": "app.log"})
	require.NoError(t, err)
	require.Equal(t, 1, out.Total)
	require.Equal(t, "ERROR deep", out.Matches[0].Content)

	// max_results truncates.
	out, res, err = run(map[string]any{"pattern": "ERROR", "path": root, "max_results": 1})
	require.NoError(t, err)
	require.Equal(t, 1, out.Total)
	require.True(t, out.Truncated)
	require.True(t, res.Metadata.Truncated)

	// Single file path.
	out, _, err = run(map[string]any{"pattern": "^WARN", "path": filepath.Join(root, "app.log")})
	require.NoError(t, err)
	require.Equal(t, 1, out.Total)
	require.Equal(t, 3, out.Matches[0].Line)

	// Regex feature and no matches.
	out, _, err = run(map[string]any{"pattern": "ERROR (first|second)$", "path": filepath.Join(root, "app.log")})
	require.NoError(t, err)
	require.Equal(t, 2, out.Total)
	out, _, err = run(map[string]any{"pattern": "NOMATCH", "path": root})
	require.NoError(t, err)
	require.Equal(t, 0, out.Total)
	require.NotNil(t, out.Matches)

	// Invalid regex.
	_, _, err = run(map[string]any{"pattern": "(", "path": root})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	// Missing path / outside root.
	_, _, err = run(map[string]any{"pattern": "x", "path": filepath.Join(root, "missing")})
	require.Equal(t, protocol.CodeToolExecutionFailed, protocol.ErrorCode(err))
	_, _, err = run(map[string]any{"pattern": "x", "path": "/etc"})
	require.Equal(t, protocol.CodePermissionDenied, protocol.ErrorCode(err))
}
