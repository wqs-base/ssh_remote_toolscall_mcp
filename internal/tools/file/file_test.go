package file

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

func setupGuard(t *testing.T) (*runtime.PathGuard, string) {
	t.Helper()
	root := t.TempDir()
	guard, err := runtime.NewPathGuard([]string{root})
	require.NoError(t, err)
	return guard, root
}

func execTool(t *testing.T, tool runtime.Tool, args map[string]any) (*protocol.ToolResult, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	return tool.Execute(context.Background(), raw)
}

func TestWriteReadEditFile(t *testing.T) {
	guard, root := setupGuard(t)
	ctx := context.Background()

	writeTool := NewWriteFile(guard)
	path := filepath.Join(root, "hello.txt")
	res, err := execTool(t, writeTool, map[string]any{"path": path, "content": "line1\nline2\nline3\n", "mode": "0600"})
	require.NoError(t, err)
	var wr WriteResult
	require.NoError(t, json.Unmarshal(res.Data, &wr))
	require.True(t, wr.Created)
	require.Equal(t, "0600", wr.Mode)
	require.Equal(t, 18, wr.BytesWritten)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// Overwrite preserves mode and reports created=false.
	res, err = execTool(t, writeTool, map[string]any{"path": path, "content": "a\nb\nc\nd\n"})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res.Data, &wr))
	require.False(t, wr.Created)
	require.Equal(t, "0600", wr.Mode)
	info, _ = os.Stat(path)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// Invalid mode.
	_, err = execTool(t, writeTool, map[string]any{"path": path, "content": "x", "mode": "999"})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	// Parent directory must exist.
	_, err = execTool(t, writeTool, map[string]any{"path": filepath.Join(root, "missing", "f.txt"), "content": "x"})
	require.Equal(t, protocol.CodeToolExecutionFailed, protocol.ErrorCode(err))

	readTool := NewReadFile(guard)
	res, err = execTool(t, readTool, map[string]any{"path": path, "offset": 2, "limit": 2})
	require.NoError(t, err)
	var rr ReadResult
	require.NoError(t, json.Unmarshal(res.Data, &rr))
	require.Equal(t, "b\nc", rr.Content)
	require.Equal(t, 2, rr.StartLine)
	require.Equal(t, 3, rr.EndLine)
	require.Equal(t, 4, rr.TotalLines)
	require.False(t, rr.EOF)

	res, err = execTool(t, readTool, map[string]any{"path": path})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res.Data, &rr))
	require.Equal(t, "a\nb\nc\nd", rr.Content)
	require.True(t, rr.EOF)
	require.Equal(t, 4, rr.TotalLines)

	// Reading a directory is rejected.
	_, err = execTool(t, readTool, map[string]any{"path": root})
	require.Equal(t, protocol.CodeToolExecutionFailed, protocol.ErrorCode(err))

	editTool := NewEditFile(guard)
	res, err = execTool(t, editTool, map[string]any{"path": path, "old_text": "b", "new_text": "B"})
	require.NoError(t, err)
	var er EditResult
	require.NoError(t, json.Unmarshal(res.Data, &er))
	require.Equal(t, 1, er.Replacements)
	content, _ := os.ReadFile(path)
	require.Equal(t, "a\nB\nc\nd\n", string(content))

	// Not found.
	_, err = execTool(t, editTool, map[string]any{"path": path, "old_text": "zzz", "new_text": "y"})
	require.Equal(t, protocol.CodeToolExecutionFailed, protocol.ErrorCode(err))
	// Ambiguous.
	_, err = execTool(t, editTool, map[string]any{"path": path, "old_text": "\n", "new_text": "x"})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
	// Empty old_text.
	_, err = execTool(t, editTool, map[string]any{"path": path, "old_text": "", "new_text": "x"})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	_ = ctx
}

