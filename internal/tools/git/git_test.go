package git

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/internal/runtime"
	"ssh-remote-mcp/pkg/protocol"
)

func runGitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, string(out))
}

func TestGitStatusAndDiff(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	runGitCmd(t, repo, "init", "-q")
	runGitCmd(t, repo, "checkout", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\ntwo\n"), 0o644))
	runGitCmd(t, repo, "add", "a.txt")
	runGitCmd(t, repo, "commit", "-q", "-m", "init")

	guard, err := runtime.NewPathGuard([]string{root})
	require.NoError(t, err)
	statusTool := NewGitStatus(guard)
	diffTool := NewGitDiff(guard)

	// Clean repository.
	res, err := statusTool.Execute(context.Background(), json.RawMessage(`{"path":"`+repo+`"}`))
	require.NoError(t, err)
	var sr StatusResult
	require.NoError(t, json.Unmarshal(res.Data, &sr))
	require.Equal(t, "main", sr.Branch)
	require.True(t, sr.Clean)
	require.Empty(t, sr.Files)

	// Modify, add untracked, stage a rename.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\nTWO\nthree\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "new.txt"), []byte("new\n"), 0o644))

	res, err = statusTool.Execute(context.Background(), json.RawMessage(`{"path":"`+repo+`"}`))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res.Data, &sr))
	require.False(t, sr.Clean)
	require.Equal(t, "main", sr.Branch)
	statuses := map[string]string{}
	for _, f := range sr.Files {
		statuses[f.Path] = f.Status
	}
	require.Equal(t, " M", statuses["a.txt"])
	require.Equal(t, "??", statuses["new.txt"])

	res, err = diffTool.Execute(context.Background(), json.RawMessage(`{"path":"`+repo+`"}`))
	require.NoError(t, err)
	var dr DiffResult
	require.NoError(t, json.Unmarshal(res.Data, &dr))
	require.Contains(t, dr.Diff, "-two")
	require.Contains(t, dr.Diff, "+TWO")
	require.False(t, dr.Truncated)

	// Diff against explicit target.
	res, err = diffTool.Execute(context.Background(), json.RawMessage(`{"path":"`+repo+`","target":"HEAD"}`))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res.Data, &dr))
	require.Contains(t, dr.Diff, "+three")

	// Invalid target (option injection attempt).
	_, err = diffTool.Execute(context.Background(), json.RawMessage(`{"path":"`+repo+`","target":"--output=/tmp/x"}`))
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	// Not a git repository.
	plain := filepath.Join(root, "plain")
	require.NoError(t, os.MkdirAll(plain, 0o755))
	_, err = statusTool.Execute(context.Background(), json.RawMessage(`{"path":"`+plain+`"}`))
	require.Equal(t, protocol.CodeToolExecutionFailed, protocol.ErrorCode(err))
	require.True(t, strings.Contains(strings.ToLower(err.Error()), "not a git repository"))

	// Outside allowed root.
	_, err = statusTool.Execute(context.Background(), json.RawMessage(`{"path":"/etc"}`))
	require.Equal(t, protocol.CodePermissionDenied, protocol.ErrorCode(err))
}
