// Package file implements read_file, write_file, edit_file, list_dir and
// file_stat native tools.
package file

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"ssh-remote-mcp/internal/runtime"
	"ssh-remote-mcp/pkg/protocol"
)

const (
	defaultReadLimitLines = 200
	maxReadLimitLines     = 2000
	maxReadBytes          = 4 << 20
	maxEditFileBytes      = 32 << 20
	maxListEntries        = 5000
)

// ---------------------------------------------------------------------------
// read_file

var readSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "minLength": 1, "description": "Absolute file path"},
    "offset": {"type": "integer", "minimum": 1, "default": 1, "description": "1-based first line to return"},
    "limit": {"type": "integer", "minimum": 1, "maximum": 2000, "default": 200, "description": "Maximum number of lines to return"}
  },
  "required": ["path"],
  "additionalProperties": false
}`)

type readArgs struct {
	Path   string `json:"path"`
	Offset int    `json:"offset"`
	Limit  int    `json:"limit"`
}

// ReadResult is the structured read_file output.
type ReadResult struct {
	Path       string `json:"path"`
	Content    string `json:"content"`
	StartLine  int    `json:"start_line"`
	EndLine    int    `json:"end_line"`
	TotalLines int    `json:"total_lines"`
	EOF        bool   `json:"eof"`
	Truncated  bool   `json:"truncated"`
}

type readTool struct{ guard *runtime.PathGuard }

// NewReadFile creates the read_file tool.
func NewReadFile(guard *runtime.PathGuard) runtime.Tool { return &readTool{guard: guard} }

func (t *readTool) Name() string { return "read_file" }
func (t *readTool) Description() string {
	return "Read a UTF-8 text file by 1-based line offset and line limit."
}
func (t *readTool) InputSchema() json.RawMessage { return readSchema }

func (t *readTool) Execute(ctx context.Context, raw json.RawMessage) (*protocol.ToolResult, error) {
	var a readArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid arguments: %v", err)
	}
	if a.Offset < 0 {
		return nil, protocol.NewAPIError(protocol.CodeInvalidArgument, "offset must be >= 1")
	}
	if a.Offset == 0 {
		a.Offset = 1
	}
	if a.Limit <= 0 {
		a.Limit = defaultReadLimitLines
	}
	if a.Limit > maxReadLimitLines {
		a.Limit = maxReadLimitLines
	}
	path, err := t.guard.Resolve(a.Path, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "stat %s: %v", path, err)
	}
	if info.IsDir() {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "%s is a directory", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, mapOSError(err, path)
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 64<<10)
	res := &ReadResult{Path: path, StartLine: a.Offset}
	var selected []string
	var totalBytes int64
	lineNo := 0
	endLine := 0
	for {
		if lineNo%256 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, protocol.NewAPIErrorf(protocol.CodeTaskTimeout, "read_file cancelled: %v", err)
			}
		}
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			lineNo++
			trimmed := strings.TrimRight(line, "\r\n")
			if lineNo >= a.Offset && len(selected) < a.Limit {
				if totalBytes+int64(len(trimmed)) > maxReadBytes {
					res.Truncated = true
					res.EOF = false
					endLine = lineNo - 1
					break
				}
				selected = append(selected, trimmed)
				totalBytes += int64(len(trimmed)) + 1
				endLine = lineNo
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "read %s: %v", path, readErr)
		}
	}
	res.TotalLines = lineNo
	res.Content = strings.Join(selected, "\n")
	res.EndLine = endLine
	if res.StartLine > lineNo {
		res.StartLine = lineNo
	}
	if !res.Truncated {
		res.EOF = endLine >= lineNo
	}
	data, _ := json.Marshal(res)
	return &protocol.ToolResult{Success: true, Data: data, Metadata: protocol.ToolMetadata{Truncated: res.Truncated}}, nil
}

// ---------------------------------------------------------------------------
// write_file

var writeSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "minLength": 1, "description": "Absolute file path; the parent directory must exist"},
    "content": {"type": "string", "description": "Complete new file content"},
    "mode": {"type": "string", "pattern": "^[0-7]{3,4}$", "description": "Optional octal file mode such as 0644"}
  },
  "required": ["path", "content"],
  "additionalProperties": false
}`)

