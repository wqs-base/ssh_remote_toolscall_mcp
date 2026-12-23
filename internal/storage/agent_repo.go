package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

// Agent is the persisted record of the last observed remote agent state.
type Agent struct {
	ID           string     `json:"id"`
	HostID       string     `json:"host_id"`
	Version      string     `json:"version,omitempty"`
	Status       string     `json:"status"`
	InstallPath  string     `json:"install_path,omitempty"`
	LastHealthAt *time.Time `json:"last_health_at,omitempty"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// AgentRepo persists agent observations.
type AgentRepo struct {
	db *DB
}

func NewAgentRepo(db *DB) *AgentRepo { return &AgentRepo{db: db} }

// Ensure creates an agent row for hostID if it does not exist yet.
func (r *AgentRepo) Ensure(ctx context.Context, hostID string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := r.db.ExecContext(ctx, `INSERT OR IGNORE INTO agents
		(id, host_id, version, status, install_path, last_health_at, updated_at)
		VALUES (?, ?, '', 'unknown', '', NULL, ?)`, "agent-"+uuid.NewString(), hostID, now)
	return err
}

// GetByHostID returns the agent row for hostID or ErrNotFound.
func (r *AgentRepo) GetByHostID(ctx context.Context, hostID string) (*Agent, error) {
	row := r.db.QueryRowContext(ctx, `SELECT id, host_id, COALESCE(version, ''), status,
		COALESCE(install_path, ''), last_health_at, updated_at FROM agents WHERE host_id = ?`, hostID)
	var a Agent
	var lastHealth sql.NullString
	var updated string
	if err := row.Scan(&a.ID, &a.HostID, &a.Version, &a.Status, &a.InstallPath, &lastHealth, &updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if lastHealth.Valid && lastHealth.String != "" {
		if t := parseTimeString(lastHealth.String); !t.IsZero() {
			a.LastHealthAt = &t
		}
	}
	a.UpdatedAt = parseTimeString(updated)
	return &a, nil
}

// RecordObservation updates the last observed state of a host's agent.
func (r *AgentRepo) RecordObservation(ctx context.Context, hostID, version, status, installPath string, healthAt *time.Time) error {
	if err := r.Ensure(ctx, hostID); err != nil {
		return err
	}
	var health any
	if healthAt != nil && !healthAt.IsZero() {
		health = healthAt.UTC().Format(time.RFC3339)
	}
	_, err := r.db.ExecContext(ctx, `UPDATE agents SET
		version = CASE WHEN ? <> '' THEN ? ELSE version END,
		status = ?,
		install_path = CASE WHEN ? <> '' THEN ? ELSE install_path END,
		last_health_at = COALESCE(?, last_health_at),
		updated_at = ?
		WHERE host_id = ?`,
		version, version, status, installPath, installPath, health, time.Now().UTC().Format(time.RFC3339), hostID)
	return err
}
