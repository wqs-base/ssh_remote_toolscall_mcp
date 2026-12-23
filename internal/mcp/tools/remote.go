package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"ssh-remote-mcp/pkg/protocol"
)

var hostIDField = `"host_id": {"type": "string", "minLength": 1, "description": "Host ID returned by ssh_add_host"}`

var remoteExecuteSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    ` + hostIDField + `,
    "tool": {"type": "string", "minLength": 1, "description": "Native tool name, e.g. grep, find, read_file, write_file, edit_file, list_dir, file_stat, ps, kill, system_info, disk_usage, git_status, git_diff"},
    "arguments": {"type": "object", "description": "Tool-specific arguments object"},
    "timeout_ms": {"type": "integer", "minimum": 1, "description": "Execution timeout in milliseconds"}
  },
  "required": ["host_id", "tool"],
  "additionalProperties": false
}`)

var remoteShellSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    ` + hostIDField + `,
    "command": {"type": "string", "minLength": 1, "description": "Shell command line passed to the remote shell with -c"},
    "shell": {"type": "string", "description": "Shell executable (absolute path or name); defaults to /bin/bash or /bin/sh"},
    "working_dir": {"type": "string", "description": "Absolute working directory (defaults to the remote user's home)"},
    "environment": {"type": "object", "additionalProperties": {"type": "string"}, "description": "Extra environment variables"},
    "timeout_ms": {"type": "integer", "minimum": 1, "description": "Timeout in milliseconds (server enforced)"},
    "max_output_size": {"type": "integer", "minimum": 1, "description": "Maximum bytes captured per stream"}
  },
  "required": ["host_id", "command"],
  "additionalProperties": false
}`)

var remoteShellStartSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    ` + hostIDField + `,
    "command": {"type": "string", "minLength": 1, "description": "Shell command line for the asynchronous task"},
    "shell": {"type": "string", "description": "Shell executable; defaults to /bin/bash or /bin/sh"},
    "working_dir": {"type": "string", "description": "Absolute working directory"},
    "environment": {"type": "object", "additionalProperties": {"type": "string"}, "description": "Extra environment variables"},
    "timeout_ms": {"type": "integer", "minimum": 1, "description": "Task timeout in milliseconds (server enforced)"},
    "max_output_size": {"type": "integer", "minimum": 1, "description": "Maximum retained bytes per output stream"},
    "interactive": {"type": "boolean", "default": false, "description": "Attach a PTY for interactive programs"}
  },
  "required": ["host_id", "command"],
  "additionalProperties": false
}`)

var remoteReadFileSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    ` + hostIDField + `,
    "path": {"type": "string", "minLength": 1, "description": "Absolute file path"},
    "offset": {"type": "integer", "minimum": 1, "description": "1-based first line to return"},
    "limit": {"type": "integer", "minimum": 1, "maximum": 2000, "description": "Maximum number of lines to return"}
  },
  "required": ["host_id", "path"],
  "additionalProperties": false
}`)

var remoteWriteFileSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    ` + hostIDField + `,
    "path": {"type": "string", "minLength": 1, "description": "Absolute file path"},
    "content": {"type": "string", "description": "Complete new file content"},
    "mode": {"type": "string", "pattern": "^[0-7]{3,4}$", "description": "Optional octal mode such as 0644"}
  },
  "required": ["host_id", "path", "content"],
  "additionalProperties": false
}`)

var remoteGrepSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    ` + hostIDField + `,
    "pattern": {"type": "string", "minLength": 1, "description": "Go regular expression (RE2) to search for"},
    "path": {"type": "string", "minLength": 1, "description": "Absolute file or directory path"},
    "recursive": {"type": "boolean", "description": "Recurse into subdirectories (default true)"},
    "include": {"type": "string", "description": "Glob matched against file base name, e.g. *.log"},
    "exclude": {"type": "string", "description": "Glob matched against file or directory base name to skip"},
    "max_results": {"type": "integer", "minimum": 1, "maximum": 1000, "description": "Maximum number of matches"}
  },
  "required": ["host_id", "pattern", "path"],
  "additionalProperties": false
}`)

var remoteFindSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    ` + hostIDField + `,
    "path": {"type": "string", "minLength": 1, "description": "Absolute root path to search"},
    "name": {"type": "string", "description": "Glob pattern matched against the base name"},
    "type": {"type": "string", "enum": ["file", "dir", "symlink"], "description": "Restrict results to this entry type"},
    "max_depth": {"type": "integer", "minimum": 0, "description": "Maximum depth below path (0 = unlimited)"},
    "max_results": {"type": "integer", "minimum": 1, "maximum": 5000, "description": "Maximum number of paths"}
  },
  "required": ["host_id", "path"],
  "additionalProperties": false
}`)

var remoteListDirSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    ` + hostIDField + `,
    "path": {"type": "string", "minLength": 1, "description": "Absolute directory path"},
    "recursive": {"type": "boolean", "description": "List recursively (default false)"}
  },
  "required": ["host_id", "path"],
  "additionalProperties": false
}`)

var remoteSystemInfoSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    ` + hostIDField + `
  },
  "required": ["host_id"],
  "additionalProperties": false
}`)

// RegisterRemote registers the Linux remote operation MCP tools.
func RegisterRemote(srv *mcpserver.MCPServer, d *Deps) {
	srv.AddTool(newTool("remote_execute", "Execute any native remote tool (grep, find, read_file, write_file, edit_file, list_dir, file_stat, ps, kill, system_info, disk_usage, git_status, git_diff) on a READY host.", remoteExecuteSchema, false, true, false),
		d.wrap("remote_execute", d.handleRemoteExecute))
	srv.AddTool(newTool("remote_shell", "Execute a synchronous shell command on a READY host through remote_tool.", remoteShellSchema, false, true, false),
		d.wrap("remote_shell", d.handleRemoteShell))
	srv.AddTool(newTool("remote_shell_start", "Start an asynchronous shell task on a READY host. The task keeps running if the SSH tunnel disconnects.", remoteShellStartSchema, false, true, false),
		d.wrap("remote_shell_start", d.handleRemoteShellStart))
	srv.AddTool(newTool("remote_read_file", "Read a remote text file by line offset and limit.", remoteReadFileSchema, true, false, true),
		d.wrap("remote_read_file", d.handleRemoteReadFile))
	srv.AddTool(newTool("remote_write_file", "Atomically write a remote file.", remoteWriteFileSchema, false, true, true),
		d.wrap("remote_write_file", d.handleRemoteWriteFile))
	srv.AddTool(newTool("remote_grep", "Search remote files with a regular expression and return structured matches.", remoteGrepSchema, true, false, true),
		d.wrap("remote_grep", d.handleRemoteGrep))
	srv.AddTool(newTool("remote_find", "Find remote files or directories by name glob and type.", remoteFindSchema, true, false, true),
		d.wrap("remote_find", d.handleRemoteFind))
	srv.AddTool(newTool("remote_list_dir", "List a remote directory.", remoteListDirSchema, true, false, true),
		d.wrap("remote_list_dir", d.handleRemoteListDir))
	srv.AddTool(newTool("remote_system_info", "Return remote host system information.", remoteSystemInfoSchema, true, false, true),
		d.wrap("remote_system_info", d.handleRemoteSystemInfo))
}

func buildToolArgs(pairs map[string]any) (json.RawMessage, error) {
	clean := make(map[string]any, len(pairs))
	for k, v := range pairs {
		if v == nil {
			continue
		}
		clean[k] = v
	}
	return json.Marshal(clean)
}

func (d *Deps) handleRemoteExecute(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	toolName, err := requireString(args, "tool")
	if err != nil {
		return nil, "", hostID, err
	}
	toolArgs, _, err := optObjectRaw(args, "arguments")
	if err != nil {
		return nil, "", hostID, err
	}
	timeoutMs, _, err := optInt64(args, "timeout_ms")
	if err != nil {
		return nil, "", hostID, err
	}
	data, err := d.executeRemoteTool(ctx, hostID, toolName, toolArgs, timeoutMs)
	if err != nil {
		return nil, "", hostID, err
	}
	return data, fmt.Sprintf("Host %s: %s", hostID, toolSummary(data)), hostID, nil
}

func (d *Deps) handleRemoteShell(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	command, err := requireString(args, "command")
	if err != nil {
		return nil, "", hostID, err
	}
	shellName, err := optString(args, "shell")
	if err != nil {
		return nil, "", hostID, err
	}
	workingDir, err := optString(args, "working_dir")
	if err != nil {
		return nil, "", hostID, err
	}
	env, err := optStringMap(args, "environment")
	if err != nil {
		return nil, "", hostID, err
	}
	timeoutMs, _, err := optInt64(args, "timeout_ms")
	if err != nil {
		return nil, "", hostID, err
	}
	maxOutput, _, err := optInt64(args, "max_output_size")
	if err != nil {
		return nil, "", hostID, err
	}
	target, err := d.Hosts.EnsureReady(ctx, hostID)
	if err != nil {
		return nil, "", hostID, err
	}
	effective := d.DefaultShellTimeout
	if timeoutMs > 0 {
		effective = time.Duration(timeoutMs) * time.Millisecond
	}
	callCtx, cancel := context.WithTimeout(ctx, effective+15*time.Second)
	defer cancel()
	res, err := d.Remote.ShellExecute(callCtx, target.BaseURL, target.Token, protocol.ShellRequest{
		Command:       command,
		Shell:         shellName,
		WorkingDir:    workingDir,
		Environment:   env,
		TimeoutMs:     timeoutMs,
		MaxOutputSize: maxOutput,
	})
	if err != nil {
		return nil, "", hostID, err
	}
	summary := fmt.Sprintf("remote_shell on %s: exit_code=%d, duration_ms=%d, truncated=%v", hostID, res.ExitCode, res.DurationMs, res.Truncated)
	if out := strings.TrimSpace(res.Stdout); out != "" {
		summary += "\nstdout: " + truncate(out, 600)
	}
	if errOut := strings.TrimSpace(res.Stderr); errOut != "" {
		summary += "\nstderr: " + truncate(errOut, 600)
	}
	return res, summary, hostID, nil
}

func (d *Deps) handleRemoteShellStart(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	command, err := requireString(args, "command")
	if err != nil {
		return nil, "", hostID, err
	}
	shellName, err := optString(args, "shell")
	if err != nil {
		return nil, "", hostID, err
	}
	workingDir, err := optString(args, "working_dir")
	if err != nil {
		return nil, "", hostID, err
	}
	env, err := optStringMap(args, "environment")
	if err != nil {
		return nil, "", hostID, err
	}
	timeoutMs, _, err := optInt64(args, "timeout_ms")
	if err != nil {
		return nil, "", hostID, err
	}
	maxOutput, _, err := optInt64(args, "max_output_size")
	if err != nil {
		return nil, "", hostID, err
	}
	interactive, _, err := optBool(args, "interactive")
	if err != nil {
		return nil, "", hostID, err
	}
	target, err := d.Hosts.EnsureReady(ctx, hostID)
	if err != nil {
		return nil, "", hostID, err
	}
	callCtx, cancel := context.WithTimeout(ctx, d.ControlTimeout)
	defer cancel()
	data, err := d.Remote.CreateTask(callCtx, target.BaseURL, target.Token, protocol.TaskCreateRequest{
		Type:          "shell",
		Command:       command,
		Shell:         shellName,
		WorkingDir:    workingDir,
		Environment:   env,
		TimeoutMs:     timeoutMs,
		MaxOutputSize: maxOutput,
		Interactive:   interactive,
	})
	if err != nil {
		return nil, "", hostID, err
	}
	return data, fmt.Sprintf("Started task %s on %s (status=%s)", data.TaskID, hostID, data.Status), hostID, nil
}

func (d *Deps) handleRemoteReadFile(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	path, err := requireString(args, "path")
	if err != nil {
		return nil, "", hostID, err
	}
	offset, _, err := optInt64(args, "offset")
	if err != nil {
		return nil, "", hostID, err
	}
	limit, _, err := optInt64(args, "limit")
	if err != nil {
		return nil, "", hostID, err
	}
	toolArgs, err := buildToolArgs(map[string]any{"path": path, "offset": offset, "limit": limit})
	if err != nil {
		return nil, "", hostID, err
	}
	data, err := d.executeRemoteTool(ctx, hostID, "read_file", toolArgs, 0)
	if err != nil {
		return nil, "", hostID, err
	}
	var r struct {
		StartLine  int  `json:"start_line"`
		EndLine    int  `json:"end_line"`
		TotalLines int  `json:"total_lines"`
		EOF        bool `json:"eof"`
		Truncated  bool `json:"truncated"`
	}
	_ = json.Unmarshal(data.Result, &r)
	summary := fmt.Sprintf("read_file %s: lines %d-%d of %d (eof=%v, truncated=%v)", path, r.StartLine, r.EndLine, r.TotalLines, r.EOF, r.Truncated)
	return data, summary, hostID, nil
}

func (d *Deps) handleRemoteWriteFile(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	path, err := requireString(args, "path")
	if err != nil {
		return nil, "", hostID, err
	}
	content, ok := args["content"]
	if !ok {
		return nil, "", hostID, protocol.NewAPIError(protocol.CodeInvalidArgument, "argument \"content\" is required")
	}
	contentStr, ok := content.(string)
	if !ok {
		return nil, "", hostID, protocol.NewAPIError(protocol.CodeInvalidArgument, "argument \"content\" must be a string")
	}
	mode, err := optString(args, "mode")
	if err != nil {
		return nil, "", hostID, err
	}
	toolArgs, err := buildToolArgs(map[string]any{"path": path, "content": contentStr, "mode": mode})
	if err != nil {
		return nil, "", hostID, err
	}
	data, err := d.executeRemoteTool(ctx, hostID, "write_file", toolArgs, 0)
	if err != nil {
		return nil, "", hostID, err
	}
	var r struct {
		BytesWritten int  `json:"bytes_written"`
		Created      bool `json:"created"`
	}
	_ = json.Unmarshal(data.Result, &r)
	summary := fmt.Sprintf("write_file %s: %d bytes written (created=%v)", path, r.BytesWritten, r.Created)
	return data, summary, hostID, nil
}

func (d *Deps) handleRemoteGrep(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	pattern, err := requireString(args, "pattern")
	if err != nil {
		return nil, "", hostID, err
	}
	path, err := requireString(args, "path")
	if err != nil {
		return nil, "", hostID, err
	}
	recursive, hasRecursive, err := optBool(args, "recursive")
	if err != nil {
		return nil, "", hostID, err
	}
	include, err := optString(args, "include")
	if err != nil {
		return nil, "", hostID, err
	}
	exclude, err := optString(args, "exclude")
	if err != nil {
		return nil, "", hostID, err
	}
	maxResults, _, err := optInt64(args, "max_results")
	if err != nil {
		return nil, "", hostID, err
	}
	pairs := map[string]any{"pattern": pattern, "path": path, "include": include, "exclude": exclude}
	if hasRecursive {
		pairs["recursive"] = recursive
	}
	if maxResults > 0 {
		pairs["max_results"] = maxResults
	}
	toolArgs, err := buildToolArgs(pairs)
	if err != nil {
		return nil, "", hostID, err
	}
	data, err := d.executeRemoteTool(ctx, hostID, "grep", toolArgs, 0)
	if err != nil {
		return nil, "", hostID, err
	}
	var r struct {
		Matches   []json.RawMessage `json:"matches"`
		Total     int               `json:"total"`
		Truncated bool              `json:"truncated"`
	}
	_ = json.Unmarshal(data.Result, &r)
	summary := fmt.Sprintf("grep %q in %s on %s: %d match(es) (truncated=%v, duration_ms=%d)", pattern, path, hostID, r.Total, r.Truncated, data.Metadata.DurationMs)
	return data, summary, hostID, nil
}

func (d *Deps) handleRemoteFind(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	path, err := requireString(args, "path")
	if err != nil {
		return nil, "", hostID, err
	}
	name, err := optString(args, "name")
	if err != nil {
		return nil, "", hostID, err
	}
	typ, err := optString(args, "type")
	if err != nil {
		return nil, "", hostID, err
	}
	maxDepth, _, err := optInt64(args, "max_depth")
	if err != nil {
		return nil, "", hostID, err
	}
	maxResults, _, err := optInt64(args, "max_results")
	if err != nil {
		return nil, "", hostID, err
	}
	pairs := map[string]any{"path": path, "name": name, "type": typ}
	if maxDepth > 0 {
		pairs["max_depth"] = maxDepth
	}
	if maxResults > 0 {
		pairs["max_results"] = maxResults
	}
	toolArgs, err := buildToolArgs(pairs)
	if err != nil {
		return nil, "", hostID, err
	}
	data, err := d.executeRemoteTool(ctx, hostID, "find", toolArgs, 0)
	if err != nil {
		return nil, "", hostID, err
	}
	var r struct {
		Paths     []string `json:"paths"`
		Total     int      `json:"total"`
		Truncated bool     `json:"truncated"`
	}
	_ = json.Unmarshal(data.Result, &r)
	summary := fmt.Sprintf("find in %s on %s: %d path(s) (truncated=%v)", path, hostID, r.Total, r.Truncated)
	return data, summary, hostID, nil
}

func (d *Deps) handleRemoteListDir(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	path, err := requireString(args, "path")
	if err != nil {
		return nil, "", hostID, err
	}
	recursive, hasRecursive, err := optBool(args, "recursive")
	if err != nil {
		return nil, "", hostID, err
	}
	pairs := map[string]any{"path": path}
	if hasRecursive {
		pairs["recursive"] = recursive
	}
	toolArgs, err := buildToolArgs(pairs)
	if err != nil {
		return nil, "", hostID, err
	}
	data, err := d.executeRemoteTool(ctx, hostID, "list_dir", toolArgs, 0)
	if err != nil {
		return nil, "", hostID, err
	}
	var r struct {
		Total     int  `json:"total"`
		Truncated bool `json:"truncated"`
	}
	_ = json.Unmarshal(data.Result, &r)
	summary := fmt.Sprintf("list_dir %s on %s: %d entries (truncated=%v)", path, hostID, r.Total, r.Truncated)
	return data, summary, hostID, nil
}

func (d *Deps) handleRemoteSystemInfo(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	data, err := d.executeRemoteTool(ctx, hostID, "system_info", json.RawMessage(`{}`), 0)
	if err != nil {
		return nil, "", hostID, err
	}
	var r protocol.SystemInfoData
	_ = json.Unmarshal(data.Result, &r)
	summary := fmt.Sprintf("system_info on %s: %s %s %s (%s), %d CPUs", hostID, r.Hostname, r.OS, r.KernelRelease, r.Arch, r.NumCPU)
	return data, summary, hostID, nil
}
