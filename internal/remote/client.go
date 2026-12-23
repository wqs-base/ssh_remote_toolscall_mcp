package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"ssh-remote-mcp/pkg/protocol"
)

// ProtocolVersion is the agent protocol version this client speaks.
const ProtocolVersion = protocol.ProtocolVersion

// Client calls the remote agent REST API.
type Client struct {
	http             *http.Client
	maxResponseBytes int64
}

// NewClient creates a remote agent client. maxResponseBytes bounds response
// bodies read from the agent (default 32 MiB).
func NewClient(maxResponseBytes int64) *Client {
	if maxResponseBytes <= 0 {
		maxResponseBytes = 32 << 20
	}
	return &Client{http: NewHTTPClient(), maxResponseBytes: maxResponseBytes}
}

func (c *Client) endpoint(baseURL, path string, query url.Values) (string, error) {
	u, err := url.Parse(strings.TrimRight(baseURL, "/") + path)
	if err != nil {
		return "", err
	}
	if query != nil {
		u.RawQuery = query.Encode()
	}
	return u.String(), nil
}

// do performs one JSON request and decodes the unified envelope. It returns
// the response request ID for audit correlation.
func (c *Client) do(ctx context.Context, baseURL, token, method, path string, query url.Values, body any, out any, requestID string) (string, error) {
	endpoint, err := c.endpoint(baseURL, path, query)
	if err != nil {
		return requestID, &protocol.APIError{Code: protocol.CodeInternalError, Message: fmt.Sprintf("invalid agent URL: %v", err)}
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return requestID, &protocol.APIError{Code: protocol.CodeInvalidArgument, Message: fmt.Sprintf("encode request: %v", err)}
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return requestID, &protocol.APIError{Code: protocol.CodeInternalError, Message: fmt.Sprintf("build request: %v", err)}
	}
	if requestID == "" {
		requestID = protocol.NewRequestID()
	}
	req.Header.Set("X-Request-ID", requestID)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return requestID, &protocol.APIError{Code: protocol.CodeTaskTimeout, Message: "remote agent request timed out"}
		}
		if errors.Is(err, context.Canceled) {
			return requestID, &protocol.APIError{Code: protocol.CodeInternalError, Message: "remote agent request cancelled"}
		}
		return requestID, &protocol.APIError{Code: protocol.CodeInternalError, Message: fmt.Sprintf("remote agent request failed: %v", err)}
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, c.maxResponseBytes+1))
	if err != nil {
		return requestID, &protocol.APIError{Code: protocol.CodeInternalError, Message: fmt.Sprintf("read agent response: %v", err)}
	}
	if int64(len(raw)) > c.maxResponseBytes {
		return requestID, &protocol.APIError{Code: protocol.CodeResourceLimit, Message: fmt.Sprintf("agent response exceeds %d bytes", c.maxResponseBytes)}
	}

	var envelope protocol.Response
	if err := json.Unmarshal(raw, &envelope); err != nil {
		snippet := strings.TrimSpace(string(raw))
		if len(snippet) > 256 {
			snippet = snippet[:256]
		}
		return requestID, &protocol.APIError{
			Code:    protocol.CodeInternalError,
			Message: fmt.Sprintf("agent returned HTTP %d with a non-JSON body: %s", resp.StatusCode, snippet),
		}
	}
	respRequestID := envelope.RequestID
	if respRequestID == "" {
		respRequestID = requestID
	}
	if !envelope.Success || envelope.Error != nil {
		if envelope.Error != nil {
			return respRequestID, &protocol.APIError{
				Code:    envelope.Error.Code,
				Message: envelope.Error.Message,
				Details: envelope.Error.Details,
			}
		}
		return respRequestID, &protocol.APIError{
			Code:    protocol.CodeInternalError,
			Message: fmt.Sprintf("agent returned HTTP %d without error details", resp.StatusCode),
		}
	}
	if out != nil && len(envelope.Data) > 0 && string(envelope.Data) != "null" {
		if err := json.Unmarshal(envelope.Data, out); err != nil {
			return respRequestID, &protocol.APIError{Code: protocol.CodeInternalError, Message: fmt.Sprintf("decode agent response data: %v", err)}
		}
	}
	return respRequestID, nil
}

// Health calls GET /health.
func (c *Client) Health(ctx context.Context, baseURL, token string) (*protocol.HealthData, error) {
	var out protocol.HealthData
	if _, err := c.do(ctx, baseURL, token, http.MethodGet, "/health", nil, nil, &out, ""); err != nil {
		return nil, err
	}
	return &out, nil
}

