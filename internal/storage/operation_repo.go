package storage

import (
	"context"
	"database/sql"
	"time"

	"github.com/google/uuid"
)

// Operation is an audit record of one MCP tool invocation.
type Operation struct {
	ID         string    `json:"id"`
	HostID     string    `json:"host_id"`
	ToolName   string    `json:"tool_name"`
	RequestID  string    `json:"request_id"`
	Status     string    `json:"status"`
	StartedAt  time.Time `json:"started_at"`
	DurationMs int64     `json:"duration_ms"`
	Error      string    `json:"error,omitempty"`
}

// OperationRepo persists audit records.
type OperationRepo struct {
	db *DB
}

func NewOperationRepo(db *DB) *OperationRepo { return &OperationRepo{db: db} }

// Insert writes one operation record synchronously.
func (r *OperationRepo) Insert(ctx context.Context, op *Operation) error {
	if op.ID == "" {
		op.ID = "op-" + uuid.NewString()
	}
	if op.StartedAt.IsZero() {
		op.StartedAt = time.Now().UTC()
	}
	var errVal any
	if op.Error != "" {
		errVal = op.Error
	}
	// Operations that are not tied to a host (for example ssh_list_hosts) are
	// stored with host_id NULL so the foreign key to hosts(id) stays valid.
	var hostVal any
	if op.HostID != "" {
		hostVal = op.HostID
	}
	_, err := r.db.ExecContext(ctx, `INSERT INTO operations
		(id, host_id, tool_name, request_id, status, started_at, duration_ms, error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		op.ID, hostVal, op.ToolName, op.RequestID, op.Status,
		op.StartedAt.UTC().Format(time.RFC3339), op.DurationMs, errVal)
	return err
}

// ListByHostID returns recent operations for a host, newest first.
func (r *OperationRepo) ListByHostID(ctx context.Context, hostID string, limit int) ([]Operation, error) {
	if limit <= 0 {
		limit = 50
	}
	query := `SELECT id, COALESCE(host_id, ''), tool_name, COALESCE(request_id, ''), status,
		started_at, COALESCE(duration_ms, 0), COALESCE(error, '') FROM operations
		WHERE host_id = ? ORDER BY started_at DESC, rowid DESC LIMIT ?`
	if hostID == "" {
		query = `SELECT id, COALESCE(host_id, ''), tool_name, COALESCE(request_id, ''), status,
		started_at, COALESCE(duration_ms, 0), COALESCE(error, '') FROM operations
		WHERE host_id IS NULL ORDER BY started_at DESC, rowid DESC LIMIT ?`
		rows, err := r.db.QueryContext(ctx, query, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		return scanOperations(rows)
	}
	rows, err := r.db.QueryContext(ctx, query, hostID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOperations(rows)
}

func scanOperations(rows *sql.Rows) ([]Operation, error) {
	var out []Operation
	for rows.Next() {
		var op Operation
		var started string
		if err := rows.Scan(&op.ID, &op.HostID, &op.ToolName, &op.RequestID, &op.Status, &started, &op.DurationMs, &op.Error); err != nil {
			return nil, err
		}
		op.StartedAt = parseTimeString(started)
		out = append(out, op)
	}
	return out, rows.Err()
}

// DeleteOlderThan prunes operation records older than cutoff.
func (r *OperationRepo) DeleteOlderThan(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := r.db.ExecContext(ctx, `DELETE FROM operations WHERE started_at < ?`, cutoff.UTC().Format(time.RFC3339))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// OperationLogger decouples audit writes from tool execution: callers enqueue
// records without waiting for SQLite, and a single background goroutine writes
// them in order. When the buffer is full records are dropped instead of
// blocking tool calls.
type OperationLogger struct {
	repo *OperationRepo
	ch   chan Operation
	done chan struct{}
}

// NewOperationLogger creates and starts an asynchronous audit writer.
func NewOperationLogger(repo *OperationRepo, buffer int) *OperationLogger {
	if buffer <= 0 {
		buffer = 1024
	}
	l := &OperationLogger{
		repo: repo,
		ch:   make(chan Operation, buffer),
		done: make(chan struct{}),
	}
	go l.run()
	return l
}

func (l *OperationLogger) run() {
	defer close(l.done)
	for op := range l.ch {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = l.repo.Insert(ctx, &op)
		cancel()
	}
}

// Log enqueues an audit record without blocking. It returns false if dropped.
func (l *OperationLogger) Log(op Operation) bool {
	if l == nil {
		return false
	}
	select {
	case l.ch <- op:
		return true
	default:
		return false
	}
}

// Close drains pending records and stops the writer.
func (l *OperationLogger) Close() {
	if l == nil {
		return
	}
	close(l.ch)
	<-l.done
}
