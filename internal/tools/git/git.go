// Package git implements the git_status and git_diff native tools. Git is
// invoked directly as a process without a shell; arguments are never
// concatenated into a command string.
package git

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"ssh-remote-mcp/internal/runtime"
	"ssh-remote-mcp/pkg/protocol"
)

const (
	gitTimeout   = 15 * time.Second
	maxDiffBytes = 1 << 20
)

var statusSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "minLength": 1, "description": "Absolute path inside a git repository"}
  },
  "required": ["path"],
  "additionalProperties": false
}`)

var diffSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "minLength": 1, "description": "Absolute path inside a git repository"},
    "target": {"type": "string", "description": "Optional git revision/ref to diff against; defaults to HEAD (working tree vs HEAD)"}
  },
  "required": ["path"],
  "additionalProperties": false
}`)

type pathArgs struct {
	Path string `json:"path"`
}

type diffArgs struct {
	Path   string `json:"path"`
	Target string `json:"target"`
}

// FileStatus describes one changed path from git status.
type FileStatus struct {
	Status   string `json:"status"`
	Path     string `json:"path"`
	OrigPath string `json:"orig_path,omitempty"`
}

// StatusResult is the structured git_status output.
type StatusResult struct {
	Path     string       `json:"path"`
	Branch   string       `json:"branch,omitempty"`
	Upstream string       `json:"upstream,omitempty"`
	Ahead    int          `json:"ahead"`
	Behind   int          `json:"behind"`
	Detached bool         `json:"detached"`
	Clean    bool         `json:"clean"`
	Files    []FileStatus `json:"files"`
}

// DiffResult is the structured git_diff output.
type DiffResult struct {
	Path      string `json:"path"`
	Target    string `json:"target,omitempty"`
	Diff      string `json:"diff"`
	Truncated bool   `json:"truncated"`
}

type base struct {
	guard *runtime.PathGuard
}

func resolveRepoDir(guard *runtime.PathGuard, path string) (string, error) {
	resolved, err := guard.Resolve(path, true)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "stat %s: %v", resolved, err)
	}
	if !info.IsDir() {
		return "", protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "path is not a directory: %s", resolved)
	}
	return resolved, nil
}

func runGit(ctx context.Context, dir string, args ...string) (stdout, stderr string, exitCode int, err error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	if runErr != nil {
		var execErr *exec.Error
		if errors.As(runErr, &execErr) {
			return "", "", -1, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "git executable not available: %v", runErr)
		}
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			if ctx.Err() != nil {
				return outBuf.String(), errBuf.String(), -1, protocol.NewAPIErrorf(protocol.CodeTaskTimeout, "git command timed out")
			}
			return outBuf.String(), errBuf.String(), exitErr.ExitCode(), nil
		}
		return "", "", -1, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "run git: %v", runErr)
	}
	return outBuf.String(), errBuf.String(), 0, nil
}

// ---------------------------------------------------------------------------
// git_status

type statusTool struct{ base }

// NewGitStatus creates the git_status tool.
func NewGitStatus(guard *runtime.PathGuard) runtime.Tool {
	return &statusTool{base{guard: guard}}
}

func (t *statusTool) Name() string { return "git_status" }
func (t *statusTool) Description() string {
	return "Return branch, upstream, ahead/behind counts and changed files for a git repository."
}
func (t *statusTool) InputSchema() json.RawMessage { return statusSchema }

