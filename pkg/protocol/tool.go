package protocol

import (
	"encoding/json"
)

// ToolDefinition describes a native tool exposed by the agent.
type ToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// ToolMetadata carries execution metadata for a native tool call.
type ToolMetadata struct {
	DurationMs int64 `json:"duration_ms"`
	Truncated  bool  `json:"truncated"`
}

// ToolError is a tool-level error reported by a native tool.
type ToolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ToolResult is the result of a native tool execution.
type ToolResult struct {
	Success  bool            `json:"success"`
	Data     json.RawMessage `json:"data,omitempty"`
	Error    *ToolError      `json:"error,omitempty"`
	Metadata ToolMetadata    `json:"metadata"`
}

// ToolExecuteRequest is the body of POST /api/v1/tools/execute.
type ToolExecuteRequest struct {
	RequestID string          `json:"request_id,omitempty"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	TimeoutMs int64           `json:"timeout_ms,omitempty"`
}

// ToolExecuteData is the data payload of a successful tool execution.
type ToolExecuteData struct {
	Tool     string          `json:"tool"`
	ExitCode int             `json:"exit_code"`
	Result   json.RawMessage `json:"result"`
	Metadata ToolMetadata    `json:"metadata"`
}

// ShellRequest is the body of POST /api/v1/shell/execute.
type ShellRequest struct {
	Command       string            `json:"command"`
	Shell         string            `json:"shell,omitempty"`
	WorkingDir    string            `json:"working_dir,omitempty"`
	Environment   map[string]string `json:"environment,omitempty"`
	TimeoutMs     int64             `json:"timeout_ms,omitempty"`
	MaxOutputSize int64             `json:"max_output_size,omitempty"`
	Interactive   bool              `json:"interactive,omitempty"`
}

// ShellResult is the data payload of a synchronous shell execution.
type ShellResult struct {
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	DurationMs int64  `json:"duration_ms"`
	Truncated  bool   `json:"truncated"`
	TimedOut   bool   `json:"timed_out"`
}

// HealthData is the payload of GET /api/v1/health.
type HealthData struct {
	Status          string `json:"status"`
	Version         string `json:"version"`
	APIVersion      string `json:"api_version"`
	ProtocolVersion int    `json:"protocol_version"`
	OS              string `json:"os"`
	Arch            string `json:"arch"`
	PID             int    `json:"pid"`
	UptimeSeconds   int64  `json:"uptime_seconds"`
}

// AgentInfo is the payload of GET /api/v1/info.
type AgentInfo struct {
	Agent          HealthData     `json:"agent"`
	System         SystemInfoData `json:"system"`
	DataDir        string         `json:"data_dir"`
	Listen         string         `json:"listen"`
	Capabilities   []string       `json:"capabilities"`
	Limits         map[string]any `json:"limits"`
	StartedAt      string         `json:"started_at"`
	BinaryVersion  string         `json:"binary_version"`
	ProtocolCompat int            `json:"protocol_compat"`
}

// SystemInfoData is the structured system information returned by system_info.
type SystemInfoData struct {
	Hostname      string   `json:"hostname"`
	OS            string   `json:"os"`
	KernelVersion string   `json:"kernel_version"`
	KernelRelease string   `json:"kernel_release"`
	Arch          string   `json:"arch"`
	User          string   `json:"user"`
	UID           string   `json:"uid"`
	Home          string   `json:"home"`
	NumCPU        int      `json:"num_cpu"`
	GoVersion     string   `json:"go_version"`
	UptimeSeconds float64  `json:"uptime_seconds"`
	LoadAvg       []string `json:"load_avg,omitempty"`
	MemTotalBytes uint64   `json:"mem_total_bytes,omitempty"`
	MemAvailBytes uint64   `json:"mem_available_bytes,omitempty"`
	BootTime      string   `json:"boot_time,omitempty"`
}
