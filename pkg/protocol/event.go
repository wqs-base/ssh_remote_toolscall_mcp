package protocol

// Event types reserved for the WebSocket event stream. The MVP uses HTTP
// polling only; these definitions keep the wire contract stable for a later
// WebSocket implementation.
const (
	EventTaskStarted        = "task.started"
	EventTaskStdout         = "task.stdout"
	EventTaskStderr         = "task.stderr"
	EventTaskInputRequired  = "task.input_required"
	EventTaskCompleted      = "task.completed"
	EventTaskFailed         = "task.failed"
	EventTaskCancelled      = "task.cancelled"
	EventTaskTimeout        = "task.timeout"
	EventTaskOutputTruncate = "task.output_truncated"
)

// Event is a single task event.
type Event struct {
	EventID   int64          `json:"event_id"`
	TaskID    string         `json:"task_id"`
	Type      string         `json:"type"`
	Payload   map[string]any `json:"payload,omitempty"`
	CreatedAt string         `json:"created_at"`
}
