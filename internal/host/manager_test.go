package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/internal/agent"
	"ssh-remote-mcp/internal/remote"
	"ssh-remote-mcp/internal/ssh"
	"ssh-remote-mcp/internal/storage"
	"ssh-remote-mcp/migrations"
	"ssh-remote-mcp/pkg/protocol"
)

type testEnv struct {
	mgr       *Manager
	hosts     *storage.HostRepo
	db        *storage.DB
	credDir   string
	tokensDir string
	dataDir   string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dataDir := t.TempDir()
	db, err := storage.Open(filepath.Join(dataDir, "data.db"))
	require.NoError(t, err)
	require.NoError(t, db.Migrate(context.Background(), migrations.FS, ""))
	t.Cleanup(func() { _ = db.Close() })
	hostRepo := storage.NewHostRepo(db)
	agentRepo := storage.NewAgentRepo(db)
	connRepo := storage.NewConnectionRepo(db)
	credDir := filepath.Join(dataDir, "credentials")
	tokensDir := filepath.Join(dataDir, "tokens")
	require.NoError(t, os.MkdirAll(credDir, 0o700))
	require.NoError(t, os.MkdirAll(tokensDir, 0o700))

	sshMgr := ssh.NewManager(ssh.Config{
		ConnectTimeout: time.Second, KeepaliveInterval: time.Hour, KeepaliveTimeout: time.Second,
		KeepaliveFailures: 1, CommandTimeout: time.Second, KnownHostsPath: filepath.Join(dataDir, "known_hosts"), CredentialsDir: credDir,
	}, func(ctx context.Context, hostID string) (*ssh.HostConfig, error) {
		h, err := hostRepo.GetByID(ctx, hostID)
		if err != nil {
			return nil, err
		}
		return &ssh.HostConfig{ID: h.ID, Host: h.Host, Port: h.Port, Username: h.Username, AuthType: h.AuthType, AuthRef: h.AuthRef, HostKeyFingerprint: h.HostKeyFingerprint}, nil
	}, zerolog.Nop())
	agentMgr := agent.NewManager(agent.Config{BinariesDir: filepath.Join(dataDir, "dist"), TokensDir: tokensDir, HealthTimeout: 100 * time.Millisecond}, zerolog.Nop())
	mgr := NewManager(Config{
		TokensDir: tokensDir, CredentialsDir: credDir, DefaultAgentPort: 18765,
		HealthTimeout: 100 * time.Millisecond, HealthEvery: time.Hour, ControlTimeout: time.Second,
	}, hostRepo, agentRepo, connRepo, sshMgr, agentMgr, remote.NewClient(1<<20), zerolog.Nop())
	t.Cleanup(mgr.Close)
	return &testEnv{mgr: mgr, hosts: hostRepo, db: db, credDir: credDir, tokensDir: tokensDir, dataDir: dataDir}
}

func TestAddHostPasswordStoredOutsideSQLite(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	h, err := env.mgr.AddHost(ctx, AddHostInput{
		Name: "web", Host: "10.1.2.3", Port: 2222, Username: "root",
		AuthType: "password", Password: "super-secret-password",
		HostKeyFingerprint: "SHA256:abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG",
		RemoteAgentPort:    18770, AutoConnect: true,
	})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(h.ID, "host-"))
	require.Equal(t, "password", h.AuthType)
	require.Equal(t, "credential:"+h.ID, h.AuthRef)
	require.Equal(t, 18770, h.RemoteAgentPort)
	require.True(t, h.AutoConnect)

	// Credential file has 0600 and holds the secret.
	credPath := filepath.Join(env.credDir, h.ID)
	info, err := os.Stat(credPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	secret, err := os.ReadFile(credPath)
	require.NoError(t, err)
	require.Equal(t, "super-secret-password", string(secret))

	// The password must not appear in any SQLite column of the host row.
	row := env.db.QueryRowContext(ctx, `SELECT id || '|' || name || '|' || host || '|' || username || '|' || auth_type || '|' || COALESCE(auth_ref,'') || '|' || COALESCE(host_key_fingerprint,'') FROM hosts WHERE id = ?`, h.ID)
	var joined string
	require.NoError(t, row.Scan(&joined))
	require.NotContains(t, joined, "super-secret-password")
	require.Contains(t, joined, "credential:"+h.ID)

	// Status starts disconnected and not READY.
	st, err := env.mgr.GetStatus(ctx, h.ID)
	require.NoError(t, err)
	require.Equal(t, SSHDisconnected, st.SSHStatus)
	require.Equal(t, AgentUnknown, st.AgentStatus)
	require.False(t, st.Ready)
	require.Equal(t, "web", st.Name)

	// Agent row exists after add.
	_, err = storage.NewAgentRepo(env.db).GetByHostID(ctx, h.ID)
	require.NoError(t, err)

	// EnsureReady rejects a host that is not READY with a typed error.
	_, err = env.mgr.EnsureReady(ctx, h.ID)
	var nr *NotReadyError
	require.ErrorAs(t, err, &nr)
	require.Equal(t, h.ID, nr.HostID)
	require.Contains(t, err.Error(), "not READY")
}