func (t *statusTool) Execute(ctx context.Context, raw json.RawMessage) (*protocol.ToolResult, error) {
	var a pathArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid arguments: %v", err)
	}
	dir, err := resolveRepoDir(t.guard, a.Path)
	if err != nil {
		return nil, err
	}
	stdout, stderr, code, err := runGit(ctx, dir, "status", "--porcelain=v1", "-b")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "git status failed (exit %d): %s", code, strings.TrimSpace(stderr))
	}
	res := &StatusResult{Path: dir, Files: make([]FileStatus, 0)}
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "## ") {
			parseBranchHeader(strings.TrimPrefix(line, "## "), res)
			continue
		}
		if len(line) < 4 {
			continue
		}
		xy := line[:2]
		rest := line[3:]
		fs := FileStatus{Status: xy}
		if (xy[0] == 'R' || xy[0] == 'C') && strings.Contains(rest, " -> ") {
			parts := strings.SplitN(rest, " -> ", 2)
			fs.OrigPath = parts[0]
			fs.Path = parts[1]
		} else {
			fs.Path = rest
		}
		res.Files = append(res.Files, fs)
	}
	res.Clean = len(res.Files) == 0
	data, _ := json.Marshal(res)
	return &protocol.ToolResult{Success: true, Data: data}, nil
}

func parseBranchHeader(header string, res *StatusResult) {
	// Examples:
	//   main...origin/main [ahead 1, behind 2]
	//   main...origin/main
	//   main
	//   HEAD (no branch)
	//   No commits yet on main
	if strings.HasPrefix(header, "No commits yet on ") {
		res.Branch = strings.TrimPrefix(header, "No commits yet on ")
		return
	}
	if header == "HEAD (no branch)" {
		res.Detached = true
		return
	}
	rest := header
	if idx := strings.LastIndex(rest, " ["); idx >= 0 && strings.HasSuffix(rest, "]") {
		bracket := rest[idx+2 : len(rest)-1]
		rest = rest[:idx]
		for _, part := range strings.Split(bracket, ",") {
			fields := strings.Fields(strings.TrimSpace(part))
			if len(fields) == 2 {
				n, _ := strconv.Atoi(fields[1])
				switch fields[0] {
				case "ahead":
					res.Ahead = n
				case "behind":
					res.Behind = n
				}
			}
		}
	}
	if idx := strings.Index(rest, "..."); idx >= 0 {
		res.Branch = rest[:idx]
		res.Upstream = rest[idx+3:]
	} else {
		res.Branch = rest
	}
}

// ---------------------------------------------------------------------------
// git_diff

type diffTool struct{ base }

// NewGitDiff creates the git_diff tool.
func NewGitDiff(guard *runtime.PathGuard) runtime.Tool {
	return &diffTool{base{guard: guard}}
}

func (t *diffTool) Name() string { return "git_diff" }
func (t *diffTool) Description() string {
	return "Return the git diff of the working tree against HEAD or a given revision."
}
func (t *diffTool) InputSchema() json.RawMessage {
	return diffSchema
}

func (t *diffTool) Execute(ctx context.Context, raw json.RawMessage) (*protocol.ToolResult, error) {
	var a diffArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid arguments: %v", err)
	}
	if strings.HasPrefix(a.Target, "-") || strings.ContainsAny(a.Target, " \t\r\n\x00") {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid target revision %q", a.Target)
	}
	dir, err := resolveRepoDir(t.guard, a.Path)
	if err != nil {
		return nil, err
	}
	args := []string{"diff"}
	target := a.Target
	if target == "" {
		target = "HEAD"
	}
	args = append(args, target, "--")
	stdout, stderr, code, err := runGit(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		if a.Target == "" && (strings.Contains(stderr, "ambiguous argument 'HEAD'") || strings.Contains(stderr, "unknown revision") || strings.Contains(stderr, "bad revision")) {
			// Repository without commits yet: fall back to unstaged diff.
			stdout, stderr, code, err = runGit(ctx, dir, "diff", "--")
			if err != nil {
				return nil, err
			}
			target = ""
		}
		if code != 0 {
			return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "git diff failed (exit %d): %s", code, strings.TrimSpace(stderr))
		}
	}
	truncated := false
	if len(stdout) > maxDiffBytes {
		stdout = stdout[:maxDiffBytes]
		truncated = true
	}
	res := &DiffResult{Path: dir, Target: target, Diff: stdout, Truncated: truncated}
	data, _ := json.Marshal(res)
	return &protocol.ToolResult{Success: true, Data: data, Metadata: protocol.ToolMetadata{Truncated: truncated}}, nil
}
