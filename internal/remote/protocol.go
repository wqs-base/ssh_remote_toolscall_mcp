package remote

import (
	"fmt"
	"strings"

	"ssh-remote-mcp/pkg/protocol"
)

// AgentBaseURL builds the loopback base URL for a tunnel local port.
func AgentBaseURL(localPort int) string {
	return fmt.Sprintf("http://127.0.0.1:%d/api/v1", localPort)
}

// IsProtocolVersionSupported reports whether the agent protocol version is
// compatible with this client.
func IsProtocolVersionSupported(version int) bool {
	return version == ProtocolVersion
}

// CheckHealth validates a health payload for compatibility.
func CheckHealth(h *protocol.HealthData) error {
	if h == nil {
		return &protocol.APIError{Code: protocol.CodeInternalError, Message: "empty health response"}
	}
	if h.Status != "ok" {
		return &protocol.APIError{Code: protocol.CodeInternalError, Message: fmt.Sprintf("agent status is %q", h.Status)}
	}
	if !IsProtocolVersionSupported(h.ProtocolVersion) {
		return &protocol.APIError{
			Code:    protocol.CodeProtocolVersionUnsupport,
			Message: fmt.Sprintf("agent protocol version %d is not supported (want %d)", h.ProtocolVersion, ProtocolVersion),
		}
	}
	if strings.TrimSpace(h.APIVersion) != protocol.APIVersion {
		return &protocol.APIError{
			Code:    protocol.CodeProtocolVersionUnsupport,
			Message: fmt.Sprintf("agent API version %q is not supported (want %q)", h.APIVersion, protocol.APIVersion),
		}
	}
	return nil
}
