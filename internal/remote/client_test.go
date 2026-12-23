package remote

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/pkg/protocol"
)

func envelope(t *testing.T, success bool, data any, apiErr *protocol.APIError) []byte {
	t.Helper()
	var raw json.RawMessage
	if data != nil {
		b, err := json.Marshal(data)
		require.NoError(t, err)
		raw = b
	}
	resp := protocol.Response{RequestID: "req-server", Success: success, Data: raw, Error: apiErr, Timestamp: protocol.NowRFC3339()}
	b, err := json.Marshal(resp)
	require.NoError(t, err)
	return b
}

func TestClientCallsAndErrorMapping(t *testing.T) {
	const token = "test-token-123"
	var lastAuth, lastRequestID, lastPath, lastQuery, lastMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth = r.Header.Get("Authorization")
		lastRequestID = r.Header.Get("X-Request-ID")
		lastPath = r.URL.Path
		lastQuery = r.URL.RawQuery
		lastMethod = r.Method
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = w.Write(envelope(t, true, protocol.HealthData{Status: "ok", Version: "0.1.0", APIVersion: "v1", ProtocolVersion: 1}, nil))
		case "/api/v1/info":
			_, _ = w.Write(envelope(t, true, protocol.AgentInfo{Agent: protocol.HealthData{Status: "ok"}}, nil))
		case "/api/v1/tools":
			_, _ = w.Write(envelope(t, true, map[string]any{"tools": []protocol.ToolDefinition{{Name: "grep"}}}, nil))
		case "/api/v1/tools/execute":
			var req protocol.ToolExecuteRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			if req.Tool == "missing" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write(envelope(t, false, nil, &protocol.APIError{Code: protocol.CodeToolNotFound, Message: "tool missing not found", Details: map[string]any{"tool": "missing"}}))
				return
			}
			_, _ = w.Write(envelope(t, true, protocol.ToolExecuteData{Tool: req.Tool, ExitCode: 0, Result: json.RawMessage(`{"ok":true}`)}, nil))
		case "/api/v1/shell/execute":
			_, _ = w.Write(envelope(t, true, protocol.ShellResult{ExitCode: 2, Stdout: "out", Stderr: "err"}, nil))
		case "/api/v1/tasks":
			_, _ = w.Write(envelope(t, true, protocol.TaskCreateData{TaskID: "task-1", Status: "running"}, nil))
		case "/api/v1/tasks/task-1":
			_, _ = w.Write(envelope(t, true, protocol.TaskInfo{TaskID: "task-1", Status: "completed"}, nil))
		case "/api/v1/tasks/task-1/output":
			_, _ = w.Write(envelope(t, true, protocol.TaskOutputData{TaskID: "task-1", Stream: "stdout", Offset: 0, NextOffset: 3, Content: "abc"}, nil))
		case "/api/v1/tasks/task-1/input":
			_, _ = w.Write(envelope(t, true, protocol.TaskInputData{TaskID: "task-1", Written: 4}, nil))
		case "/api/v1/tasks/task-1/cancel":
			_, _ = w.Write(envelope(t, true, protocol.TaskCancelData{TaskID: "task-1", Status: "cancelling"}, nil))
		case "/api/v1/tasks/missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write(envelope(t, false, nil, &protocol.APIError{Code: protocol.CodeTaskNotFound, Message: "task not found"}))
		case "/api/v1/health-nonjson":
			_, _ = w.Write([]byte("not json"))
		default:
			_, _ = w.Write([]byte("{}"))
		}
	}))
	defer srv.Close()
	base := srv.URL + "/api/v1"
	client := NewClient(1 << 20)
	ctx := context.Background()

	h, err := client.Health(ctx, base, token)
	require.NoError(t, err)
	require.Equal(t, "ok", h.Status)
	require.Equal(t, "Bearer "+token, lastAuth)
	require.NotEmpty(t, lastRequestID)
	require.Equal(t, "/api/v1/health", lastPath)
	require.Equal(t, http.MethodGet, lastMethod)
	require.NoError(t, CheckHealth(h))

	info, err := client.Info(ctx, base, token)
	require.NoError(t, err)
	require.NotNil(t, info)

	tools, err := client.Tools(ctx, base, token)
	require.NoError(t, err)
	require.Len(t, tools, 1)

	data, err := client.ExecuteTool(ctx, base, token, protocol.ToolExecuteRequest{RequestID: "req-custom", Tool: "grep", Arguments: json.RawMessage(`{}`)})
	require.NoError(t, err)
	require.Equal(t, "grep", data.Tool)
	require.Equal(t, "req-custom", lastRequestID)

	_, err = client.ExecuteTool(ctx, base, token, protocol.ToolExecuteRequest{Tool: "missing"})
	var apiErr *protocol.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, protocol.CodeToolNotFound, apiErr.Code)
	require.Equal(t, "tool missing not found", apiErr.Message)
	require.Equal(t, "missing", apiErr.Details["tool"])

	sh, err := client.ShellExecute(ctx, base, token, protocol.ShellRequest{Command: "x"})
	require.NoError(t, err)
	require.Equal(t, 2, sh.ExitCode)

	created, err := client.CreateTask(ctx, base, token, protocol.TaskCreateRequest{Command: "sleep 1"})
	require.NoError(t, err)
	require.Equal(t, "task-1", created.TaskID)

	task, err := client.GetTask(ctx, base, token, "task-1")
	require.NoError(t, err)
	require.Equal(t, "completed", task.Status)

	out, err := client.GetTaskOutput(ctx, base, token, "task-1", "stdout", 0, 128)
	require.NoError(t, err)
	require.Equal(t, "abc", out.Content)
	require.Contains(t, lastQuery, "stream=stdout")
	require.Contains(t, lastQuery, "offset=0")
	require.Contains(t, lastQuery, "limit=128")

	in, err := client.TaskInput(ctx, base, token, "task-1", "data")
	require.NoError(t, err)
	require.Equal(t, 4, in.Written)

	cancel, err := client.CancelTask(ctx, base, token, "task-1")
	require.NoError(t, err)
	require.Equal(t, "cancelling", cancel.Status)

	_, err = client.GetTask(ctx, base, token, "missing")
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, protocol.CodeTaskNotFound, apiErr.Code)

	// Non-JSON body is reported as INTERNAL_ERROR with the HTTP status.
	_, err = client.do(ctx, base, token, http.MethodGet, "/health-nonjson", nil, nil, nil, "")
	require.Equal(t, protocol.CodeInternalError, protocol.ErrorCode(err))
	require.Contains(t, err.Error(), "non-JSON")
}

