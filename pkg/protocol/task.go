package protocol

// Task status values.
const (
	TaskPending    = "pending"
	TaskRunning    = "running"
	TaskCancelling = "cancelling"
	TaskCompleted  = "completed"
	TaskFailed     = "failed"
	TaskCancelled  = "cancelled"
	TaskTimeout    = "timeout"
)

// IsTerminalTaskStatus reports whether status is a final task state.
func IsTerminalTaskStatus(status string) bool {
	switch status {
	case TaskCompleted, TaskFailed, TaskCancelled, TaskTimeout:
		return true
	}
	return false
}

// TaskCreateRequest is the body of POST /api/v1/tasks.
type TaskCreateRequest struct {
	Type          string            `json:"type,omitempty"`
	Command       string            `json:"command"`
	Shell         string            `json:"shell,omitempty"`
	WorkingDir    string            `json:"working_dir,omitempty"`
	Environment   map[string]string `json:"environment,omitempty"`
	TimeoutMs     int64             `json:"timeout_ms,omitempty"`
	MaxOutputSize int64             `json:"max_output_size,omitempty"`
	Interactive   bool              `json:"interactive,omitempty"`
}

// TaskCreateData is the payload returned when a task is created.
type TaskCreateData struct {
	TaskID string `json:"task_id"`
	Status string `json:"status"`
}

// TaskInfo describes a remote task.
type TaskInfo struct {
	TaskID      string  `json:"task_id"`
	Type        string  `json:"type"`
	Status      string  `json:"status"`
	Command     string  `json:"command,omitempty"`
	WorkingDir  string  `json:"working_dir,omitempty"`
	PID         int     `json:"pid,omitempty"`
	ExitCode    *int    `json:"exit_code,omitempty"`
	CreatedAt   string  `json:"created_at"`
	StartedAt   *string `json:"started_at,omitempty"`
	FinishedAt  *string `json:"finished_at,omitempty"`
	TimeoutMs   int64   `json:"timeout_ms,omitempty"`
	Interactive bool    `json:"interactive,omitempty"`
	Error       string  `json:"error,omitempty"`
}

// TaskOutputData is the payload of GET /api/v1/tasks/{id}/output.
type TaskOutputData struct {
	TaskID     string `json:"task_id"`
	Stream     string `json:"stream"`
	Offset     int64  `json:"offset"`
	NextOffset int64  `json:"next_offset"`
	Content    string `json:"content"`
	EOF        bool   `json:"eof"`
	Truncated  bool   `json:"truncated"`
}

// TaskInputRequest is the body of POST /api/v1/tasks/{id}/input.
type TaskInputRequest struct {
	Data string `json:"data"`
}

// TaskInputData is the payload returned by the input endpoint.
type TaskInputData struct {
	TaskID  string `json:"task_id"`
	Written int    `json:"written"`
}

// TaskCancelData is the payload returned by the cancel endpoint.
type TaskCancelData struct {
	TaskID string `json:"task_id"`
	Status string `json:"status"`
}

// TaskListData is the payload returned by GET /api/v1/tasks.
type TaskListData struct {
	Tasks []TaskInfo `json:"tasks"`
	Total int        `json:"total"`
}
