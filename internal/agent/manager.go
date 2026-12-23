// Package agent deploys, starts, stops and health-checks the remote_tool
// agent over an established SSH connection.
package agent

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"ssh-remote-mcp/internal/remote"
	"ssh-remote-mcp/internal/ssh"
	"ssh-remote-mcp/pkg/protocol"
)

// Config configures the agent deployment manager.
type Config struct {
	BinariesDir    string
	TokensDir      string
	CommandTimeout time.Duration
	StartTimeout   time.Duration
	StopTimeout    time.Duration
	HealthTimeout  time.Duration
	DefaultPort    int
}

// Result is the observed state of the remote agent.
type Result struct {
	Status       string               `json:"status"`
	Version      string               `json:"version,omitempty"`
	InstallPath  string               `json:"install_path,omitempty"`
	LocalPort    int                  `json:"local_port,omitempty"`
	PID          int                  `json:"pid,omitempty"`
	Healthy      bool                 `json:"healthy"`
	Installed    bool                 `json:"installed"`
	Upgraded     bool                 `json:"upgraded,omitempty"`
	RolledBack   bool                 `json:"rolled_back,omitempty"`
	TokenWritten bool                 `json:"-"`
	LastHealthAt *time.Time           `json:"last_health_at,omitempty"`
	Health       *protocol.HealthData `json:"-"`
}

// Manager handles the remote_tool lifecycle on hosts.
type Manager struct {
	cfg    Config
	client *remote.Client
	log    zerolog.Logger
}

// NewManager creates an agent deployment manager.
func NewManager(cfg Config, logger zerolog.Logger) *Manager {
	if cfg.CommandTimeout <= 0 {
		cfg.CommandTimeout = 20 * time.Second
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = 15 * time.Second
	}
	if cfg.StopTimeout <= 0 {
		cfg.StopTimeout = 5 * time.Second
	}
	if cfg.HealthTimeout <= 0 {
		cfg.HealthTimeout = 3 * time.Second
	}
	if cfg.DefaultPort <= 0 {
		cfg.DefaultPort = protocol.DefaultAgentPort
	}
	return &Manager{
		cfg:    cfg,
		client: remote.NewClient(32 << 20),
		log:    logger,
	}
}

// RemoveLocalState deletes locally stored token material for a removed host.
func (m *Manager) RemoveLocalState(hostID string) {
	store := &tokenStore{dir: m.cfg.TokensDir}
	store.remove(hostID)
}

// Ensure makes sure remote_tool is installed, running, reachable through the
// tunnel and healthy. It uploads a new binary only when the installed binary
// is missing or its SHA256 differs from the local build.
func (m *Manager) Ensure(ctx context.Context, conn *ssh.Connection, hostID string, port int) (*Result, error) {
	return m.ensure(ctx, conn, hostID, port, false)
}

// Install forces installation of the local remote_tool binary and restarts the
// agent. The previous binary is kept for rollback.
func (m *Manager) Install(ctx context.Context, conn *ssh.Connection, hostID string, port int) (*Result, error) {
	return m.ensure(ctx, conn, hostID, port, true)
}

