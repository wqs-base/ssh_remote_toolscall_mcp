package tools

import (
	"context"
	"encoding/json"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/internal/host"
	"ssh-remote-mcp/pkg/protocol"
)

func TestFormatToolError(t *testing.T) {
	apiErr := protocol.NewAPIError(protocol.CodePermissionDenied, "denied").WithDetails(map[string]any{"path": "/root"})
	msg := formatToolError(apiErr)
	require.Contains(t, msg, "ERROR [PERMISSION_DENIED]: denied")
	require.Contains(t, msg, `"path":"/root"`)

	nr := &host.NotReadyError{HostID: "h1", Status: host.Status{HostID: "h1", SSHStatus: "disconnected", AgentStatus: "unknown"}}
	msg = formatToolError(nr)
	require.Contains(t, msg, "ERROR [HOST_NOT_READY]")
	require.Contains(t, msg, "h1")

	msg = formatToolError(context.DeadlineExceeded)
	require.Equal(t, "ERROR: context deadline exceeded", msg)
}

func TestBuildSuccessResult(t *testing.T) {
	data := map[string]any{"tool": "grep", "total": 2}
	res, err := buildSuccessResult(data, "found 2 matches")
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Len(t, res.Content, 2)
	first, ok := res.Content[0].(mcpgo.TextContent)
	require.True(t, ok)
	require.Equal(t, "found 2 matches", first.Text)
	require.Equal(t, data, res.StructuredContent)

	// Without summary the JSON becomes the first text.
	res, err = buildSuccessResult(map[string]string{"a": "b"}, "")
	require.NoError(t, err)
	require.Contains(t, res.Content[0].(mcpgo.TextContent).Text, `"a": "b"`)
}

func TestArgumentHelpers(t *testing.T) {
	args := map[string]any{
		"str":    "value",
		"empty":  "",
		"num":    float64(42),
		"float":  1.5,
		"bool":   true,
		"obj":    map[string]any{"k": "v"},
		"env":    map[string]any{"A": "1"},
		"badenv": map[string]any{"A": 1},
		"numstr": "not-a-number",
	}

	v, err := requireString(args, "str")
	require.NoError(t, err)
	require.Equal(t, "value", v)
	_, err = requireString(args, "missing")
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
	_, err = requireString(args, "empty")
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
	_, err = requireString(args, "num")
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	s, err := optString(args, "empty")
	require.NoError(t, err)
	require.Equal(t, "", s)
	s, err = optString(args, "missing")
	require.NoError(t, err)
	require.Equal(t, "", s)
	_, err = optString(args, "num")
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	b, present, err := optBool(args, "bool")
	require.NoError(t, err)
	require.True(t, present)
	require.True(t, b)
	_, present, err = optBool(args, "missing")
	require.NoError(t, err)
	require.False(t, present)
	_, _, err = optBool(args, "str")
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	n, present, err := optInt64(args, "num")
	require.NoError(t, err)
	require.True(t, present)
	require.Equal(t, int64(42), n)
	_, present, err = optInt64(args, "missing")
	require.NoError(t, err)
	require.False(t, present)
	_, _, err = optInt64(args, "float")
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
	_, _, err = optInt64(args, "numstr")
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	raw, ok, err := optObjectRaw(args, "obj")
	require.NoError(t, err)
	require.True(t, ok)
	require.JSONEq(t, `{"k":"v"}`, string(raw))
	_, _, err = optObjectRaw(args, "str")
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	env, err := optStringMap(args, "env")
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "1"}, env)
	_, err = optStringMap(args, "badenv")
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	// buildToolArgs drops nil/empty optional values.
	raw, err = buildToolArgs(map[string]any{"a": "x", "b": "", "c": int64(0), "d": nil})
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	require.Equal(t, map[string]any{"a": "x", "b": "", "c": float64(0)}, m)
}

func TestTruncate(t *testing.T) {
	require.Equal(t, "abc", truncate("abc", 3))
	require.Equal(t, "ab…", truncate("abcd", 2))
}
