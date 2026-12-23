// Package tools registers the MCP tools exposed by ssh-remote-mcp and maps
// remote agent errors into MCP tool errors.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/rs/zerolog"

	"ssh-remote-mcp/internal/host"
	"ssh-remote-mcp/internal/remote"
	"ssh-remote-mcp/internal/storage"
	"ssh-remote-mcp/pkg/protocol"
)

// Deps holds the dependencies shared by all MCP tool handlers.
type Deps struct {
	Hosts               *host.Manager
	Remote              *remote.Client
	Ops                 *storage.OperationLogger
	Log                 zerolog.Logger
	ControlTimeout      time.Duration
	RequestTimeout      time.Duration
	DefaultToolTimeout  time.Duration
	DefaultShellTimeout time.Duration
}

type toolFunc func(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (data any, summary string, hostID string, err error)

// wrap adds argument extraction, audit logging and MCP result/error mapping.
func (d *Deps) wrap(toolName string, fn toolFunc) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		started := time.Now().UTC()
		requestID := requestIDFrom(req)
		args := req.GetArguments()
		if args == nil {
			args = map[string]any{}
		}
		data, summary, hostID, err := fn(ctx, req, args)
		if err != nil {
			d.audit(hostID, toolName, requestID, "error", started, truncate(err.Error(), 512))
			return mcpgo.NewToolResultError(formatToolError(err)), nil
		}
		d.audit(hostID, toolName, requestID, "success", started, "")
		return buildSuccessResult(data, summary)
	}
}

func (d *Deps) audit(hostID, toolName, requestID, status string, started time.Time, errMsg string) {
	if d.Ops == nil {
		return
	}
	d.Ops.Log(storage.Operation{
		HostID:     hostID,
		ToolName:   toolName,
		RequestID:  requestID,
		Status:     status,
		StartedAt:  started,
		DurationMs: time.Since(started).Milliseconds(),
		Error:      errMsg,
	})
}

func requestIDFrom(req mcpgo.CallToolRequest) string {
	if req.Header != nil {
		if id := strings.TrimSpace(req.Header.Get("X-Request-ID")); id != "" && len(id) <= 128 {
			return id
		}
	}
	return protocol.NewRequestID()
}

func formatToolError(err error) string {
	var ae *protocol.APIError
	if errors.As(err, &ae) && ae != nil {
		msg := fmt.Sprintf("ERROR [%s]: %s", ae.Code, ae.Message)
		if len(ae.Details) > 0 {
			if b, e := json.Marshal(ae.Details); e == nil {
				msg += "\ndetails: " + string(b)
			}
		}
		return msg
	}
	var nr *host.NotReadyError
	if errors.As(err, &nr) {
		return "ERROR [HOST_NOT_READY]: " + nr.Error()
	}
	return "ERROR: " + err.Error()
}

func buildSuccessResult(data any, summary string) (*mcpgo.CallToolResult, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return mcpgo.NewToolResultError(fmt.Sprintf("ERROR: encode tool result: %v", err)), nil
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		pretty.Reset()
		pretty.Write(raw)
	}
	if summary == "" {
		summary = pretty.String()
	}
	return &mcpgo.CallToolResult{
		Content: []mcpgo.Content{
			mcpgo.NewTextContent(summary),
			mcpgo.NewTextContent(pretty.String()),
		},
		StructuredContent: data,
	}, nil
}

func newTool(name, description string, schema json.RawMessage, readOnly, destructive, idempotent bool) mcpgo.Tool {
	return mcpgo.NewTool(name,
		mcpgo.WithDescription(description),
		mcpgo.WithRawInputSchema(schema),
		mcpgo.WithReadOnlyHintAnnotation(readOnly),
		mcpgo.WithDestructiveHintAnnotation(destructive),
		mcpgo.WithIdempotentHintAnnotation(idempotent),
		mcpgo.WithOpenWorldHintAnnotation(false),
	)
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// ---------------------------------------------------------------------------
// Argument helpers

func requireString(args map[string]any, key string) (string, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return "", protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "argument %q is required", key)
	}
	s, ok := v.(string)
	if !ok {
		return "", protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "argument %q must be a string", key)
	}
	if strings.TrimSpace(s) == "" {
		return "", protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "argument %q must not be empty", key)
	}
	return s, nil
}

func optString(args map[string]any, key string) (string, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "argument %q must be a string", key)
	}
	return s, nil
}

func optBool(args map[string]any, key string) (bool, bool, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return false, false, nil
	}
	b, ok := v.(bool)
	if !ok {
		return false, false, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "argument %q must be a boolean", key)
	}
	return b, true, nil
}

func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
			return 0, false
		}
		return int64(n), true
	case int:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return i, true
	default:
		return 0, false
	}
}

func optInt64(args map[string]any, key string) (int64, bool, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false, nil
	}
	n, ok := toInt64(v)
	if !ok {
		return 0, false, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "argument %q must be an integer", key)
	}
	return n, true, nil
}

func optObjectRaw(args map[string]any, key string) (json.RawMessage, bool, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return nil, false, nil
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, false, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "argument %q must be an object", key)
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, false, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "argument %q is not encodable: %v", key, err)
	}
	return raw, true, nil
}

func optStringMap(args map[string]any, key string) (map[string]string, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return nil, nil
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "argument %q must be an object of strings", key)
	}
	out := make(map[string]string, len(obj))
	for k, val := range obj {
		s, ok := val.(string)
		if !ok {
			return nil, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "argument %q.%s must be a string", key, k)
		}
		out[k] = s
	}
	return out, nil
}

func hostIDArg(args map[string]any) (string, error) {
	return requireString(args, "host_id")
}

// executeRemoteTool runs a native tool on a READY host through the tunnel.
func (d *Deps) executeRemoteTool(ctx context.Context, hostID, toolName string, arguments json.RawMessage, timeoutMs int64) (*protocol.ToolExecuteData, error) {
	target, err := d.Hosts.EnsureReady(ctx, hostID)
	if err != nil {
		return nil, err
	}
	effective := d.DefaultToolTimeout
	if timeoutMs > 0 {
		effective = time.Duration(timeoutMs) * time.Millisecond
	}
	callCtx, cancel := context.WithTimeout(ctx, effective+15*time.Second)
	defer cancel()
	if len(arguments) == 0 {
		arguments = json.RawMessage(`{}`)
	}
	req := protocol.ToolExecuteRequest{
		RequestID: protocol.NewRequestID(),
		Tool:      toolName,
		Arguments: arguments,
		TimeoutMs: timeoutMs,
	}
	return d.Remote.ExecuteTool(callCtx, target.BaseURL, target.Token, req)
}

func toolSummary(data *protocol.ToolExecuteData) string {
	summary := fmt.Sprintf("tool %s executed: exit_code=%d, duration_ms=%d", data.Tool, data.ExitCode, data.Metadata.DurationMs)
	if data.Metadata.Truncated {
		summary += ", truncated=true"
	}
	return summary
}