func (m *Manager) ensure(ctx context.Context, conn *ssh.Connection, hostID string, port int, forceInstall bool) (*Result, error) {
	if port <= 0 {
		port = m.cfg.DefaultPort
	}
	l, err := m.resolveLayout(ctx, conn)
	if err != nil {
		return nil, err
	}
	if err := m.ensureDirs(ctx, conn, l); err != nil {
		return nil, err
	}
	goos, goarch, err := ProbePlatform(ctx, conn, m.cfg.CommandTimeout)
	if err != nil {
		return nil, err
	}
	localPath, err := m.ResolveBinary(goos, goarch)
	if err != nil {
		return nil, err
	}
	localSHA, err := fileSHA256(localPath)
	if err != nil {
		return nil, fmt.Errorf("hash local binary: %w", err)
	}

	token, tokenNeedsWrite, err := m.ensureToken(ctx, conn, l, hostID)
	if err != nil {
		return nil, err
	}
	if tokenNeedsWrite {
		if err := m.writeToken(ctx, conn, l, token); err != nil {
			return nil, err
		}
	}

	remoteExists, err := ssh.SFTPExists(ctx, conn.Client, l.Bin)
	if err != nil {
		return nil, fmt.Errorf("check remote binary: %w", err)
	}
	remoteSHA := ""
	if remoteExists {
		remoteSHA, err = ssh.SFTPRemoteSHA256(ctx, conn.Client, l.Bin)
		if err != nil {
			remoteSHA = ""
		}
	}
	needInstall := forceInstall || !remoteExists || remoteSHA != localSHA

	wantConfig, err := renderRemoteConfig(l, port)
	if err != nil {
		return nil, err
	}
	currentConfig, cfgErr := ssh.SFTPReadFile(ctx, conn.Client, l.Config)
	needConfig := cfgErr != nil || !bytes.Equal(currentConfig, wantConfig)

	tunnel, err := conn.EnsureTunnel(fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, fmt.Errorf("open ssh tunnel: %w", err)
	}
	baseURL := remote.AgentBaseURL(tunnel.LocalPort())
	curHealth, _ := m.checkHealth(ctx, baseURL, token)
	pid, _ := m.runningPID(ctx, conn, l)

	if curHealth != nil && !needInstall && !needConfig && curHealth.Version == protocol.Version {
		// Already healthy and up to date.
		if pid == 0 {
			pid = curHealth.PID
		}
		now := time.Now().UTC()
		return &Result{
			Status: "running", Version: curHealth.Version, InstallPath: l.Bin,
			LocalPort: tunnel.LocalPort(), PID: pid, Healthy: true, Installed: true,
			LastHealthAt: &now, Health: curHealth,
		}, nil
	}

	backedUp := false
	upgraded := false
	if needInstall {
		backedUp, err = m.installBinary(ctx, conn, l, localPath)
		if err != nil {
			return nil, err
		}
		upgraded = remoteExists
	}
	if needConfig {
		if err := m.writeConfig(ctx, conn, l, port); err != nil {
			if backedUp {
				_ = m.rollbackBinary(ctx, conn, l)
			}
			return nil, err
		}
	}

	needRestart := needInstall || needConfig || tokenNeedsWrite || curHealth == nil || curHealth.Version != protocol.Version
	if curHealth != nil && needRestart {
		if err := m.stopProcess(ctx, conn, l); err != nil {
			if backedUp {
				_ = m.rollbackBinary(ctx, conn, l)
			}
			return nil, fmt.Errorf("stop existing agent before restart: %w", err)
		}
	}
	if curHealth == nil {
		// An unhealthy or token-mismatched process may still be running.
		if pid, _ := m.runningPID(ctx, conn, l); pid > 0 {
			if err := m.stopProcess(ctx, conn, l); err != nil {
				if backedUp {
					_ = m.rollbackBinary(ctx, conn, l)
				}
				return nil, fmt.Errorf("stop unhealthy agent: %w", err)
			}
		}
	}

	rollback := func(cause error) (*Result, error) {
		if !backedUp {
			return nil, cause
		}
		if rbErr := m.tryRollback(ctx, conn, l, baseURL, token); rbErr != nil {
			return nil, fmt.Errorf("agent upgrade failed: %v; rollback failed: %v", cause, rbErr)
		}
		m.log.Warn().Err(cause).Str("host_id", hostID).Msg("agent upgrade failed; rolled back to previous binary")
		return &Result{
			Status: "error", InstallPath: l.Bin, LocalPort: tunnel.LocalPort(),
			Healthy: false, Installed: true, Upgraded: upgraded, RolledBack: true,
		}, fmt.Errorf("agent upgrade failed: %v (rolled back to previous binary)", cause)
	}

	if curHealth == nil || needRestart {
		if err := m.startAndWait(ctx, conn, l, baseURL, token); err != nil {
			return rollback(err)
		}
	}

	h, err := m.checkHealth(ctx, baseURL, token)
	if err != nil {
		return rollback(fmt.Errorf("health check failed: %w", err))
	}
	now := time.Now().UTC()
	pid, _ = m.runningPID(ctx, conn, l)
	if pid == 0 {
		pid = h.PID
	}
	return &Result{
		Status: "running", Version: h.Version, InstallPath: l.Bin,
		LocalPort: tunnel.LocalPort(), PID: pid, Healthy: true, Installed: true,
		Upgraded: upgraded, TokenWritten: tokenNeedsWrite, LastHealthAt: &now, Health: h,
	}, nil
}

func (m *Manager) tryRollback(ctx context.Context, conn *ssh.Connection, l *layout, baseURL, token string) error {
	_ = m.stopProcess(ctx, conn, l)
	if err := m.rollbackBinary(ctx, conn, l); err != nil {
		return err
	}
	if err := m.startAndWait(ctx, conn, l, baseURL, token); err != nil {
		return err
	}
	if _, err := m.checkHealth(ctx, baseURL, token); err != nil {
		return err
	}
	return nil
}

