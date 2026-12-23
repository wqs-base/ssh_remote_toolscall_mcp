package tools

import (
	"context"
	"encoding/json"
	"fmt"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"ssh-remote-mcp/pkg/protocol"
)

var taskBaseProps = `"host_id": {"type": "string", "minLength": 1, "description": "Host ID"}, "task_id": {"type": "string", "minLength": 1, "description": "Task ID returned by remote_shell_start"}`

var remoteTaskStatusSchema = json.RawMessage(`{
  "type": "object",
  "properties": {` + taskBaseProps + `},
  "required": ["host_id", "task_id"],
  "additionalProperties": false
}`)

var remoteTaskOutputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    ` + taskBaseProps + `,
    "stream": {"type": "string", "enum": ["stdout", "stderr"], "default": "stdout", "description": "Output stream to read"},
    "offset": {"type": "integer", "minimum": 0, "default": 0, "description": "Byte offset to read from"},
    "limit": {"type": "integer", "minimum": 1, "maximum": 1048576, "default": 65536, "description": "Maximum bytes to return"}
  },
  "required": ["host_id", "task_id"],
  "additionalProperties": false
}`)

var remoteTaskInputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    ` + taskBaseProps + `,
    "data": {"type": "string", "description": "Data written to the task's stdin"}
  },
  "required": ["host_id", "task_id", "data"],
  "additionalProperties": false
}`)

var remoteTaskCancelSchema = json.RawMessage(`{
  "type": "object",
  "properties": {` + taskBaseProps + `},
  "required": ["host_id", "task_id"],
  "additionalProperties": false
}`)

// RegisterTask registers the asynchronous task MCP tools.
func RegisterTask(srv *mcpserver.MCPServer, d *Deps) {
	srv.AddTool(newTool("remote_task_status", "Return the status of an asynchronous task on a READY host.", remoteTaskStatusSchema, true, false, true),
		d.wrap("remote_task_status", d.handleTaskStatus))
	srv.AddTool(newTool("remote_task_output", "Read a byte range of a task's stdout or stderr stream using HTTP polling.", remoteTaskOutputSchema, true, false, true),
		d.wrap("remote_task_output", d.handleTaskOutput))
	srv.AddTool(newTool("remote_task_input", "Write data to the stdin of a running task.", remoteTaskInputSchema, false, false, false),
		d.wrap("remote_task_input", d.handleTaskInput))
	srv.AddTool(newTool("remote_task_cancel", "Cancel a task, terminating its whole process group.", remoteTaskCancelSchema, false, true, true),
		d.wrap("remote_task_cancel", d.handleTaskCancel))
}

func taskIDArg(args map[string]any) (string, error) {
	return requireString(args, "task_id")
}

func (d *Deps) handleTaskStatus(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	taskID, err := taskIDArg(args)
	if err != nil {
		return nil, "", hostID, err
	}
	target, err := d.Hosts.EnsureReady(ctx, hostID)
	if err != nil {
		return nil, "", hostID, err
	}
	callCtx, cancel := context.WithTimeout(ctx, d.ControlTimeout)
	defer cancel()
	info, err := d.Remote.GetTask(callCtx, target.BaseURL, target.Token, taskID)
	if err != nil {
		return nil, "", hostID, err
	}
	summary := fmt.Sprintf("task %s: status=%s", info.TaskID, info.Status)
	if info.ExitCode != nil {
		summary += fmt.Sprintf(", exit_code=%d", *info.ExitCode)
	}
	if info.PID > 0 {
		summary += fmt.Sprintf(", pid=%d", info.PID)
	}
	if info.Error != "" {
		summary += ", error=" + info.Error
	}
	return info, summary, hostID, nil
}

func (d *Deps) handleTaskOutput(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	taskID, err := taskIDArg(args)
	if err != nil {
		return nil, "", hostID, err
	}
	stream, err := optString(args, "stream")
	if err != nil {
		return nil, "", hostID, err
	}
	if stream == "" {
		stream = "stdout"
	}
	if stream != "stdout" && stream != "stderr" {
		return nil, "", hostID, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "argument \"stream\" must be stdout or stderr")
	}
	offset, _, err := optInt64(args, "offset")
	if err != nil {
		return nil, "", hostID, err
	}
	if offset < 0 {
		return nil, "", hostID, protocol.NewAPIError(protocol.CodeInvalidArgument, "argument \"offset\" must be >= 0")
	}
	limit, _, err := optInt64(args, "limit")
	if err != nil {
		return nil, "", hostID, err
	}
	if limit <= 0 {
		limit = 65536
	}
	target, err := d.Hosts.EnsureReady(ctx, hostID)
	if err != nil {
		return nil, "", hostID, err
	}
	callCtx, cancel := context.WithTimeout(ctx, d.ControlTimeout)
	defer cancel()
	out, err := d.Remote.GetTaskOutput(callCtx, target.BaseURL, target.Token, taskID, stream, offset, limit)
	if err != nil {
		return nil, "", hostID, err
	}
	summary := fmt.Sprintf("task %s %s: %d byte(s), offset=%d, next_offset=%d, eof=%v, truncated=%v",
		taskID, stream, len(out.Content), out.Offset, out.NextOffset, out.EOF, out.Truncated)
	return out, summary, hostID, nil
}

func (d *Deps) handleTaskInput(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	taskID, err := taskIDArg(args)
	if err != nil {
		return nil, "", hostID, err
	}
	v, ok := args["data"]
	if !ok {
		return nil, "", hostID, protocol.NewAPIError(protocol.CodeInvalidArgument, "argument \"data\" is required")
	}
	data, ok := v.(string)
	if !ok {
		return nil, "", hostID, protocol.NewAPIError(protocol.CodeInvalidArgument, "argument \"data\" must be a string")
	}
	target, err := d.Hosts.EnsureReady(ctx, hostID)
	if err != nil {
		return nil, "", hostID, err
	}
	callCtx, cancel := context.WithTimeout(ctx, d.ControlTimeout)
	defer cancel()
	res, err := d.Remote.TaskInput(callCtx, target.BaseURL, target.Token, taskID, data)
	if err != nil {
		return nil, "", hostID, err
	}
	return res, fmt.Sprintf("task %s: wrote %d byte(s) to stdin", taskID, res.Written), hostID, nil
}

func (d *Deps) handleTaskCancel(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	taskID, err := taskIDArg(args)
	if err != nil {
		return nil, "", hostID, err
	}
	target, err := d.Hosts.EnsureReady(ctx, hostID)
	if err != nil {
		return nil, "", hostID, err
	}
	callCtx, cancel := context.WithTimeout(ctx, d.ControlTimeout)
	defer cancel()
	res, err := d.Remote.CancelTask(callCtx, target.BaseURL, target.Token, taskID)
	if err != nil {
		return nil, "", hostID, err
	}
	return res, fmt.Sprintf("task %s: status=%s", taskID, res.Status), hostID, nil
}