type writeArgs struct {
	Path    string  `json:"path"`
	Content string  `json:"content"`
	Mode    *string `json:"mode"`
}

// WriteResult is the structured write_file output.
type WriteResult struct {
	Path         string `json:"path"`
	BytesWritten int    `json:"bytes_written"`
	Mode         string `json:"mode"`
	Created      bool   `json:"created"`
}

type writeTool struct{ guard *runtime.PathGuard }

// NewWriteFile creates the write_file tool.
func NewWriteFile(guard *runtime.PathGuard) runtime.Tool { return &writeTool{guard: guard} }

func (t *writeTool) Name() string { return "write_file" }
func (t *writeTool) Description() string {
	return "Atomically create or overwrite a file with the given content and optional octal mode."
}
func (t *writeTool) InputSchema() json.RawMessage { return writeSchema }

func (t *writeTool) Execute(ctx context.Context, raw json.RawMessage) (*protocol.ToolResult, error) {
	var a writeArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid arguments: %v", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeTaskTimeout, "write_file cancelled: %v", err)
	}
	path, err := t.guard.Resolve(a.Path, false)
	if err != nil {
		return nil, err
	}
	parent := filepath.Dir(path)
	pinfo, err := os.Stat(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "parent directory does not exist: %s", parent)
		}
		return nil, mapOSError(err, parent)
	}
	if !pinfo.IsDir() {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "parent path is not a directory: %s", parent)
	}
	created := true
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		if info.IsDir() {
			return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "%s is a directory", path)
		}
		mode = info.Mode().Perm()
		created = false
	} else if !os.IsNotExist(err) {
		return nil, mapOSError(err, path)
	}
	if a.Mode != nil && *a.Mode != "" {
		parsed, err := parseMode(*a.Mode)
		if err != nil {
			return nil, err
		}
		mode = parsed
	}
	if err := atomicWriteFile(path, []byte(a.Content), mode); err != nil {
		return nil, mapOSError(err, path)
	}
	res := &WriteResult{Path: path, BytesWritten: len(a.Content), Mode: fmt.Sprintf("%04o", mode.Perm()), Created: created}
	data, _ := json.Marshal(res)
	return &protocol.ToolResult{Success: true, Data: data}, nil
}

func parseMode(s string) (os.FileMode, error) {
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil || v > 0o7777 {
		return 0, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid octal mode %q", s)
	}
	return os.FileMode(v), nil
}