func TestPathBoundaryAndSymlinkEscape(t *testing.T) {
	guard, root := setupGuard(t)
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	require.NoError(t, os.WriteFile(secret, []byte("secret"), 0o600))
	require.NoError(t, os.Symlink(secret, filepath.Join(root, "link-out")))

	readTool := NewReadFile(guard)
	_, err := execTool(t, readTool, map[string]any{"path": secret})
	require.Equal(t, protocol.CodePermissionDenied, protocol.ErrorCode(err))
	_, err = execTool(t, readTool, map[string]any{"path": filepath.Join(root, "link-out")})
	require.Equal(t, protocol.CodePermissionDenied, protocol.ErrorCode(err))
	_, err = execTool(t, readTool, map[string]any{"path": "relative.txt"})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	writeTool := NewWriteFile(guard)
	_, err = execTool(t, writeTool, map[string]any{"path": filepath.Join(root, "link-out"), "content": "overwritten"})
	require.Equal(t, protocol.CodePermissionDenied, protocol.ErrorCode(err))
	content, _ := os.ReadFile(secret)
	require.Equal(t, "secret", string(content), "write through escaping symlink must not happen")

	// A symlink inside the root pointing to another inside path is allowed.
	inside := filepath.Join(root, "inside.txt")
	require.NoError(t, os.WriteFile(inside, []byte("inside"), 0o600))
	require.NoError(t, os.Symlink(inside, filepath.Join(root, "link-in")))
	res, err := execTool(t, readTool, map[string]any{"path": filepath.Join(root, "link-in")})
	require.NoError(t, err)
	var rr ReadResult
	require.NoError(t, json.Unmarshal(res.Data, &rr))
	require.Equal(t, "inside", rr.Content)
	require.Equal(t, inside, rr.Path)
}

func TestListDirAndFileStat(t *testing.T) {
	guard, root := setupGuard(t)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "a", "b"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "a", "f1.txt"), []byte("hello"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "a", "b", "f2.txt"), []byte("world!"), 0o640))
	require.NoError(t, os.Symlink(filepath.Join(root, "a", "f1.txt"), filepath.Join(root, "a", "link")))

	listTool := NewListDir(guard)
	res, err := execTool(t, listTool, map[string]any{"path": filepath.Join(root, "a")})
	require.NoError(t, err)
	var lr ListResult
	require.NoError(t, json.Unmarshal(res.Data, &lr))
	require.Equal(t, 3, lr.Total)
	types := map[string]string{}
	for _, e := range lr.Entries {
		types[e.Name] = e.Type
	}
	require.Equal(t, "file", types["f1.txt"])
	require.Equal(t, "dir", types["b"])
	require.Equal(t, "symlink", types["link"])

	res, err = execTool(t, listTool, map[string]any{"path": filepath.Join(root, "a"), "recursive": true})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res.Data, &lr))
	require.Equal(t, 4, lr.Total)
	require.False(t, lr.Truncated)

	_, err = execTool(t, listTool, map[string]any{"path": filepath.Join(root, "a", "f1.txt")})
	require.Equal(t, protocol.CodeToolExecutionFailed, protocol.ErrorCode(err))

	statTool := NewFileStat(guard)
	res, err = execTool(t, statTool, map[string]any{"path": filepath.Join(root, "a", "f1.txt")})
	require.NoError(t, err)
	var sr StatResult
	require.NoError(t, json.Unmarshal(res.Data, &sr))
	require.Equal(t, "file", sr.Type)
	require.Equal(t, int64(5), sr.Size)
	require.Equal(t, "0644", sr.Mode)
	require.False(t, sr.IsSymlink)
	require.Greater(t, sr.Nlink, uint64(0))

	res, err = execTool(t, statTool, map[string]any{"path": filepath.Join(root, "a", "link")})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res.Data, &sr))
	require.True(t, sr.IsSymlink)
	require.Equal(t, filepath.Join(root, "a", "f1.txt"), sr.LinkTarget)
	require.Equal(t, int64(5), sr.Size)
}