func TestCheckHealthRejectsIncompatibleVersions(t *testing.T) {
	err := CheckHealth(&protocol.HealthData{Status: "degraded", ProtocolVersion: 1, APIVersion: "v1"})
	require.Equal(t, protocol.CodeInternalError, protocol.ErrorCode(err))

	err = CheckHealth(&protocol.HealthData{Status: "ok", ProtocolVersion: 99, APIVersion: "v1"})
	require.Equal(t, protocol.CodeProtocolVersionUnsupport, protocol.ErrorCode(err))

	err = CheckHealth(&protocol.HealthData{Status: "ok", ProtocolVersion: 1, APIVersion: "v2"})
	require.Equal(t, protocol.CodeProtocolVersionUnsupport, protocol.ErrorCode(err))

	require.NoError(t, CheckHealth(&protocol.HealthData{Status: "ok", ProtocolVersion: 1, APIVersion: "v1"}))
	require.False(t, IsProtocolVersionSupported(2))
}

func TestClientTimeoutsAndResponseLimit(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(500 * time.Millisecond):
		case <-r.Context().Done():
		}
		_, _ = w.Write(envelope(t, true, protocol.HealthData{Status: "ok", APIVersion: "v1", ProtocolVersion: 1}, nil))
	}))
	defer slow.Close()

	client := NewClient(1 << 20)
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	_, err := client.Health(ctx, slow.URL+"/api/v1", "t")
	require.Equal(t, protocol.CodeTaskTimeout, protocol.ErrorCode(err))

	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":"` + string(make([]byte, 2000)) + `"}`))
	}))
	defer big.Close()
	small := NewClient(512)
	_, err = small.Health(context.Background(), big.URL+"/api/v1", "t")
	require.Equal(t, protocol.CodeResourceLimit, protocol.ErrorCode(err))

	// Transport failure (nothing listening) is reported as INTERNAL_ERROR.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	_, err = client.Health(context.Background(), deadURL+"/api/v1", "t")
	require.Equal(t, protocol.CodeInternalError, protocol.ErrorCode(err))
}

func TestAgentBaseURL(t *testing.T) {
	require.Equal(t, "http://127.0.0.1:28765/api/v1", AgentBaseURL(28765))
}
