package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/internal/app"
	"ssh-remote-mcp/internal/config"
	"ssh-remote-mcp/internal/storage"
)

func newTestApp(t *testing.T, dataDir string) (*app.App, *httptest.Server) {
	t.Helper()
	cfg := config.Default()
	cfg.Storage.DataDir = dataDir
	cfg.Logging.Level = "error"
	paths, err := cfg.Resolve()
	require.NoError(t, err)
	a, err := app.New(cfg, paths)
	require.NoError(t, err)
	ts := httptest.NewServer(a.Router())
	return a, ts
}

func localJSON(t *testing.T, method, url string, body any) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, reader)
	require.NoError(t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(data, &out), string(data))
	return resp.StatusCode, out
}

func TestLocalManagementAPI(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	a, ts := newTestApp(t, dataDir)

	// Health.
	status, body := localJSON(t, http.MethodGet, ts.URL+"/api/v1/health", nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, true, body["success"])
	data := body["data"].(map[string]any)
	require.Equal(t, "ok", data["status"])

	// Validation error.
	status, body = localJSON(t, http.MethodPost, ts.URL+"/api/v1/hosts", map[string]any{"name": "only-name"})
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, false, body["success"])
	require.Equal(t, "INVALID_ARGUMENT", body["error"].(map[string]any)["code"])

	// Add host.
	status, body = localJSON(t, http.MethodPost, ts.URL+"/api/v1/hosts", map[string]any{
		"name": "api-host", "host": "10.9.8.7", "port": 2222, "username": "root",
		"auth_type": "password", "password": "api-secret", "auto_connect": false,
	})
	require.Equal(t, http.StatusCreated, status, "%v", body)
	data = body["data"].(map[string]any)
	host := data["host"].(map[string]any)
	hostID := host["id"].(string)
	require.NotEmpty(t, hostID)
	require.Equal(t, "credential:"+hostID, host["auth_ref"])
	require.NotContains(t, string(mustJSON(t, body)), "api-secret")
	st := data["status"].(map[string]any)
	require.Equal(t, "disconnected", st["ssh_status"])
	require.Equal(t, false, st["ready"])

	// List, get, update.
	status, body = localJSON(t, http.MethodGet, ts.URL+"/api/v1/hosts", nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, float64(1), body["data"].(map[string]any)["total"])

	status, body = localJSON(t, http.MethodGet, ts.URL+"/api/v1/hosts/"+hostID, nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "api-host", body["data"].(map[string]any)["host"].(map[string]any)["name"])

	status, body = localJSON(t, http.MethodPut, ts.URL+"/api/v1/hosts/"+hostID, map[string]any{"name": "api-host-renamed", "port": 2200})
	require.Equal(t, http.StatusOK, status, "%v", body)
	updated := body["data"].(map[string]any)["host"].(map[string]any)
	require.Equal(t, "api-host-renamed", updated["name"])
	require.Equal(t, float64(2200), updated["port"])

	// Status endpoints.
	status, body = localJSON(t, http.MethodGet, ts.URL+"/api/v1/hosts/"+hostID+"/status", nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, false, body["data"].(map[string]any)["ready"])

	status, body = localJSON(t, http.MethodGet, ts.URL+"/api/v1/hosts/"+hostID+"/agent/status", nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "disconnected", body["data"].(map[string]any)["ssh_status"])

	// Disconnect on an already disconnected host succeeds.
	status, body = localJSON(t, http.MethodPost, ts.URL+"/api/v1/hosts/"+hostID+"/disconnect", nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, false, body["data"].(map[string]any)["ready"])

	// Unknown host returns 404.
	status, body = localJSON(t, http.MethodGet, ts.URL+"/api/v1/hosts/host-missing/status", nil)
	require.Equal(t, http.StatusNotFound, status)
	require.Equal(t, "NOT_FOUND", body["error"].(map[string]any)["code"])
	status, _ = localJSON(t, http.MethodGet, ts.URL+"/api/v1/nope", nil)
	require.Equal(t, http.StatusNotFound, status)

	// MCP tool call generates an asynchronous audit record.
	mcpPostJSON(t, ts.URL+"/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "ssh_list_hosts", "arguments": map[string]any{}},
	})
	// Give the async logger a moment to flush.
	ts.Close()
	a.Close()

	// Re-open the database to check persistence and audit records.
	db, err := storage.Open(filepath.Join(dataDir, "data.db"))
	require.NoError(t, err)
	defer db.Close()
	hosts, err := storage.NewHostRepo(db).List(context.Background())
	require.NoError(t, err)
	require.Len(t, hosts, 1)
	require.Equal(t, "api-host-renamed", hosts[0].Name)
	require.NotContains(t, hosts[0].AuthRef, "api-secret")

	ops, err := storage.NewOperationRepo(db).ListByHostID(context.Background(), "", 10)
	require.NoError(t, err)
	found := false
	for _, op := range ops {
		if op.ToolName == "ssh_list_hosts" && op.Status == "success" {
			found = true
		}
	}
	require.True(t, found, "expected audit record for ssh_list_hosts, got %+v", ops)

	// A new app instance on the same data directory restores the host.
	a2, ts2 := newTestApp(t, dataDir)
	defer func() { ts2.Close(); a2.Close() }()
	status, body = localJSON(t, http.MethodGet, ts2.URL+"/api/v1/hosts", nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, float64(1), body["data"].(map[string]any)["total"])

	// Delete host.
	status, body = localJSON(t, http.MethodDelete, ts2.URL+"/api/v1/hosts/"+hostID, nil)
	require.Equal(t, http.StatusOK, status, "%v", body)
	require.Equal(t, true, body["data"].(map[string]any)["removed"])
	status, _ = localJSON(t, http.MethodGet, ts2.URL+"/api/v1/hosts/"+hostID, nil)
	require.Equal(t, http.StatusNotFound, status)
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func mcpPostJSON(t *testing.T, url string, body any) map[string]any {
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
