package storage

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/migrations"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(t.TempDir() + "/test.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.Migrate(context.Background(), migrations.FS, ""))
	return db
}

func TestMigrateIdempotentAndPragmas(t *testing.T) {
	path := t.TempDir() + "/data.db"
	db, err := Open(path)
	require.NoError(t, err)
	defer db.Close()

	ctx := context.Background()
	require.NoError(t, db.Migrate(ctx, migrations.FS, ""))
	first, err := db.AppliedMigrations(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"001_init.sql", "002_task_index.sql"}, first)

	// Re-running must be a no-op.
	require.NoError(t, db.Migrate(ctx, migrations.FS, ""))
	second, err := db.AppliedMigrations(ctx)
	require.NoError(t, err)
	require.Equal(t, first, second)

	// A new connection to the same file must not re-apply migrations.
	db2, err := Open(path)
	require.NoError(t, err)
	defer db2.Close()
	require.NoError(t, db2.Migrate(ctx, migrations.FS, ""))
	again, err := db2.AppliedMigrations(ctx)
	require.NoError(t, err)
	require.Equal(t, first, again)

	var fk int
	require.NoError(t, db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk))
	require.Equal(t, 1, fk)
	var journal string
	require.NoError(t, db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journal))
	require.Equal(t, "wal", journal)
	var busy int
	require.NoError(t, db.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busy))
	require.GreaterOrEqual(t, busy, 5000)
}

