// Package host manages host configuration, SSH/agent lifecycle and the
// derived READY state for each host.
package host

import "ssh-remote-mcp/internal/storage"

// Host is the persisted host configuration.
type Host = storage.Host

// SSH status values.
const (
	SSHDisconnected = "disconnected"
	SSHConnecting   = "connecting"
	SSHConnected    = "connected"
	SSHError        = "error"
)

// Agent status values.
const (
	AgentUnknown      = "unknown"
	AgentNotInstalled = "not_installed"
	AgentInstalled    = "installed"
	AgentStarting     = "starting"
	AgentRunning      = "running"
	AgentUnhealthy    = "unhealthy"
	AgentError        = "error"
)