// Start starts an installed agent if it is not already healthy. It does not
// install or upgrade the binary.
func (m *Manager) Start(ctx context.Context, conn *ssh.Connection, hostID string, port int) (*Result, error) {
	if port <= 0 {
		port = m.cfg.DefaultPort
	}
	l, err := m.resolveLayout(ctx, conn)
	if err != nil {
		return nil, err
	}
	exists, err := ssh.SFTPExists(ctx, conn.Client, l.Bin)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("remote_tool is not installed on host (install_path=%s)", l.Bin)
	}
	token, needsWrite, err := m.ensureToken(ctx, conn, l, hostID)
	if err != nil {
		return nil, err
	}
	if needsWrite {
		if err := m.writeToken(ctx, conn, l, token); err != nil {
			return nil, err
		}
	}
	tunnel, err := conn.EnsureTunnel(fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, fmt.Errorf("open ssh tunnel: %w", err)
	}
	baseURL := remote.AgentBaseURL(tunnel.LocalPort())
	if h, err := m.checkHealth(ctx, baseURL, token); err == nil && !needsWrite {
		pid, _ := m.runningPID(ctx, conn, l)
		if pid == 0 {
			pid = h.PID
		}
		now := time.Now().UTC()
		return &Result{Status: "running", Version: h.Version, InstallPath: l.Bin, LocalPort: tunnel.LocalPort(), PID: pid, Healthy: true, Installed: true, LastHealthAt: &now, Health: h}, nil
	}
	if pid, _ := m.runningPID(ctx, conn, l); pid > 0 {
		if err := m.stopProcess(ctx, conn, l); err != nil {
			return nil, err
		}
	}
	if err := m.startAndWait(ctx, conn, l, baseURL, token); err != nil {
		return nil, err
	}
	h, err := m.checkHealth(ctx, baseURL, token)
	if err != nil {
		return nil, fmt.Errorf("health check after start failed: %w", err)
	}
	now := time.Now().UTC()
	pid, _ := m.runningPID(ctx, conn, l)
	if pid == 0 {
		pid = h.PID
	}
	return &Result{Status: "running", Version: h.Version, InstallPath: l.Bin, LocalPort: tunnel.LocalPort(), PID: pid, Healthy: true, Installed: true, LastHealthAt: &now, Health: h}, nil
}

// Stop terminates the agent process. It is idempotent.
func (m *Manager) Stop(ctx context.Context, conn *ssh.Connection, hostID string) (*Result, error) {
	l, err := m.resolveLayout(ctx, conn)
	if err != nil {
		return nil, err
	}
	exists, _ := ssh.SFTPExists(ctx, conn.Client, l.Bin)
	if err := m.stopProcess(ctx, conn, l); err != nil {
		return nil, err
	}
	status := "stopped"
	if !exists {
		status = "not_installed"
	}
	return &Result{Status: status, InstallPath: l.Bin, Installed: exists, Healthy: false}, nil
}

// Status inspects the remote agent without installing or starting it.
func (m *Manager) Status(ctx context.Context, conn *ssh.Connection, hostID string, port int) (*Result, error) {
	if port <= 0 {
		port = m.cfg.DefaultPort
	}
	l, err := m.resolveLayout(ctx, conn)
	if err != nil {
		return nil, err
	}
	exists, err := ssh.SFTPExists(ctx, conn.Client, l.Bin)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &Result{Status: "not_installed", InstallPath: l.Bin, Installed: false, Healthy: false}, nil
	}
	version, _ := m.remoteBinaryVersion(ctx, conn, l)
	res := &Result{Status: "installed", Version: version, InstallPath: l.Bin, Installed: true}

	store := &tokenStore{dir: m.cfg.TokensDir}
	token, ok := store.read(hostID)
	if !ok {
		if raw, err := ssh.SFTPReadFile(ctx, conn.Client, l.Token); err == nil {
			token = strings.TrimSpace(string(raw))
			if token != "" {
				_ = store.write(hostID, token)
			}
		}
	}
	pid, _ := m.runningPID(ctx, conn, l)
	res.PID = pid
	if token == "" {
		if pid > 0 {
			res.Status = "unhealthy"
		}
		return res, nil
	}
	tunnel, err := conn.EnsureTunnel(fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		res.Status = "error"
		return res, nil
	}
	res.LocalPort = tunnel.LocalPort()
	h, err := m.checkHealth(ctx, remote.AgentBaseURL(tunnel.LocalPort()), token)
	if err == nil {
		now := time.Now().UTC()
		res.Status = "running"
		res.Healthy = true
		res.Version = h.Version
		res.LastHealthAt = &now
		res.Health = h
		if res.PID == 0 {
			res.PID = h.PID
		}
		return res, nil
	}
	if pid > 0 {
		res.Status = "unhealthy"
	}
	return res, nil
}