// Info calls GET /info.
func (c *Client) Info(ctx context.Context, baseURL, token string) (*protocol.AgentInfo, error) {
	var out protocol.AgentInfo
	if _, err := c.do(ctx, baseURL, token, http.MethodGet, "/info", nil, nil, &out, ""); err != nil {
		return nil, err
	}
	return &out, nil
}

// Tools calls GET /tools.
func (c *Client) Tools(ctx context.Context, baseURL, token string) ([]protocol.ToolDefinition, error) {
	var out struct {
		Tools []protocol.ToolDefinition `json:"tools"`
	}
	if _, err := c.do(ctx, baseURL, token, http.MethodGet, "/tools", nil, nil, &out, ""); err != nil {
		return nil, err
	}
	return out.Tools, nil
}

// ExecuteTool calls POST /tools/execute.
func (c *Client) ExecuteTool(ctx context.Context, baseURL, token string, req protocol.ToolExecuteRequest) (*protocol.ToolExecuteData, error) {
	var out protocol.ToolExecuteData
	if _, err := c.do(ctx, baseURL, token, http.MethodPost, "/tools/execute", nil, req, &out, req.RequestID); err != nil {
		return nil, err
	}
	return &out, nil
}

// ShellExecute calls POST /shell/execute.
func (c *Client) ShellExecute(ctx context.Context, baseURL, token string, req protocol.ShellRequest) (*protocol.ShellResult, error) {
	var out protocol.ShellResult
	if _, err := c.do(ctx, baseURL, token, http.MethodPost, "/shell/execute", nil, req, &out, ""); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateTask calls POST /tasks.
func (c *Client) CreateTask(ctx context.Context, baseURL, token string, req protocol.TaskCreateRequest) (*protocol.TaskCreateData, error) {
	var out protocol.TaskCreateData
	if _, err := c.do(ctx, baseURL, token, http.MethodPost, "/tasks", nil, req, &out, ""); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetTask calls GET /tasks/{id}.
func (c *Client) GetTask(ctx context.Context, baseURL, token, taskID string) (*protocol.TaskInfo, error) {
	var out protocol.TaskInfo
	if _, err := c.do(ctx, baseURL, token, http.MethodGet, "/tasks/"+url.PathEscape(taskID), nil, nil, &out, ""); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListTasks calls GET /tasks.
func (c *Client) ListTasks(ctx context.Context, baseURL, token string, limit int) ([]protocol.TaskInfo, error) {
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	var out protocol.TaskListData
	if _, err := c.do(ctx, baseURL, token, http.MethodGet, "/tasks", q, nil, &out, ""); err != nil {
		return nil, err
	}
	return out.Tasks, nil
}

// GetTaskOutput calls GET /tasks/{id}/output.
func (c *Client) GetTaskOutput(ctx context.Context, baseURL, token, taskID, stream string, offset, limit int64) (*protocol.TaskOutputData, error) {
	q := url.Values{}
	if stream != "" {
		q.Set("stream", stream)
	}
	q.Set("offset", fmt.Sprintf("%d", offset))
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	var out protocol.TaskOutputData
	if _, err := c.do(ctx, baseURL, token, http.MethodGet, "/tasks/"+url.PathEscape(taskID)+"/output", q, nil, &out, ""); err != nil {
		return nil, err
	}
	return &out, nil
}

// TaskInput calls POST /tasks/{id}/input.
func (c *Client) TaskInput(ctx context.Context, baseURL, token, taskID, data string) (*protocol.TaskInputData, error) {
	var out protocol.TaskInputData
	if _, err := c.do(ctx, baseURL, token, http.MethodPost, "/tasks/"+url.PathEscape(taskID)+"/input", nil, protocol.TaskInputRequest{Data: data}, &out, ""); err != nil {
		return nil, err
	}
	return &out, nil
}

// CancelTask calls POST /tasks/{id}/cancel.
func (c *Client) CancelTask(ctx context.Context, baseURL, token, taskID string) (*protocol.TaskCancelData, error) {
	var out protocol.TaskCancelData
	if _, err := c.do(ctx, baseURL, token, http.MethodPost, "/tasks/"+url.PathEscape(taskID)+"/cancel", nil, struct{}{}, &out, ""); err != nil {
		return nil, err
	}
	return &out, nil
}
