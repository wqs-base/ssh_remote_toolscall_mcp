package storage

import (
	"context"
	"database/sql"
	"time"

	"github.com/google/uuid"
)

// Connection records one SSH connection session.
type Connection struct {
	ID             string     `json:"id"`
	HostID         string     `json:"host_id"`
	Status         string     `json:"status"`
	LocalPort      int        `json:"local_port,omitempty"`
	ConnectedAt    *time.Time `json:"connected_at,omitempty"`
	DisconnectedAt *time.Time `json:"disconnected_at,omitempty"`
	Error          string     `json:"error,omitempty"`
}

// ConnectionRepo persists connection history.
type ConnectionRepo struct {
	db *DB
}

func NewConnectionRepo(db *DB) *ConnectionRepo { return &ConnectionRepo{db: db} }

// Create inserts a connection record and returns its ID.
func (r *ConnectionRepo) Create(ctx context.Context, c *Connection) (string, error) {
	if c.ID == "" {
		c.ID = "conn-" + uuid.NewString()
	}
	var connected any
	if c.ConnectedAt != nil && !c.ConnectedAt.IsZero() {
		connected = c.ConnectedAt.UTC().Format(time.RFC3339)
	}
	_, err := r.db.ExecContext(ctx, `INSERT INTO connections
		(id, host_id, status, local_port, connected_at, disconnected_at, error)
		VALUES (?, ?, ?, ?, ?, NULL, ?)`,
		c.ID, c.HostID, c.Status, nullInt(c.LocalPort), connected, c.Error)
	return c.ID, err
}

// UpdateStatus updates a connection record when its state changes.
func (r *ConnectionRepo) UpdateStatus(ctx context.Context, id, status string, localPort int, disconnectedAt *time.Time, errMsg string) error {
	var disconnected any
	if disconnectedAt != nil && !disconnectedAt.IsZero() {
		disconnected = disconnectedAt.UTC().Format(time.RFC3339)
	}
	var errVal any
	if errMsg != "" {
		errVal = errMsg
	}
	_, err := r.db.ExecContext(ctx, `UPDATE connections SET
		status = ?,
		local_port = CASE WHEN ? > 0 THEN ? ELSE local_port END,
		disconnected_at = COALESCE(?, disconnected_at),
		error = COALESCE(?, error)
		WHERE id = ?`, status, localPort, localPort, disconnected, errVal, id)
	return err
}

// ListByHostID returns recent connections for a host, newest first.
func (r *ConnectionRepo) ListByHostID(ctx context.Context, hostID string, limit int) ([]Connection, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := r.db.QueryContext(ctx, `SELECT id, host_id, status, COALESCE(local_port, 0),
		connected_at, disconnected_at, COALESCE(error, '') FROM connections
		WHERE host_id = ? ORDER BY connected_at DESC, rowid DESC LIMIT ?`, hostID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Connection
	for rows.Next() {
		var c Connection
		var localPort int
		var connected, disconnected sql.NullString
		if err := rows.Scan(&c.ID, &c.HostID, &c.Status, &localPort, &connected, &disconnected, &c.Error); err != nil {
			return nil, err
		}
		c.LocalPort = localPort
		if connected.Valid && connected.String != "" {
			t := parseTimeString(connected.String)
			c.ConnectedAt = &t
		}
		if disconnected.Valid && disconnected.String != "" {
			t := parseTimeString(disconnected.String)
			c.DisconnectedAt = &t
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteOlderThan prunes connection records older than cutoff.
func (r *ConnectionRepo) DeleteOlderThan(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := r.db.ExecContext(ctx, `DELETE FROM connections WHERE COALESCE(connected_at, '') < ?`, cutoff.UTC().Format(time.RFC3339))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func nullInt(v int) any {
	if v <= 0 {
		return nil
	}
	return v
}
