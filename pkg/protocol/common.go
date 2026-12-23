// Package protocol defines the wire protocol shared by the local MCP server
// and the remote_tool agent.
package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
)

const (
	// Version is the release version of both binaries.
	Version = "0.1.0"
	// APIVersion is the REST API path version.
	APIVersion = "v1"
	// ProtocolVersion is the agent protocol version understood by this build.
	ProtocolVersion = 1
	// DefaultAgentPort is the default remote agent listen port.
	DefaultAgentPort = 18765
)

// Error codes defined by the agent protocol.
const (
	CodeInvalidArgument          = "INVALID_ARGUMENT"
	CodeUnauthorized             = "UNAUTHORIZED"
	CodeToolNotFound             = "TOOL_NOT_FOUND"
	CodeToolExecutionFailed      = "TOOL_EXECUTION_FAILED"
	CodePermissionDenied         = "PERMISSION_DENIED"
	CodeTaskNotFound             = "TASK_NOT_FOUND"
	CodeTaskTimeout              = "TASK_TIMEOUT"
	CodeResourceLimit            = "RESOURCE_LIMIT"
	CodeInternalError            = "INTERNAL_ERROR"
	CodeProtocolVersionUnsupport = "PROTOCOL_VERSION_UNSUPPORTED"
)

// APIError is the structured error carried in a Response envelope.
type APIError struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if len(e.Details) == 0 {
		return fmt.Sprintf("%s: %s", e.Code, e.Message)
	}
	b, _ := json.Marshal(e.Details)
	return fmt.Sprintf("%s: %s %s", e.Code, e.Message, string(b))
}

// NewAPIError builds an APIError without details.
func NewAPIError(code, message string) *APIError {
	return &APIError{Code: code, Message: message}
}

// NewAPIErrorf builds an APIError with a formatted message.
func NewAPIErrorf(code, format string, args ...any) *APIError {
	return &APIError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// WithDetails returns a copy of the error with details attached.
func (e *APIError) WithDetails(details map[string]any) *APIError {
	if e == nil {
		return nil
	}
	cp := *e
	cp.Details = details
	return &cp
}

// ErrorCode extracts the protocol error code from err.
func ErrorCode(err error) string {
	var ae *APIError
	if errors.As(err, &ae) && ae != nil {
		return ae.Code
	}
	return CodeInternalError
}

// AsAPIError converts any error into an *APIError.
func AsAPIError(err error) *APIError {
	if err == nil {
		return nil
	}
	var ae *APIError
	if errors.As(err, &ae) && ae != nil {
		return ae
	}
	return &APIError{Code: CodeInternalError, Message: err.Error()}
}

// HTTPStatusForCode maps protocol error codes to HTTP status codes.
func HTTPStatusForCode(code string) int {
	switch code {
	case CodeInvalidArgument, CodeProtocolVersionUnsupport:
		return http.StatusBadRequest
	case CodeUnauthorized:
		return http.StatusUnauthorized
	case CodePermissionDenied:
		return http.StatusForbidden
	case CodeToolNotFound, CodeTaskNotFound:
		return http.StatusNotFound
	case CodeTaskTimeout:
		return http.StatusRequestTimeout
	case CodeResourceLimit:
		return http.StatusTooManyRequests
	default:
		return http.StatusInternalServerError
	}
}

// Response is the unified envelope for all agent API responses.
type Response struct {
	RequestID string          `json:"request_id"`
	Success   bool            `json:"success"`
	Data      json.RawMessage `json:"data"`
	Error     *APIError       `json:"error"`
	Timestamp string          `json:"timestamp"`
}

// NewSuccessResponse wraps data into a success envelope.
func NewSuccessResponse(requestID string, data any) (*Response, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	if requestID == "" {
		requestID = NewRequestID()
	}
	return &Response{
		RequestID: requestID,
		Success:   true,
		Data:      raw,
		Error:     nil,
		Timestamp: NowRFC3339(),
	}, nil
}

// NewErrorResponse wraps an error into a failure envelope.
func NewErrorResponse(requestID string, apiErr *APIError) *Response {
	if requestID == "" {
		requestID = NewRequestID()
	}
	if apiErr == nil {
		apiErr = NewAPIError(CodeInternalError, "unknown error")
	}
	return &Response{
		RequestID: requestID,
		Success:   false,
		Data:      nil,
		Error:     apiErr,
		Timestamp: NowRFC3339(),
	}
}

// DecodeData unmarshals the envelope data into target.
func (r *Response) DecodeData(target any) error {
	if r == nil {
		return errors.New("nil response")
	}
	if !r.Success || r.Error != nil {
		if r.Error != nil {
			return r.Error
		}
		return NewAPIError(CodeInternalError, "request failed without error details")
	}
	if len(r.Data) == 0 || string(r.Data) == "null" {
		return nil
	}
	return json.Unmarshal(r.Data, target)
}

// NewRequestID returns a new unique request identifier.
func NewRequestID() string {
	return "req-" + uuid.NewString()
}

// NowRFC3339 formats the current time in UTC RFC3339.
func NowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339)
}

// FormatTime formats t in UTC RFC3339, returning empty string for zero time.
func FormatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// FormatTimePtr formats an optional time.
func FormatTimePtr(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

// ParseTime parses an RFC3339 timestamp.
func ParseTime(s string) (time.Time, error) {
	return time.Parse(time.RFC3339, s)
}