func atomicWriteFile(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".remote-tool-write-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Chmod(mode.Perm()); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// edit_file

var editSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "minLength": 1, "description": "Absolute file path"},
    "old_text": {"type": "string", "minLength": 1, "description": "Exact text to replace; must occur exactly once"},
    "new_text": {"type": "string", "description": "Replacement text"}
  },
  "required": ["path", "old_text", "new_text"],
  "additionalProperties": false
}`)

type editArgs struct {
	Path    string `json:"path"`
	OldText string `json:"old_text"`
	NewText string `json:"new_text"`
}

// EditResult is the structured edit_file output.
type EditResult struct {
	Path         string `json:"path"`
	Replacements int    `json:"replacements"`
	BytesWritten int    `json:"bytes_written"`
}

type editTool struct{ guard *runtime.PathGuard }

// NewEditFile creates the edit_file tool.
func NewEditFile(guard *runtime.PathGuard) runtime.Tool { return &editTool{guard: guard} }

func (t *editTool) Name() string { return "edit_file" }
func (t *editTool) Description() string {
	return "Replace a unique exact text occurrence in a file and write it back atomically."
}
func (t *editTool) InputSchema() json.RawMessage { return editSchema }

func (t *editTool) Execute(ctx context.Context, raw json.RawMessage) (*protocol.ToolResult, error) {
	var a editArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid arguments: %v", err)
	}
	if a.OldText == "" {
		return nil, protocol.NewAPIError(protocol.CodeInvalidArgument, "old_text must not be empty")
	}
	path, err := t.guard.Resolve(a.Path, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, mapOSError(err, path)
	}
	if info.IsDir() {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "%s is a directory", path)
	}
	if info.Size() > maxEditFileBytes {
		return nil, protocol.NewAPIErrorf(protocol.CodeResourceLimit, "file %s is too large to edit (%d bytes, limit %d)", path, info.Size(), maxEditFileBytes)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, mapOSError(err, path)
	}
	count := strings.Count(string(content), a.OldText)
	if count == 0 {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "old_text not found in %s", path)
	}
	if count > 1 {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "old_text matches %d times in %s; it must be unique", count, path)
	}
	updated := strings.Replace(string(content), a.OldText, a.NewText, 1)
	if err := atomicWriteFile(path, []byte(updated), info.Mode().Perm()); err != nil {
		return nil, mapOSError(err, path)
	}
	res := &EditResult{Path: path, Replacements: 1, BytesWritten: len(updated)}
	data, _ := json.Marshal(res)
	return &protocol.ToolResult{Success: true, Data: data}, nil
}

func mapOSError(err error, path string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err):
		return protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "path does not exist: %s", path)
	case errors.Is(err, fs.ErrPermission) || os.IsPermission(err):
		return protocol.NewAPIErrorf(protocol.CodePermissionDenied, "permission denied: %s", path)
	case errors.Is(err, syscall.ENOTDIR):
		return protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "not a directory: %s", path)
	case errors.Is(err, syscall.EISDIR):
		return protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "is a directory: %s", path)
	default:
		return protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "%s: %v", path, err)
	}
}

// ---------------------------------------------------------------------------
// list_dir

var listSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "minLength": 1, "description": "Absolute directory path"},
    "recursive": {"type": "boolean", "default": false, "description": "List entries recursively (symlinks are not followed)"}
  },
  "required": ["path"],
  "additionalProperties": false
}`)

type listArgs struct {
	Path      string `json:"path"`
	Recursive bool   `json:"recursive"`
}

// DirEntryInfo describes one directory entry.
type DirEntryInfo struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Type    string `json:"type"`
	Size    int64  `json:"size"`
	Mode    string `json:"mode"`
	ModTime string `json:"mod_time"`
}

// ListResult is the structured list_dir output.
type ListResult struct {
	Path      string         `json:"path"`
	Entries   []DirEntryInfo `json:"entries"`
	Total     int            `json:"total"`
	Truncated bool           `json:"truncated"`
}

type listTool struct{ guard *runtime.PathGuard }

// NewListDir creates the list_dir tool.
func NewListDir(guard *runtime.PathGuard) runtime.Tool { return &listTool{guard: guard} }

func (t *listTool) Name() string { return "list_dir" }
func (t *listTool) Description() string {
	return "List directory entries with type, size, mode and modification time, optionally recursively."
}
func (t *listTool) InputSchema() json.RawMessage { return listSchema }