func TestRemoteMigrations(t *testing.T) {
	db, err := Open(t.TempDir() + "/remote.db")
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, db.Migrate(ctx, migrations.FS, "remote"))
	require.NoError(t, db.Migrate(ctx, migrations.FS, "remote"))
	applied, err := db.AppliedMigrations(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"remote/001_tasks.sql", "remote/002_task_index.sql"}, applied)

	var name string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='tasks'`).Scan(&name))
	require.Equal(t, "tasks", name)
}

func TestHostRepoCRUDAndCascade(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	hosts := NewHostRepo(db)
	agents := NewAgentRepo(db)
	conns := NewConnectionRepo(db)
	ops := NewOperationRepo(db)

	h := &Host{Name: "web-1", Host: "10.0.0.1", Port: 2222, Username: "ops", AuthType: "password", AuthRef: "credential:abc", HostKeyFingerprint: "SHA256:abc", RemoteAgentPort: 18765, AutoConnect: true}
	require.NoError(t, hosts.Create(ctx, h))
	require.NotEmpty(t, h.ID)
	require.False(t, h.CreatedAt.IsZero())

	got, err := hosts.GetByID(ctx, h.ID)
	require.NoError(t, err)
	require.Equal(t, h.Name, got.Name)
	require.Equal(t, 2222, got.Port)
	require.True(t, got.AutoConnect)
	require.Equal(t, "SHA256:abc", got.HostKeyFingerprint)

	byName, err := hosts.GetByName(ctx, "web-1")
	require.NoError(t, err)
	require.Equal(t, h.ID, byName.ID)

	// Duplicate name conflicts.
	dup := &Host{Name: "web-1", Host: "10.0.0.2", Username: "ops", AuthType: "password"}
	err = hosts.Create(ctx, dup)
	require.ErrorIs(t, err, ErrConflict)

	// Second host and listing order.
	h2 := &Host{Name: "db-1", Host: "10.0.0.3", Username: "ops", AuthType: "agent"}
	require.NoError(t, hosts.Create(ctx, h2))
	require.Equal(t, 22, h2.Port)
	require.Equal(t, 18765, h2.RemoteAgentPort)
	list, err := hosts.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)

	// Update.
	h.Name = "web-1-renamed"
	h.Port = 2200
	h.AutoConnect = false
	h.HostKeyFingerprint = ""
	require.NoError(t, hosts.Update(ctx, h))
	got, err = hosts.GetByID(ctx, h.ID)
	require.NoError(t, err)
	require.Equal(t, "web-1-renamed", got.Name)
	require.Equal(t, 2200, got.Port)
	require.False(t, got.AutoConnect)
	require.Empty(t, got.HostKeyFingerprint)

	require.ErrorIs(t, hosts.Update(ctx, &Host{ID: "missing", Name: "x", Host: "h", Username: "u", AuthType: "password"}), ErrNotFound)

	// Agent observation.
	require.NoError(t, agents.Ensure(ctx, h.ID))
	require.NoError(t, agents.Ensure(ctx, h.ID))
	now := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, agents.RecordObservation(ctx, h.ID, "0.1.0", "running", "/root/.remote_tool/bin/remote_tool", &now))
	a, err := agents.GetByHostID(ctx, h.ID)
	require.NoError(t, err)
	require.Equal(t, "0.1.0", a.Version)
	require.Equal(t, "running", a.Status)
	require.Equal(t, "/root/.remote_tool/bin/remote_tool", a.InstallPath)
	require.NotNil(t, a.LastHealthAt)
	require.WithinDuration(t, now, *a.LastHealthAt, time.Second)

	// Connection history.
	started := time.Now().UTC().Add(-48 * time.Hour)
	connID, err := conns.Create(ctx, &Connection{HostID: h.ID, Status: "connected", LocalPort: 30000, ConnectedAt: &started})
	require.NoError(t, err)
	ended := time.Now().UTC()
	require.NoError(t, conns.UpdateStatus(ctx, connID, "disconnected", 30001, &ended, "lost"))
	clist, err := conns.ListByHostID(ctx, h.ID, 10)
	require.NoError(t, err)
	require.Len(t, clist, 1)
	require.Equal(t, "disconnected", clist[0].Status)
	require.Equal(t, 30001, clist[0].LocalPort)
	require.Equal(t, "lost", clist[0].Error)
	require.NotNil(t, clist[0].DisconnectedAt)

	// Operations.
	require.NoError(t, ops.Insert(ctx, &Operation{HostID: h.ID, ToolName: "remote_grep", RequestID: "req-1", Status: "success", DurationMs: 12}))
	olist, err := ops.ListByHostID(ctx, h.ID, 10)
	require.NoError(t, err)
	require.Len(t, olist, 1)
	require.Equal(t, "remote_grep", olist[0].ToolName)
	require.Equal(t, int64(12), olist[0].DurationMs)

	// Retention pruning.
	n, err := conns.DeleteOlderThan(ctx, time.Now().UTC().Add(-24*time.Hour))
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	n, err = ops.DeleteOlderThan(ctx, time.Now().UTC().Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	// Cascade delete.
	require.NoError(t, ops.Insert(ctx, &Operation{HostID: h.ID, ToolName: "remote_shell", Status: "success"}))
	require.NoError(t, hosts.Delete(ctx, h.ID))
	require.ErrorIs(t, func() error { _, err := hosts.GetByID(ctx, h.ID); return err }(), ErrNotFound)
	_, err = agents.GetByHostID(ctx, h.ID)
	require.ErrorIs(t, err, ErrNotFound)
	olist, err = ops.ListByHostID(ctx, h.ID, 10)
	require.NoError(t, err)
	require.Empty(t, olist)
	require.ErrorIs(t, hosts.Delete(ctx, h.ID), ErrNotFound)
}

func TestOperationLoggerDrains(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	hosts := NewHostRepo(db)
	h := &Host{Name: "logger-host", Host: "10.0.0.9", Username: "ops", AuthType: "agent"}
	require.NoError(t, hosts.Create(ctx, h))
	repo := NewOperationRepo(db)
	logger := NewOperationLogger(repo, 8)
	for i := 0; i < 5; i++ {
		require.True(t, logger.Log(Operation{HostID: h.ID, ToolName: "remote_shell", Status: "success"}))
	}
	logger.Close()
	list, err := repo.ListByHostID(ctx, h.ID, 10)
	require.NoError(t, err)
	require.Len(t, list, 5)
}