func TestAddHostValidation(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	keyFile := filepath.Join(t.TempDir(), "id_ed25519")
	require.NoError(t, os.WriteFile(keyFile, []byte("dummy"), 0o600))

	cases := []struct {
		name string
		in   AddHostInput
	}{
		{"missing name", AddHostInput{Host: "h", Username: "u", Password: "p"}},
		{"missing host", AddHostInput{Name: "n", Username: "u", Password: "p"}},
		{"host with slash", AddHostInput{Name: "n", Host: "a/b", Username: "u", Password: "p"}},
		{"missing username", AddHostInput{Name: "n", Host: "h", Password: "p"}},
		{"bad port", AddHostInput{Name: "n", Host: "h", Username: "u", Password: "p", Port: 70000}},
		{"bad agent port", AddHostInput{Name: "n", Host: "h", Username: "u", Password: "p", RemoteAgentPort: 70000}},
		{"no credentials", AddHostInput{Name: "n", Host: "h", Username: "u"}},
		{"multiple secrets", AddHostInput{Name: "n", Host: "h", Username: "u", Password: "p", PasswordEnv: "ENV"}},
		{"password with wrong auth type", AddHostInput{Name: "n", Host: "h", Username: "u", AuthType: "key", Password: "p"}},
		{"bad auth_ref prefix", AddHostInput{Name: "n", Host: "h", Username: "u", AuthType: "password", AuthRef: "raw"}},
		{"auth_ref without type", AddHostInput{Name: "n", Host: "h", Username: "u", AuthRef: "env:FOO"}},
		{"bad env name", AddHostInput{Name: "n", Host: "h", Username: "u", PasswordEnv: "1BAD"}},
		{"missing key file", AddHostInput{Name: "n", Host: "h", Username: "u", PrivateKeyPath: "/no/such/key"}},
		{"relative key path", AddHostInput{Name: "n", Host: "h", Username: "u", PrivateKeyPath: "key.pem"}},
		{"bad fingerprint", AddHostInput{Name: "n", Host: "h", Username: "u", Password: "p", HostKeyFingerprint: "not a fingerprint!"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := env.mgr.AddHost(ctx, tc.in)
			require.Error(t, err)
			require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err), "error: %v", err)
		})
	}

	// Valid key path, agent auth, password_env and explicit auth_ref forms.
	hKey, err := env.mgr.AddHost(ctx, AddHostInput{Name: "key-host", Host: "h1", Username: "u", PrivateKeyPath: keyFile})
	require.NoError(t, err)
	require.Equal(t, "key", hKey.AuthType)
	require.Equal(t, "file:"+keyFile, hKey.AuthRef)

	hAgent, err := env.mgr.AddHost(ctx, AddHostInput{Name: "agent-host", Host: "h2", Username: "u", AuthType: "agent"})
	require.NoError(t, err)
	require.Equal(t, "agent", hAgent.AuthType)
	require.Empty(t, hAgent.AuthRef)

	hEnv, err := env.mgr.AddHost(ctx, AddHostInput{Name: "env-host", Host: "h3", Username: "u", PasswordEnv: "MY_SSH_PASSWORD"})
	require.NoError(t, err)
	require.Equal(t, "env:MY_SSH_PASSWORD", hEnv.AuthRef)

	hRef, err := env.mgr.AddHost(ctx, AddHostInput{Name: "ref-host", Host: "h4", Username: "u", AuthType: "password", AuthRef: "env:OTHER_PASSWORD"})
	require.NoError(t, err)
	require.Equal(t, "env:OTHER_PASSWORD", hRef.AuthRef)

	// Duplicate name conflicts.
	_, err = env.mgr.AddHost(ctx, AddHostInput{Name: "key-host", Host: "h9", Username: "u", Password: "p"})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
	require.Contains(t, err.Error(), "already exists")

	// Failed add must not leave a credential file behind.
	entries, err := os.ReadDir(env.credDir)
	require.NoError(t, err)
	for _, e := range entries {
		require.False(t, strings.Contains(e.Name(), "credential"), "unexpected credential file %s", e.Name())
	}

	// credential:<id> references are validated at add time.
	_, err = env.mgr.AddHost(ctx, AddHostInput{Name: "missing-cred", Host: "h5", Username: "u", AuthType: "password", AuthRef: "credential:missing"})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
	require.Contains(t, err.Error(), "not found")
	_, err = env.mgr.AddHost(ctx, AddHostInput{Name: "bad-id", Host: "h5", Username: "u", AuthType: "password", AuthRef: "credential:../escape"})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	credPath := filepath.Join(env.credDir, "preexisting")
	require.NoError(t, os.WriteFile(credPath, []byte("secret"), 0o644))
	_, err = env.mgr.AddHost(ctx, AddHostInput{Name: "insecure-cred", Host: "h5", Username: "u", AuthType: "password", AuthRef: "credential:preexisting"})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
	require.Contains(t, err.Error(), "insecure permissions")

	require.NoError(t, os.Chmod(credPath, 0o600))
	hCred, err := env.mgr.AddHost(ctx, AddHostInput{Name: "cred-host", Host: "h5", Username: "u", AuthType: "password", AuthRef: "credential:preexisting"})
	require.NoError(t, err)
	require.Equal(t, "credential:preexisting", hCred.AuthRef)
	require.Equal(t, "password", hCred.AuthType)
}

