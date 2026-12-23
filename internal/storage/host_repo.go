package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Host is the persisted SSH host configuration. Credentials are never stored
// here: AuthRef only holds a reference such as "credential:<id>", "env:VAR" or
// "file:/path".
type Host struct {
	ID                 string    `json:"id"`
	Name               string    `json:"name"`
	Host               string    `json:"host"`
	Port               int       `json:"port"`
	Username           string    `json:"username"`
	AuthType           string    `json:"auth_type"`
	AuthRef            string    `json:"auth_ref,omitempty"`
	HostKeyFingerprint string    `json:"host_key_fingerprint,omitempty"`
	RemoteAgentPort    int       `json:"remote_agent_port"`
	AutoConnect        bool      `json:"auto_connect"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// HostRepo provides CRUD operations for hosts.
type HostRepo struct {
	db *DB
}

func NewHostRepo(db *DB) *HostRepo { return &HostRepo{db: db} }

const hostColumns = `id, name, host, port, username, auth_type, COALESCE(auth_ref, ''), COALESCE(host_key_fingerprint, ''), remote_agent_port, auto_connect, created_at, updated_at`

func scanHost(sc interface{ Scan(...any) error }) (*Host, error) {
	var h Host
	var auto int
	var created, updated string
	err := sc.Scan(&h.ID, &h.Name, &h.Host, &h.Port, &h.Username, &h.AuthType, &h.AuthRef, &h.HostKeyFingerprint, &h.RemoteAgentPort, &auto, &created, &updated)
	if err != nil {
		return nil, err
	}
	h.AutoConnect = auto != 0
	h.CreatedAt = parseTimeString(created)
	h.UpdatedAt = parseTimeString(updated)
	return &h, nil
}

// Create inserts a new host. The ID and timestamps are assigned when empty.
func (r *HostRepo) Create(ctx context.Context, h *Host) error {
	if h.ID == "" {
		h.ID = "host-" + uuid.NewString()
	}
	now := time.Now().UTC()
	if h.CreatedAt.IsZero() {
		h.CreatedAt = now
	}
	if h.UpdatedAt.IsZero() {
		h.UpdatedAt = now
	}
	if h.Port == 0 {
		h.Port = 22
	}
	if h.RemoteAgentPort == 0 {
		h.RemoteAgentPort = 18765
	}
	auto := 0
	if h.AutoConnect {
		auto = 1
	}
	_, err := r.db.ExecContext(ctx, `INSERT INTO hosts
		(id, name, host, port, username, auth_type, auth_ref, host_key_fingerprint, remote_agent_port, auto_connect, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		h.ID, h.Name, h.Host, h.Port, h.Username, h.AuthType, h.AuthRef, h.HostKeyFingerprint, h.RemoteAgentPort, auto,
		h.CreatedAt.UTC().Format(time.RFC3339), h.UpdatedAt.UTC().Format(time.RFC3339))
	if err != nil {
		if isUniqueConstraint(err) {
			return fmt.Errorf("%w: host name %q already exists", ErrConflict, h.Name)
		}
		return err
	}
	return nil
}

// GetByID returns a host by ID or ErrNotFound.
func (r *HostRepo) GetByID(ctx context.Context, id string) (*Host, error) {
	row := r.db.QueryRowContext(ctx, `SELECT `+hostColumns+` FROM hosts WHERE id = ?`, id)
	h, err := scanHost(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return h, err
}

// GetByName returns a host by unique name or ErrNotFound.
func (r *HostRepo) GetByName(ctx context.Context, name string) (*Host, error) {
	row := r.db.QueryRowContext(ctx, `SELECT `+hostColumns+` FROM hosts WHERE name = ?`, name)
	h, err := scanHost(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return h, err
}

// List returns all hosts ordered by creation time.
func (r *HostRepo) List(ctx context.Context) ([]Host, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+hostColumns+` FROM hosts ORDER BY created_at, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Host
	for rows.Next() {
		h, err := scanHost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *h)
	}
	return out, rows.Err()
}

// Update replaces the mutable configuration fields of an existing host.
func (r *HostRepo) Update(ctx context.Context, h *Host) error {
	h.UpdatedAt = time.Now().UTC()
	auto := 0
	if h.AutoConnect {
		auto = 1
	}
	res, err := r.db.ExecContext(ctx, `UPDATE hosts SET
		name = ?, host = ?, port = ?, username = ?, auth_type = ?, auth_ref = ?,
		host_key_fingerprint = ?, remote_agent_port = ?, auto_connect = ?, updated_at = ?
		WHERE id = ?`,
		h.Name, h.Host, h.Port, h.Username, h.AuthType, h.AuthRef, h.HostKeyFingerprint, h.RemoteAgentPort, auto,
		h.UpdatedAt.UTC().Format(time.RFC3339), h.ID)
	if err != nil {
		if isUniqueConstraint(err) {
			return fmt.Errorf("%w: host name %q already exists", ErrConflict, h.Name)
		}
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// Delete removes a host. Cascades remove agents, connections and operations.
func (r *HostRepo) Delete(ctx context.Context, id string) error {
	res, err := r.db.ExecContext(ctx, `DELETE FROM hosts WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func isUniqueConstraint(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "constraint failed")
}
