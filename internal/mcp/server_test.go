package mcp

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/internal/mcp/tools"
)

func mcpPost(t *testing.T, url string, body any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(data))
	var out map[string]any
	require.NoError(t, json.Unmarshal(data, &out), string(data))
	return out
}

func TestMCPToolsRegisteredAndCallableOverHTTP(t *testing.T) {
	srv := New(&tools.Deps{}, Config{Version: "0.1.0", MaxBodyBytes: 1 << 20})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	initResp := mcpPost(t, ts.URL, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test", "version": "1"},
		},
	})
	result, ok := initResp["result"].(map[string]any)
	require.True(t, ok, "initialize failed: %v", initResp)
	serverInfo := result["serverInfo"].(map[string]any)
	require.Equal(t, "ssh-remote-mcp", serverInfo["name"])

	listResp := mcpPost(t, ts.URL, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": map[string]any{}})
	result = listResp["result"].(map[string]any)
	rawTools := result["tools"].([]any)
	require.Len(t, rawTools, 19)
	names := map[string]bool{}
	for _, item := range rawTools {
		tool := item.(map[string]any)
		name := tool["name"].(string)
		names[name] = true
		require.NotEmpty(t, tool["description"], name)
		schema, ok := tool["inputSchema"].(map[string]any)
		require.True(t, ok, "%s missing inputSchema", name)
		require.Equal(t, "object", schema["type"], name)
	}
	for _, want := range []string{
		"ssh_add_host", "ssh_list_hosts", "ssh_remove_host", "ssh_connect", "ssh_disconnect", "ssh_status",
		"remote_execute", "remote_shell", "remote_shell_start", "remote_read_file", "remote_write_file",
		"remote_grep", "remote_find", "remote_list_dir", "remote_system_info",
		"remote_task_status", "remote_task_output", "remote_task_input", "remote_task_cancel",
	} {
		require.True(t, names[want], "missing tool %s", want)
	}

	// Calling a tool with invalid arguments returns an MCP tool error (isError=true), not a success result.
	callResp := mcpPost(t, ts.URL, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "ssh_status", "arguments": map[string]any{}},
	})
	callResult, ok := callResp["result"].(map[string]any)
	require.True(t, ok, "call failed: %v", callResp)
	require.Equal(t, true, callResult["isError"])
	content := callResult["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	require.Contains(t, text, "ERROR [INVALID_ARGUMENT]")
	require.Contains(t, text, "host_id")
}
