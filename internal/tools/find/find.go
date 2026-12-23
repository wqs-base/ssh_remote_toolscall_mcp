// Package find implements the native find tool.
package find

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"ssh-remote-mcp/internal/runtime"
	"ssh-remote-mcp/pkg/protocol"
)

var schema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "minLength": 1, "description": "Absolute root path to search"},
    "name": {"type": "string", "description": "Glob pattern matched against the base name, e.g. *.go"},
    "type": {"type": "string", "enum": ["file", "dir", "symlink"], "description": "Restrict results to this entry type"},
    "max_depth": {"type": "integer", "minimum": 0, "description": "Maximum depth below path (0 = unlimited)"},
    "max_results": {"type": "integer", "minimum": 1, "maximum": 5000, "default": 1000, "description": "Maximum number of paths to return"}
  },
  "required": ["path"],
  "additionalProperties": false
}`)

type args struct {
	Path       string `json:"path"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	MaxDepth   int    `json:"max_depth"`
	MaxResults int    `json:"max_results"`
}

// Result is the structured find output.
type Result struct {
	Paths     []string `json:"paths"`
	Total     int      `json:"total"`
	Truncated bool     `json:"truncated"`
}

type tool struct{ guard *runtime.PathGuard }

// New creates the find tool.
func New(guard *runtime.PathGuard) runtime.Tool { return &tool{guard: guard} }

func (t *tool) Name() string { return "find" }
func (t *tool) Description() string {
	return "Find files, directories or symlinks below a path by name glob and type."
}
func (t *tool) InputSchema() json.RawMessage {
	return schema
}

func (t *tool) Execute(ctx context.Context, raw json.RawMessage) (*protocol.ToolResult, error) {
	var a args
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid arguments: %v", err)
	}
	switch a.Type {
	case "", "file", "dir", "symlink":
	default:
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid type %q", a.Type)
	}
	if a.Name != "" {
		if _, err := filepath.Match(a.Name, "probe"); err != nil {
			return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid name pattern %q: %v", a.Name, err)
		}
	}
	maxResults := a.MaxResults
	if maxResults <= 0 {
		maxResults = 1000
	}
	root, err := t.guard.Resolve(a.Path, true)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(root); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "stat %s: %v", root, err)
	}

	res := &Result{Paths: make([]string, 0)}

	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if path == root {
				return walkErr
			}
			return nil
		}
		depth := relDepth(root, path)
		if a.MaxDepth > 0 && depth > a.MaxDepth {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if path != root {
			if matches(a, d, path) {
				res.Paths = append(res.Paths, path)
				if len(res.Paths) >= maxResults {
					res.Truncated = true
					return filepath.SkipAll
				}
			}
		} else if matches(a, d, path) {
			res.Paths = append(res.Paths, path)
			if len(res.Paths) >= maxResults {
				res.Truncated = true
				return filepath.SkipAll
			}
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, filepath.SkipAll) {
		if errors.Is(walkErr, context.Canceled) || errors.Is(walkErr, context.DeadlineExceeded) {
			return nil, protocol.NewAPIErrorf(protocol.CodeTaskTimeout, "find cancelled: %v", walkErr)
		}
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "walk %s: %v", root, walkErr)
	}
	res.Total = len(res.Paths)
	data, err := json.Marshal(res)
	if err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInternalError, "encode result: %v", err)
	}
	return &protocol.ToolResult{Success: true, Data: data, Metadata: protocol.ToolMetadata{Truncated: res.Truncated}}, nil
}

func matches(a args, d fs.DirEntry, path string) bool {
	if a.Type != "" {
		typ := d.Type()
		switch a.Type {
		case "file":
			if !typ.IsRegular() {
				return false
			}
		case "dir":
			if !d.IsDir() {
				return false
			}
		case "symlink":
			if typ&os.ModeSymlink == 0 {
				return false
			}
		}
	}
	if a.Name != "" {
		matched, err := filepath.Match(a.Name, filepath.Base(path))
		if err != nil || !matched {
			return false
		}
	}
	return true
}

func relDepth(root, path string) int {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." {
		return 0
	}
	return strings.Count(rel, string(filepath.Separator)) + 1
}
