package protocol

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSuccessAndErrorEnvelope(t *testing.T) {
	resp, err := NewSuccessResponse("req-1", map[string]any{"ok": true})
	require.NoError(t, err)
	require.True(t, resp.Success)
	require.Equal(t, "req-1", resp.RequestID)
	require.Nil(t, resp.Error)
	require.NotEmpty(t, resp.Timestamp)

	raw, err := json.Marshal(resp)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"success":true`)
	require.Contains(t, string(raw), `"data":{"ok":true}`)
	require.Contains(t, string(raw), `"error":null`)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	for _, key := range []string{"request_id", "success", "data", "error", "timestamp"} {
		_, ok := decoded[key]
		require.True(t, ok, "envelope missing %s", key)
	}

	errResp := NewErrorResponse("req-2", NewAPIErrorf(CodeInvalidArgument, "bad %s", "x"))
	require.False(t, errResp.Success)
	require.Nil(t, errResp.Data)
	require.NotNil(t, errResp.Error)
	require.Equal(t, CodeInvalidArgument, errResp.Error.Code)
	require.Equal(t, "bad x", errResp.Error.Message)
}

func TestDecodeData(t *testing.T) {
	resp, err := NewSuccessResponse("r", map[string]string{"name": "n"})
	require.NoError(t, err)
	var out struct {
		Name string `json:"name"`
	}
	require.NoError(t, resp.DecodeData(&out))
	require.Equal(t, "n", out.Name)

	errResp := NewErrorResponse("r", NewAPIError(CodeTaskNotFound, "missing"))
	err = errResp.DecodeData(&out)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, CodeTaskNotFound, apiErr.Code)
}

func TestErrorHelpers(t *testing.T) {
	base := NewAPIError(CodePermissionDenied, "denied")
	withDetails := base.WithDetails(map[string]any{"path": "/x"})
	require.NotContains(t, base.Error(), "path")
	require.Contains(t, withDetails.Error(), "/x")
	require.Contains(t, withDetails.Error(), CodePermissionDenied)

	wrapped := errors.New("plain")
	require.Equal(t, CodeInternalError, ErrorCode(wrapped))
	require.Equal(t, CodePermissionDenied, ErrorCode(withDetails))
	require.Equal(t, CodeInternalError, AsAPIError(wrapped).Code)
	require.Equal(t, "plain", AsAPIError(wrapped).Message)

	require.Equal(t, http.StatusBadRequest, HTTPStatusForCode(CodeInvalidArgument))
	require.Equal(t, http.StatusUnauthorized, HTTPStatusForCode(CodeUnauthorized))
	require.Equal(t, http.StatusForbidden, HTTPStatusForCode(CodePermissionDenied))
	require.Equal(t, http.StatusNotFound, HTTPStatusForCode(CodeToolNotFound))
	require.Equal(t, http.StatusNotFound, HTTPStatusForCode(CodeTaskNotFound))
	require.Equal(t, http.StatusRequestTimeout, HTTPStatusForCode(CodeTaskTimeout))
	require.Equal(t, http.StatusTooManyRequests, HTTPStatusForCode(CodeResourceLimit))
	require.Equal(t, http.StatusInternalServerError, HTTPStatusForCode(CodeInternalError))
	require.Equal(t, http.StatusInternalServerError, HTTPStatusForCode("UNKNOWN"))
}

func TestRequestIDAndTimeHelpers(t *testing.T) {
	id := NewRequestID()
	require.True(t, strings.HasPrefix(id, "req-"))
	require.NotEqual(t, id, NewRequestID())

	now := time.Now().UTC()
	formatted := FormatTime(now)
	parsed, err := ParseTime(formatted)
	require.NoError(t, err)
	require.WithinDuration(t, now, parsed, time.Second)
	require.Equal(t, "", FormatTime(time.Time{}))
	require.Nil(t, FormatTimePtr(nil))
	require.NotNil(t, FormatTimePtr(&now))
}

func TestTaskStatusHelpers(t *testing.T) {
	for _, s := range []string{TaskCompleted, TaskFailed, TaskCancelled, TaskTimeout} {
		require.True(t, IsTerminalTaskStatus(s), s)
	}
	for _, s := range []string{TaskPending, TaskRunning, TaskCancelling, "other"} {
		require.False(t, IsTerminalTaskStatus(s), s)
	}
}