func (t *listTool) Execute(ctx context.Context, raw json.RawMessage) (*protocol.ToolResult, error) {
	var a listArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid arguments: %v", err)
	}
	root, err := t.guard.Resolve(a.Path, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, mapOSError(err, root)
	}
	if !info.IsDir() {
		return nil, protocol.NewAPIErrorf(protocol.CodeToolExecutionFailed, "%s is not a directory", root)
	}
	res := &ListResult{Path: root, Entries: make([]DirEntryInfo, 0)}
	var walk func(dir string) error
	walk = func(dir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			if dir == root {
				return mapOSError(err, dir)
			}
			return nil
		}
		for _, e := range entries {
			if len(res.Entries) >= maxListEntries {
				res.Truncated = true
				return nil
			}
			full := filepath.Join(dir, e.Name())
			info, err := e.Info()
			if err != nil {
				continue // entry vanished
			}
			typ := entryType(e)
			res.Entries = append(res.Entries, DirEntryInfo{
				Name:    e.Name(),
				Path:    full,
				Type:    typ,
				Size:    info.Size(),
				Mode:    fmt.Sprintf("%04o", info.Mode().Perm()),
				ModTime: info.ModTime().UTC().Format(time.RFC3339),
			})
			if a.Recursive && e.IsDir() {
				if err := walk(full); err != nil {
					return err
				}
				if res.Truncated {
					return nil
				}
			}
		}
		return nil
	}
	if err := walk(root); err != nil {
		if apiErr, ok := err.(*protocol.APIError); ok {
			return nil, apiErr
		}
		return nil, protocol.NewAPIErrorf(protocol.CodeTaskTimeout, "list_dir cancelled: %v", err)
	}
	res.Total = len(res.Entries)
	data, _ := json.Marshal(res)
	return &protocol.ToolResult{Success: true, Data: data, Metadata: protocol.ToolMetadata{Truncated: res.Truncated}}, nil
}

func entryType(e fs.DirEntry) string {
	switch {
	case e.Type()&os.ModeSymlink != 0:
		return "symlink"
	case e.IsDir():
		return "dir"
	case e.Type().IsRegular():
		return "file"
	default:
		return "other"
	}
}

// ---------------------------------------------------------------------------
// file_stat

var statSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "minLength": 1, "description": "Absolute path to inspect"}
  },
  "required": ["path"],
  "additionalProperties": false
}`)

type statArgs struct {
	Path string `json:"path"`
}

// StatResult is the structured file_stat output.
type StatResult struct {
	Path        string `json:"path"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Size        int64  `json:"size"`
	Mode        string `json:"mode"`
	ModeString  string `json:"mode_string"`
	ModTime     string `json:"mod_time"`
	UID         uint32 `json:"uid"`
	GID         uint32 `json:"gid"`
	Nlink       uint64 `json:"nlink"`
	Inode       uint64 `json:"inode"`
	Device      uint64 `json:"device"`
	IsSymlink   bool   `json:"is_symlink"`
	LinkTarget  string `json:"link_target,omitempty"`
	IsDirectory bool   `json:"is_dir"`
}

type statTool struct{ guard *runtime.PathGuard }

// NewFileStat creates the file_stat tool.
func NewFileStat(guard *runtime.PathGuard) runtime.Tool { return &statTool{guard: guard} }

func (t *statTool) Name() string { return "file_stat" }
func (t *statTool) Description() string {
	return "Return file attributes for a path (following symlinks, reporting the link target)."
}
func (t *statTool) InputSchema() json.RawMessage {
	return statSchema
}

func (t *statTool) Execute(ctx context.Context, raw json.RawMessage) (*protocol.ToolResult, error) {
	var a statArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid arguments: %v", err)
	}
	resolved, err := t.guard.Resolve(a.Path, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, mapOSError(err, resolved)
	}
	original := filepath.Clean(a.Path)
	res := &StatResult{
		Path:        resolved,
		Name:        info.Name(),
		Size:        info.Size(),
		Mode:        fmt.Sprintf("%04o", info.Mode().Perm()),
		ModeString:  info.Mode().String(),
		ModTime:     info.ModTime().UTC().Format(time.RFC3339),
		IsDirectory: info.IsDir(),
	}
	switch {
	case info.Mode().IsRegular():
		res.Type = "file"
	case info.IsDir():
		res.Type = "dir"
	default:
		res.Type = "other"
	}
	if linfo, err := os.Lstat(original); err == nil && linfo.Mode()&os.ModeSymlink != 0 {
		res.IsSymlink = true
		if target, err := os.Readlink(original); err == nil {
			res.LinkTarget = target
		}
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		res.UID = st.Uid
		res.GID = st.Gid
		res.Nlink = uint64(st.Nlink)
		res.Inode = st.Ino
		res.Device = uint64(st.Dev)
	}
	data, _ := json.Marshal(res)
	return &protocol.ToolResult{Success: true, Data: data}, nil
}
