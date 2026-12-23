// Package grep implements the native grep tool.
package grep

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"ssh-remote-mcp/internal/runtime"
	"ssh-remote-mcp/pkg/protocol"
)

const maxLineContentBytes = 4096

var schema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "pattern": {"type": "string", "minLength": 1, "description": "Go regular expression (RE2) to search for"},
    "path": {"type": "string", "minLength": 1, "description": "Absolute path of a file or directory to search"},
    "recursive": {"type": "boolean", "default": true, "description": "Recurse into subdirectories (default true)"},
    "include": {"type": "string", "description": "Glob matched against file base name, e.g. *.log"},
    "exclude": {"type": "string", "description": "Glob matched against file or directory base name to skip"},
    "max_results": {"type": "integer", "minimum": 1, "maximum": 1000, "default": 100, "description": "Maximum number of matches to return"}
  },
  "required": ["pattern", "path"],
  "additionalProperties": false
}`)

type args struct {
	Pattern    string `json:"pattern"`
	Path       string `json:"path"`
	Recursive  *bool  `json:"recursive"`
	Include    string `json:"include"`
	Exclude    string `json:"exclude"`
	MaxResults int    `json:"max_results"`
}

// Match is a single grep hit.
type Match struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	Content string `json:"content"`
}

// Result is the structured grep output.
type Result struct {
	Matches   []Match `json:"matches"`
	Total     int     `json:"total"`
	Truncated bool    `json:"truncated"`
}

type tool struct {
	guard *runtime.PathGuard
}

// New creates the grep tool.
func New(guard *runtime.PathGuard) runtime.Tool { return &tool{guard: guard} }

func (t *tool) Name() string { return "grep" }
func (t *tool) Description() string {
	return "Search files for lines matching a regular expression and return file, line number and content."
}
func (t *tool) InputSchema() json.RawMessage {
	return schema
}

func (t *tool) Execute(ctx context.Context, raw json.RawMessage) (*protocol.ToolResult, error) {
	var a args
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid arguments: %v", err)
	}
	re, err := regexp.Compile(a.Pattern)
	if err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid regular expression: %v", err)
	}
	recursive := true
	if a.Recursive != nil {
		recursive = *a.Recursive
	}
	maxResults := a.MaxResults
	if maxResults <= 0 {
		maxResults = 100
	}
	root, err := t.guard.Resolve(a.Path, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "stat %s: %v", root, err)
	}

	res := &Result{Matches: make([]Match, 0)}
	if !info.IsDir() {
		if err := searchFile(ctx, root, re, maxResults, res); err != nil {
			return nil, err
		}
		return makeResult(res)
	}

	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if path == root {
				return walkErr
			}
			return nil // skip unreadable entries
		}
		if path == root {
			return nil
		}
		if a.Exclude != "" {
			if matched, _ := filepath.Match(a.Exclude, d.Name()); matched {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		if d.IsDir() {
			if !recursive {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		if a.Include != "" {
			if matched, _ := filepath.Match(a.Include, d.Name()); !matched {
				return nil
			}
		}
		if err := searchFile(ctx, path, re, maxResults, res); err != nil {
			if errors.Is(err, errLimitReached) {
				return errLimitReached
			}
			return err
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, errLimitReached) {
		if errors.Is(walkErr, context.Canceled) || errors.Is(walkErr, context.DeadlineExceeded) {
			return nil, protocol.NewAPIErrorf(protocol.CodeTaskTimeout, "grep cancelled: %v", walkErr)
		}
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "walk %s: %v", root, walkErr)
	}
	return makeResult(res)
}

var errLimitReached = errors.New("result limit reached")

func makeResult(res *Result) (*protocol.ToolResult, error) {
	res.Total = len(res.Matches)
	data, err := json.Marshal(res)
	if err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInternalError, "encode result: %v", err)
	}
	return &protocol.ToolResult{
		Success:  true,
		Data:     data,
		Metadata: protocol.ToolMetadata{Truncated: res.Truncated},
	}, nil
}

func searchFile(ctx context.Context, path string, re *regexp.Regexp, maxResults int, res *Result) error {
	f, err := os.Open(path)
	if err != nil {
		return nil // unreadable file: skip
	}
	defer f.Close()
	// Skip binary files by looking for NUL bytes in the first 8 KiB.
	head := make([]byte, 8192)
	n, _ := f.Read(head)
	if bytes.IndexByte(head[:n], 0) >= 0 {
		return nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil
	}
	reader := bufio.NewReaderSize(f, 64<<10)
	lineNo := 0
	for {
		if lineNo%256 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			lineNo++
			trimmed := strings.TrimRight(line, "\r\n")
			if re.MatchString(trimmed) {
				content := trimmed
				if len(content) > maxLineContentBytes {
					content = content[:maxLineContentBytes] + "…[truncated]"
				}
				res.Matches = append(res.Matches, Match{File: path, Line: lineNo, Content: content})
				if len(res.Matches) >= maxResults {
					res.Truncated = true
					return errLimitReached
				}
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				return nil
			}
			return nil
		}
	}
}