func TestListUpdateAndRemoveHost(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	h1, err := env.mgr.AddHost(ctx, AddHostInput{Name: "h1", Host: "10.0.0.1", Username: "root", Password: "pw1"})
	require.NoError(t, err)
	h2, err := env.mgr.AddHost(ctx, AddHostInput{Name: "h2", Host: "10.0.0.2", Username: "root", Password: "pw2", AutoConnect: true})
	require.NoError(t, err)

	list, err := env.mgr.ListHosts(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	for _, st := range list {
		require.False(t, st.Ready)
	}

	// Update name, port, fingerprint and password.
	fp := "SHA256:newfingerprint"
	auto := false
	updated, err := env.mgr.UpdateHost(ctx, h1.ID, UpdateHostInput{Name: "h1-renamed", Port: 2200, HostKeyFingerprint: &fp, AutoConnect: &auto})
	require.NoError(t, err)
	require.Equal(t, "h1-renamed", updated.Name)
	require.Equal(t, 2200, updated.Port)
	require.Equal(t, fp, updated.HostKeyFingerprint)
	require.Equal(t, "credential:"+h1.ID, updated.AuthRef, "credential must be preserved when not supplied")

	// Replace password: credential file content changes.
	_, err = env.mgr.UpdateHost(ctx, h1.ID, UpdateHostInput{Password: "new-pw"})
	require.NoError(t, err)
	secret, _ := os.ReadFile(filepath.Join(env.credDir, h1.ID))
	require.Equal(t, "new-pw", string(secret))

	// Switch to env credential: old credential file is removed.
	_, err = env.mgr.UpdateHost(ctx, h1.ID, UpdateHostInput{PasswordEnv: "NEW_ENV_PW"})
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(env.credDir, h1.ID))
	require.True(t, os.IsNotExist(err))

	// Duplicate rename conflicts.
	_, err = env.mgr.UpdateHost(ctx, h1.ID, UpdateHostInput{Name: "h2"})
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	// Missing host errors wrap storage.ErrNotFound.
	_, err = env.mgr.UpdateHost(ctx, "host-missing", UpdateHostInput{Name: "x"})
	require.True(t, errors.Is(err, storage.ErrNotFound))
	_, err = env.mgr.GetStatus(ctx, "host-missing")
	require.True(t, errors.Is(err, storage.ErrNotFound))

	// RemoveHost deletes credential and token files and the DB row.
	require.NoError(t, os.WriteFile(filepath.Join(env.tokensDir, h1.ID), []byte("token\n"), 0o600))
	require.NoError(t, env.mgr.RemoveHost(ctx, h1.ID))
	_, err = env.mgr.GetHost(ctx, h1.ID)
	require.True(t, errors.Is(err, storage.ErrNotFound))
	_, err = os.Stat(filepath.Join(env.tokensDir, h1.ID))
	require.True(t, os.IsNotExist(err))

	// Removing h2 deletes its credential file as well.
	require.NoError(t, env.mgr.RemoveHost(ctx, h2.ID))
	_, err = os.Stat(filepath.Join(env.credDir, h2.ID))
	require.True(t, os.IsNotExist(err))
	require.Error(t, env.mgr.RemoveHost(ctx, h2.ID))

	remaining, err := env.mgr.ListHosts(ctx)
	require.NoError(t, err)
	require.Empty(t, remaining)
}

func TestDeriveReady(t *testing.T) {
	require.True(t, DeriveReady(true, true, true, true))
	require.False(t, DeriveReady(false, true, true, true))
	require.False(t, DeriveReady(true, false, true, true))
	require.False(t, DeriveReady(true, true, false, true))
	require.False(t, DeriveReady(true, true, true, false))
	require.False(t, DeriveReady(false, false, false, false))
}

func TestNotReadyAfterDisconnectAndAgentStatusDisconnected(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	h, err := env.mgr.AddHost(ctx, AddHostInput{Name: "h", Host: "10.0.0.1", Username: "root", Password: "pw"})
	require.NoError(t, err)
	// Disconnect on an already-disconnected host is a no-op returning status.
	st, err := env.mgr.Disconnect(ctx, h.ID)
	require.NoError(t, err)
	require.Equal(t, SSHDisconnected, st.SSHStatus)
	require.False(t, st.Ready)

	// AgentStatus while disconnected returns the persisted observation.
	require.NoError(t, storage.NewAgentRepo(env.db).RecordObservation(ctx, h.ID, "0.1.0", AgentRunning, "/root/.remote_tool/bin/remote_tool", nil))
	st, err = env.mgr.AgentStatus(ctx, h.ID)
	require.NoError(t, err)
	require.Equal(t, AgentRunning, st.AgentStatus)
	require.Equal(t, "0.1.0", st.AgentVersion)
	require.False(t, st.Ready)

	// StartAgent/StopAgent require an SSH connection.
	_, err = env.mgr.StopAgent(ctx, h.ID)
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
}
