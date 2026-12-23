package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"ssh-remote-mcp/internal/agent"
	"ssh-remote-mcp/internal/remote"
	"ssh-remote-mcp/internal/ssh"
	"ssh-remote-mcp/internal/storage"
	"ssh-remote-mcp/pkg/protocol"
)

// Config configures the host manager.
type Config struct {
	TokensDir        string
	CredentialsDir   string
	DefaultAgentPort int
	HealthTimeout    time.Duration
	HealthEvery      time.Duration
	ControlTimeout   time.Duration
}

// AddHostInput is the input for creating a host.
type AddHostInput struct {
	Name               string `json:"name"`
	Host               string `json:"host"`
	Port               int    `json:"port"`
	Username           string `json:"username"`
	AuthType           string `json:"auth_type"`
	AuthRef            string `json:"auth_ref"`
	Password           string `json:"password"`
	PasswordEnv        string `json:"password_env"`
	PrivateKeyPath     string `json:"private_key_path"`
	HostKeyFingerprint string `json:"host_key_fingerprint"`
	RemoteAgentPort    int    `json:"remote_agent_port"`
	AutoConnect        bool   `json:"auto_connect"`
}

// UpdateHostInput is the input for updating a host. Empty strings and zero
// values leave the corresponding field unchanged, except HostKeyFingerprint
// which is replaced when non-nil.
type UpdateHostInput struct {
	Name               string  `json:"name"`
	Host               string  `json:"host"`
	Port               int     `json:"port"`
	Username           string  `json:"username"`
	AuthType           string  `json:"auth_type"`
	AuthRef            string  `json:"auth_ref"`
	Password           string  `json:"password"`
	PasswordEnv        string  `json:"password_env"`
	PrivateKeyPath     string  `json:"private_key_path"`
	HostKeyFingerprint *string `json:"host_key_fingerprint"`
	RemoteAgentPort    int     `json:"remote_agent_port"`
	AutoConnect        *bool   `json:"auto_connect"`
}

// Target is the resolved connection target for a READY host.
type Target struct {
	HostID    string
	BaseURL   string
	Token     string
	LocalPort int
}

// NotReadyError is returned when a remote operation targets a host that is not
// READY.
type NotReadyError struct {
	HostID string
	Status Status
}

func (e *NotReadyError) Error() string {
	return fmt.Sprintf("host %s is not READY (ssh_status=%s, agent_status=%s, tunnel_ready=%v, health_check_passed=%v); call ssh_connect first",
		e.HostID, e.Status.SSHStatus, e.Status.AgentStatus, e.Status.TunnelReady, e.Status.HealthCheckPassed)
}

type connectCall struct {
	done   chan struct{}
	status *Status
	err    error
}

// Manager coordinates host configuration, SSH connections, agent deployment
// and runtime state.
type Manager struct {
	cfg       Config
	hosts     *storage.HostRepo
	agents    *storage.AgentRepo
	conns     *storage.ConnectionRepo
	ssh       *ssh.Manager
	agent     *agent.Manager
	remote    *remote.Client
	log       zerolog.Logger
	mu        sync.Mutex
	states    map[string]RuntimeState
	connCalls map[string]*connectCall
	connRecs  map[string]string
	stopCh    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewManager creates the host manager and starts the background health loop.
func NewManager(cfg Config, hosts *storage.HostRepo, agents *storage.AgentRepo, conns *storage.ConnectionRepo,
	sshMgr *ssh.Manager, agentMgr *agent.Manager, remoteClient *remote.Client, logger zerolog.Logger) *Manager {
	if cfg.HealthTimeout <= 0 {
		cfg.HealthTimeout = 3 * time.Second
	}
	if cfg.HealthEvery <= 0 {
		cfg.HealthEvery = 30 * time.Second
	}
	if cfg.ControlTimeout <= 0 {
		cfg.ControlTimeout = 20 * time.Second
	}
	if cfg.DefaultAgentPort <= 0 {
		cfg.DefaultAgentPort = protocol.DefaultAgentPort
	}
	m := &Manager{
		cfg:       cfg,
		hosts:     hosts,
		agents:    agents,
		conns:     conns,
		ssh:       sshMgr,
		agent:     agentMgr,
		remote:    remoteClient,
		log:       logger,
		states:    make(map[string]RuntimeState),
		connCalls: make(map[string]*connectCall),
		connRecs:  make(map[string]string),
		stopCh:    make(chan struct{}),
	}
	sshMgr.SetOnDisconnect(m.handleSSHLost)
	m.initStates()
	m.wg.Add(1)
	go m.healthLoop()
	return m
}

// Close stops background health checking.
func (m *Manager) Close() {
	m.closeOnce.Do(func() { close(m.stopCh) })
	m.wg.Wait()
}

// Remote returns the shared remote agent HTTP client.
func (m *Manager) Remote() *remote.Client { return m.remote }

// AgentManager returns the agent deployment manager.
func (m *Manager) AgentManager() *agent.Manager { return m.agent }

func (m *Manager) initStates() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hosts, err := m.hosts.List(ctx)
	if err != nil {
		m.log.Warn().Err(err).Msg("load hosts for runtime state failed")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, h := range hosts {
		st := newRuntimeState(h.ID)
		if a, err := m.agents.GetByHostID(ctx, h.ID); err == nil {
			st.AgentVersion = a.Version
			st.InstallPath = a.InstallPath
			st.LastHealthAt = a.LastHealthAt
		}
		m.states[h.ID] = st
	}
}

// ---------------------------------------------------------------------------
// CRUD

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (m *Manager) AddHost(ctx context.Context, in AddHostInput) (*Host, error) {
	id := "host-" + uuid.NewString()
	h, credWritten, err := m.buildHost(ctx, id, in, nil)
	if err != nil {
		return nil, err
	}
	if err := m.hosts.Create(ctx, h); err != nil {
		if credWritten {
			m.removeCredential(id)
		}
		if errors.Is(err, storage.ErrConflict) {
			return nil, protocol.NewAPIError(protocol.CodeInvalidArgument, err.Error())
		}
		return nil, fmt.Errorf("create host: %w", err)
	}
	if err := m.agents.Ensure(ctx, h.ID); err != nil {
		m.log.Warn().Err(err).Str("host_id", h.ID).Msg("create agent record failed")
	}
	m.mu.Lock()
	m.states[h.ID] = newRuntimeState(h.ID)
	m.mu.Unlock()
	return h, nil
}

// buildHost validates input and resolves credentials. It returns whether a
// credential file was written.
func (m *Manager) buildHost(ctx context.Context, id string, in AddHostInput, existing *Host) (*Host, bool, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, false, protocol.NewAPIError(protocol.CodeInvalidArgument, "name is required")
	}
	hostAddr := strings.TrimSpace(in.Host)
	if hostAddr == "" {
		return nil, false, protocol.NewAPIError(protocol.CodeInvalidArgument, "host is required")
	}
	if strings.ContainsAny(hostAddr, " \t\r\n/") {
		return nil, false, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid host %q", in.Host)
	}
	username := strings.TrimSpace(in.Username)
	if username == "" {
		return nil, false, protocol.NewAPIError(protocol.CodeInvalidArgument, "username is required")
	}
	port := in.Port
	if port == 0 {
		port = 22
	}
	if port < 1 || port > 65535 {
		return nil, false, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "port out of range: %d", port)
	}
	agentPort := in.RemoteAgentPort
	if agentPort == 0 {
		agentPort = m.cfg.DefaultAgentPort
	}
	if agentPort < 1 || agentPort > 65535 {
		return nil, false, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "remote_agent_port out of range: %d", agentPort)
	}
	fp := strings.TrimSpace(in.HostKeyFingerprint)
	if fp != "" && !validFingerprint(fp) {
		return nil, false, protocol.NewAPIError(protocol.CodeInvalidArgument, "host_key_fingerprint must be a SHA256 fingerprint (SHA256:<base64>)")
	}

	authType := ""
	authRef := ""
	if existing != nil {
		authType = existing.AuthType
		authRef = existing.AuthRef
	}
	credWritten := false
	newCredProvided := in.Password != "" || in.PasswordEnv != "" || in.PrivateKeyPath != "" || in.AuthRef != "" || in.AuthType != ""
	if existing == nil || newCredProvided {
		sources := 0
		for _, s := range []string{in.Password, in.PasswordEnv, in.PrivateKeyPath, in.AuthRef} {
			if s != "" {
				sources++
			}
		}
		if sources > 1 {
			return nil, false, protocol.NewAPIError(protocol.CodeInvalidArgument, "provide only one of password, password_env, private_key_path or auth_ref")
		}
		declared := strings.ToLower(strings.TrimSpace(in.AuthType))
		switch {
		case in.Password != "":
			if declared != "" && declared != "password" {
				return nil, false, protocol.NewAPIError(protocol.CodeInvalidArgument, "password can only be used with auth_type=password")
			}
			if err := m.writeCredential(id, in.Password); err != nil {
				return nil, false, fmt.Errorf("store password credential: %w", err)
			}
			authType = "password"
			authRef = "credential:" + id
			credWritten = true
		case in.PasswordEnv != "":
			if declared != "" && declared != "password" {
				return nil, false, protocol.NewAPIError(protocol.CodeInvalidArgument, "password_env can only be used with auth_type=password")
			}
			if !envNamePattern.MatchString(in.PasswordEnv) {
				return nil, false, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid password_env name %q", in.PasswordEnv)
			}
			authType = "password"
			authRef = "env:" + in.PasswordEnv
		case in.PrivateKeyPath != "":
			if declared != "" && declared != "key" {
				return nil, false, protocol.NewAPIError(protocol.CodeInvalidArgument, "private_key_path can only be used with auth_type=key")
			}
			keyPath, err := expandUserPath(in.PrivateKeyPath)
			if err != nil {
				return nil, false, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid private_key_path: %v", err)
			}
			if !filepath.IsAbs(keyPath) {
				return nil, false, protocol.NewAPIError(protocol.CodeInvalidArgument, "private_key_path must be absolute (or start with ~/)")
			}
			info, err := os.Stat(keyPath)
			if err != nil {
				return nil, false, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "private_key_path is not readable: %v", err)
			}
			if info.IsDir() {
				return nil, false, protocol.NewAPIError(protocol.CodeInvalidArgument, "private_key_path is a directory")
			}
			authType = "key"
			authRef = "file:" + keyPath
		case in.AuthRef != "":
			if declared == "" {
				return nil, false, protocol.NewAPIError(protocol.CodeInvalidArgument, "auth_type is required when auth_ref is provided")
			}
			switch declared {
			case "password", "key":
				if !strings.HasPrefix(in.AuthRef, "credential:") && !strings.HasPrefix(in.AuthRef, "env:") && !strings.HasPrefix(in.AuthRef, "file:") {
					return nil, false, protocol.NewAPIError(protocol.CodeInvalidArgument, "auth_ref must start with credential:, env: or file:")
				}
				if strings.HasPrefix(in.AuthRef, "credential:") {
					if err := m.validateCredentialRef(in.AuthRef); err != nil {
						return nil, false, err
					}
				}
			case "agent":
				return nil, false, protocol.NewAPIError(protocol.CodeInvalidArgument, "auth_ref must be empty for auth_type=agent")
			default:
				return nil, false, protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "unsupported auth_type %q", in.AuthType)
			}
			authType = declared
			authRef = in.AuthRef
		case declared == "agent":
			authType = "agent"
			authRef = ""
		default:
			return nil, false, protocol.NewAPIError(protocol.CodeInvalidArgument, "credentials are required: provide password, password_env, private_key_path or auth_ref (or auth_type=agent)")
		}
	}
	if authType == "" {
		return nil, false, protocol.NewAPIError(protocol.CodeInvalidArgument, "auth_type is required")
	}

	now := time.Now().UTC()
	h := &Host{
		ID:                 id,
		Name:               name,
		Host:               hostAddr,
		Port:               port,
		Username:           username,
		AuthType:           authType,
		AuthRef:            authRef,
		HostKeyFingerprint: fp,
		RemoteAgentPort:    agentPort,
		AutoConnect:        in.AutoConnect,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if existing != nil {
		h.CreatedAt = existing.CreatedAt
	}
	return h, credWritten, nil
}

// validateCredentialRef checks that a credential:<id> reference points to an
// existing local credential file with restrictive permissions.
func (m *Manager) validateCredentialRef(ref string) error {
	id := strings.TrimPrefix(ref, "credential:")
	if !ssh.ValidCredentialID(id) {
		return protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid credential reference %q", ref)
	}
	path := filepath.Join(m.cfg.CredentialsDir, id)
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return protocol.NewAPIErrorf(protocol.CodeInvalidArgument,
				"credential %q not found in %s; create it with 'ssh-remote-mcp credential set --host <host> --username <user> %s'", id, m.cfg.CredentialsDir, id)
		}
		return protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "stat credential %q: %v", id, err)
	}
	if info.IsDir() {
		return protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "credential %q is a directory", id)
	}
	if goruntime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "credential %q has insecure permissions %04o; require 0600", id, info.Mode().Perm())
	}
	return nil
}

func validFingerprint(fp string) bool {
	if len(fp) > 256 {
		return false
	}
	s := strings.TrimPrefix(fp, "SHA256:")
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '=' {
			continue
		}
		return false
	}
	return true
}

func (m *Manager) writeCredential(id, secret string) error {
	if err := os.MkdirAll(m.cfg.CredentialsDir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(m.cfg.CredentialsDir, id)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(secret), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (m *Manager) removeCredential(id string) {
	if id == "" || strings.ContainsAny(id, "/\\") || id == "." || id == ".." {
		return
	}
	_ = os.Remove(filepath.Join(m.cfg.CredentialsDir, id))
}

func expandUserPath(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}

func (m *Manager) getHost(ctx context.Context, hostID string) (*Host, error) {
	if strings.TrimSpace(hostID) == "" {
		return nil, protocol.NewAPIError(protocol.CodeInvalidArgument, "host_id is required")
	}
	h, err := m.hosts.GetByID(ctx, hostID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, fmt.Errorf("host %s: %w", hostID, storage.ErrNotFound)
		}
		return nil, err
	}
	return h, nil
}

// GetHost returns the persisted host configuration.
func (m *Manager) GetHost(ctx context.Context, hostID string) (*Host, error) {
	return m.getHost(ctx, hostID)
}

// UpdateHost updates a disconnected host's configuration.
func (m *Manager) UpdateHost(ctx context.Context, hostID string, in UpdateHostInput) (*Host, error) {
	existing, err := m.getHost(ctx, hostID)
	if err != nil {
		return nil, err
	}
	if m.ssh.IsConnected(hostID) {
		return nil, protocol.NewAPIError(protocol.CodeInvalidArgument, "host is connected; disconnect before updating its configuration")
	}
	merged := AddHostInput{
		Name:               existing.Name,
		Host:               existing.Host,
		Port:               existing.Port,
		Username:           existing.Username,
		AuthType:           in.AuthType,
		AuthRef:            in.AuthRef,
		Password:           in.Password,
		PasswordEnv:        in.PasswordEnv,
		PrivateKeyPath:     in.PrivateKeyPath,
		HostKeyFingerprint: existing.HostKeyFingerprint,
		RemoteAgentPort:    existing.RemoteAgentPort,
		AutoConnect:        existing.AutoConnect,
	}
	if strings.TrimSpace(in.Name) != "" {
		merged.Name = in.Name
	}
	if strings.TrimSpace(in.Host) != "" {
		merged.Host = in.Host
	}
	if in.Port != 0 {
		merged.Port = in.Port
	}
	if strings.TrimSpace(in.Username) != "" {
		merged.Username = in.Username
	}
	if in.HostKeyFingerprint != nil {
		merged.HostKeyFingerprint = *in.HostKeyFingerprint
	}
	if in.RemoteAgentPort != 0 {
		merged.RemoteAgentPort = in.RemoteAgentPort
	}
	if in.AutoConnect != nil {
		merged.AutoConnect = *in.AutoConnect
	}
	updated, credWritten, err := m.buildHost(ctx, hostID, merged, existing)
	if err != nil {
		return nil, err
	}
	if err := m.hosts.Update(ctx, updated); err != nil {
		if credWritten {
			m.removeCredential(hostID)
		}
		if errors.Is(err, storage.ErrConflict) {
			return nil, protocol.NewAPIError(protocol.CodeInvalidArgument, err.Error())
		}
		if errors.Is(err, storage.ErrNotFound) {
			return nil, fmt.Errorf("host %s: %w", hostID, storage.ErrNotFound)
		}
		return nil, fmt.Errorf("update host: %w", err)
	}
	if strings.HasPrefix(existing.AuthRef, "credential:") && existing.AuthRef != updated.AuthRef {
		m.removeCredential(strings.TrimPrefix(existing.AuthRef, "credential:"))
	}
	return updated, nil
}

// RemoveHost disconnects and deletes a host along with its local credential
// and token material.
func (m *Manager) RemoveHost(ctx context.Context, hostID string) error {
	h, err := m.getHost(ctx, hostID)
	if err != nil {
		return err
	}
	_, _ = m.Disconnect(ctx, hostID)
	if err := m.hosts.Delete(ctx, hostID); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("host %s: %w", hostID, storage.ErrNotFound)
		}
		return err
	}
	if strings.HasPrefix(h.AuthRef, "credential:") {
		m.removeCredential(strings.TrimPrefix(h.AuthRef, "credential:"))
	}
	if m.cfg.TokensDir != "" {
		_ = os.Remove(filepath.Join(m.cfg.TokensDir, hostID))
	}
	m.mu.Lock()
	delete(m.states, hostID)
	delete(m.connRecs, hostID)
	m.mu.Unlock()
	return nil
}

// ---------------------------------------------------------------------------
// Runtime state

func (m *Manager) getState(hostID string) RuntimeState {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.states[hostID]
	if !ok {
		st = newRuntimeState(hostID)
		m.states[hostID] = st
	}
	return st.clone()
}

func (m *Manager) updateState(hostID string, fn func(*RuntimeState)) RuntimeState {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.states[hostID]
	if !ok {
		st = newRuntimeState(hostID)
	}
	fn(&st)
	st.UpdatedAt = time.Now().UTC()
	m.states[hostID] = st
	return st.clone()
}

func (m *Manager) currentStatus(ctx context.Context, h *Host) *Status {
	return buildStatus(h, m.getState(h.ID))
}

// GetStatus returns the current runtime status of a host.
func (m *Manager) GetStatus(ctx context.Context, hostID string) (*Status, error) {
	h, err := m.getHost(ctx, hostID)
	if err != nil {
		return nil, err
	}
	return m.currentStatus(ctx, h), nil
}

// ListHosts returns all hosts with their runtime status.
func (m *Manager) ListHosts(ctx context.Context) ([]Status, error) {
	hosts, err := m.hosts.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Status, 0, len(hosts))
	for i := range hosts {
		out = append(out, *buildStatus(&hosts[i], m.getState(hosts[i].ID)))
	}
	return out, nil
}

func (m *Manager) readToken(hostID string) (string, error) {
	if m.cfg.TokensDir == "" {
		return "", errors.New("agent token directory is not configured")
	}
	data, err := os.ReadFile(filepath.Join(m.cfg.TokensDir, hostID))
	if err != nil {
		return "", fmt.Errorf("read local agent token for host %s: %w", hostID, err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("local agent token for host %s is empty", hostID)
	}
	return token, nil
}

// ---------------------------------------------------------------------------
// Connect / disconnect

// Connect establishes SSH, deploys/ensures the agent, opens the tunnel and
// verifies health. Concurrent calls for the same host share one attempt.
func (m *Manager) Connect(ctx context.Context, hostID string) (*Status, error) {
	h, err := m.getHost(ctx, hostID)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if call, ok := m.connCalls[hostID]; ok {
		m.mu.Unlock()
		select {
		case <-call.done:
			return call.status, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if st, ok := m.states[hostID]; ok && st.Ready {
		stCopy := st.clone()
		m.mu.Unlock()
		return buildStatus(h, stCopy), nil
	}
	call := &connectCall{done: make(chan struct{})}
	m.connCalls[hostID] = call
	m.mu.Unlock()

	status, err := m.connectFlow(ctx, h)

	m.mu.Lock()
	delete(m.connCalls, hostID)
	call.status, call.err = status, err
	close(call.done)
	m.mu.Unlock()
	return status, err
}

func (m *Manager) connectFlow(ctx context.Context, h *Host) (*Status, error) {
	m.updateState(h.ID, func(st *RuntimeState) {
		st.SSHStatus = SSHConnecting
		st.Ready = false
		st.LastError = ""
	})
	now := time.Now().UTC()
	recID, recErr := m.conns.Create(ctx, &storage.Connection{HostID: h.ID, Status: "connecting", ConnectedAt: &now})
	if recErr != nil {
		m.log.Warn().Err(recErr).Str("host_id", h.ID).Msg("record connection start failed")
	}

	fail := func(err error, sshStatus string) (*Status, error) {
		m.updateState(h.ID, func(st *RuntimeState) {
			st.SSHStatus = sshStatus
			if sshStatus != SSHConnected {
				st.AgentStatus = AgentUnknown
				st.TunnelReady = false
				st.HealthCheckPassed = false
				st.LocalPort = 0
				st.AgentPID = 0
				st.ConnectedAt = nil
			}
			st.Ready = false
			st.LastError = err.Error()
		})
		if recID != "" {
			_ = m.conns.UpdateStatus(context.Background(), recID, "error", 0, ptrTime(time.Now().UTC()), err.Error())
		}
		return m.currentStatus(ctx, h), err
	}

	conn, err := m.ssh.Connect(ctx, h.ID)
	if err != nil {
		return fail(fmt.Errorf("ssh connect: %w", err), SSHError)
	}
	connectedAt := conn.ConnectedAt
	m.updateState(h.ID, func(st *RuntimeState) {
		st.SSHStatus = SSHConnected
		st.ConnectedAt = &connectedAt
		st.AgentStatus = AgentStarting
		st.LastError = ""
	})
	if recID != "" {
		m.mu.Lock()
		m.connRecs[h.ID] = recID
		m.mu.Unlock()
	}

	res, err := m.agent.Ensure(ctx, conn, h.ID, h.RemoteAgentPort)
	if err != nil {
		tunnel := conn.Tunnel()
		tunnelReady := tunnel != nil && !tunnel.IsClosed()
		localPort := 0
		if tunnelReady {
			localPort = tunnel.LocalPort()
		}
		agentStatus := AgentError
		if res != nil && res.RolledBack {
			agentStatus = AgentUnhealthy
		}
		if strings.Contains(err.Error(), "unsupported remote") {
			agentStatus = AgentNotInstalled
		}
		m.updateState(h.ID, func(st *RuntimeState) {
			st.AgentStatus = agentStatus
			st.TunnelReady = tunnelReady
			st.LocalPort = localPort
			st.HealthCheckPassed = false
			st.Ready = false
			st.LastError = err.Error()
		})
		_ = m.agents.RecordObservation(context.Background(), h.ID, "", agentStatus, "", nil)
		if recID != "" {
			_ = m.conns.UpdateStatus(context.Background(), recID, "error", localPort, nil, err.Error())
		}
		return m.currentStatus(ctx, h), err
	}
	m.applyAgentResult(h, res, true)
	if recID != "" {
		_ = m.conns.UpdateStatus(context.Background(), recID, "connected", res.LocalPort, nil, "")
	}
	return m.currentStatus(ctx, h), nil
}

func (m *Manager) applyAgentResult(h *Host, res *agent.Result, keepConnectedAt bool) {
	if res == nil {
		return
	}
	now := time.Now().UTC()
	healthy := res.Healthy && res.Status == "running"
	m.updateState(h.ID, func(st *RuntimeState) {
		switch res.Status {
		case "running":
			st.AgentStatus = AgentRunning
		case "installed":
			st.AgentStatus = AgentInstalled
		case "not_installed":
			st.AgentStatus = AgentNotInstalled
		case "unhealthy":
			st.AgentStatus = AgentUnhealthy
		case "stopped":
			if res.Installed {
				st.AgentStatus = AgentInstalled
			} else {
				st.AgentStatus = AgentNotInstalled
			}
		case "starting":
			st.AgentStatus = AgentStarting
		default:
			if healthy {
				st.AgentStatus = AgentRunning
			} else {
				st.AgentStatus = AgentError
			}
		}
		st.TunnelReady = healthy && res.LocalPort > 0
		st.LocalPort = 0
		if healthy {
			st.LocalPort = res.LocalPort
		}
		st.HealthCheckPassed = healthy
		if res.Version != "" {
			st.AgentVersion = res.Version
		}
		st.AgentPID = res.PID
		if res.InstallPath != "" {
			st.InstallPath = res.InstallPath
		}
		if healthy {
			t := now
			if res.LastHealthAt != nil {
				t = *res.LastHealthAt
			}
			st.LastHealthAt = &t
			st.LastError = ""
		}
		sshOK := st.SSHStatus == SSHConnected
		st.Ready = DeriveReady(sshOK, st.AgentStatus == AgentRunning, st.TunnelReady, st.HealthCheckPassed)
	})
	dbStatus := res.Status
	if dbStatus == "stopped" {
		dbStatus = AgentInstalled
	}
	var healthAt *time.Time
	if healthy {
		healthAt = &now
	}
	_ = m.agents.RecordObservation(context.Background(), h.ID, res.Version, dbStatus, res.InstallPath, healthAt)
}

// Disconnect closes the SSH connection and tunnel for a host. Remote tasks
// keep running on the host.
func (m *Manager) Disconnect(ctx context.Context, hostID string) (*Status, error) {
	h, err := m.getHost(ctx, hostID)
	if err != nil {
		return nil, err
	}
	_ = m.ssh.Disconnect(hostID)
	now := time.Now().UTC()
	m.updateState(hostID, func(st *RuntimeState) {
		st.SSHStatus = SSHDisconnected
		st.AgentStatus = AgentUnknown
		st.TunnelReady = false
		st.HealthCheckPassed = false
		st.LocalPort = 0
		st.AgentPID = 0
		st.Ready = false
		st.ConnectedAt = nil
		st.LastError = ""
	})
	m.mu.Lock()
	recID := m.connRecs[hostID]
	delete(m.connRecs, hostID)
	m.mu.Unlock()
	if recID != "" {
		_ = m.conns.UpdateStatus(context.Background(), recID, "disconnected", 0, &now, "")
	}
	return m.currentStatus(ctx, h), nil
}

func (m *Manager) handleSSHLost(hostID string, err error) {
	now := time.Now().UTC()
	m.updateState(hostID, func(st *RuntimeState) {
		st.SSHStatus = SSHError
		st.AgentStatus = AgentUnknown
		st.TunnelReady = false
		st.HealthCheckPassed = false
		st.LocalPort = 0
		st.AgentPID = 0
		st.Ready = false
		st.ConnectedAt = nil
		st.LastError = "ssh connection lost: " + err.Error()
	})
	m.mu.Lock()
	recID := m.connRecs[hostID]
	delete(m.connRecs, hostID)
	m.mu.Unlock()
	if recID != "" {
		_ = m.conns.UpdateStatus(context.Background(), recID, "disconnected", 0, &now, "ssh connection lost: "+err.Error())
	}
	m.log.Warn().Err(err).Str("host_id", hostID).Msg("host connection lost")
}

// ensureSSHConnected returns an active SSH connection, connecting if needed.
func (m *Manager) ensureSSHConnected(ctx context.Context, h *Host) (*ssh.Connection, error) {
	if m.ssh.IsConnected(h.ID) {
		conn, err := m.ssh.GetConnection(h.ID)
		if err == nil {
			m.updateState(h.ID, func(st *RuntimeState) {
				if st.SSHStatus != SSHConnected {
					st.SSHStatus = SSHConnected
					connectedAt := conn.ConnectedAt
					st.ConnectedAt = &connectedAt
				}
			})
			return conn, nil
		}
	}
	m.updateState(h.ID, func(st *RuntimeState) {
		st.SSHStatus = SSHConnecting
		st.LastError = ""
		st.Ready = false
	})
	conn, err := m.ssh.Connect(ctx, h.ID)
	if err != nil {
		m.updateState(h.ID, func(st *RuntimeState) {
			st.SSHStatus = SSHError
			st.Ready = false
			st.LastError = err.Error()
		})
		return nil, fmt.Errorf("ssh connect: %w", err)
	}
	connectedAt := conn.ConnectedAt
	m.updateState(h.ID, func(st *RuntimeState) {
		st.SSHStatus = SSHConnected
		st.ConnectedAt = &connectedAt
		st.LastError = ""
	})
	m.mu.Lock()
	if _, ok := m.connRecs[h.ID]; !ok {
		m.mu.Unlock()
		now := time.Now().UTC()
		if recID, err := m.conns.Create(ctx, &storage.Connection{HostID: h.ID, Status: "connected", ConnectedAt: &now}); err == nil {
			m.mu.Lock()
			m.connRecs[h.ID] = recID
			m.mu.Unlock()
		}
	} else {
		m.mu.Unlock()
	}
	return conn, nil
}

// ---------------------------------------------------------------------------
// Agent management APIs

// InstallAgent installs or upgrades remote_tool and restarts the agent.
func (m *Manager) InstallAgent(ctx context.Context, hostID string) (*Status, error) {
	h, err := m.getHost(ctx, hostID)
	if err != nil {
		return nil, err
	}
	conn, err := m.ensureSSHConnected(ctx, h)
	if err != nil {
		return m.currentStatus(ctx, h), err
	}
	m.updateState(h.ID, func(st *RuntimeState) {
		st.AgentStatus = AgentStarting
		st.Ready = false
		st.LastError = ""
	})
	res, err := m.agent.Install(ctx, conn, h.ID, h.RemoteAgentPort)
	if err != nil {
		status := AgentError
		if res != nil && res.RolledBack {
			status = AgentUnhealthy
		}
		m.updateState(h.ID, func(st *RuntimeState) {
			st.AgentStatus = status
			st.TunnelReady = false
			st.HealthCheckPassed = false
			st.Ready = false
			st.LastError = err.Error()
		})
		_ = m.agents.RecordObservation(context.Background(), h.ID, "", status, "", nil)
		return m.currentStatus(ctx, h), err
	}
	m.applyAgentResult(h, res, false)
	return m.currentStatus(ctx, h), nil
}

// StartAgent starts an installed remote_tool agent.
func (m *Manager) StartAgent(ctx context.Context, hostID string) (*Status, error) {
	h, err := m.getHost(ctx, hostID)
	if err != nil {
		return nil, err
	}
	conn, err := m.ensureSSHConnected(ctx, h)
	if err != nil {
		return m.currentStatus(ctx, h), err
	}
	m.updateState(h.ID, func(st *RuntimeState) {
		st.AgentStatus = AgentStarting
		st.Ready = false
		st.LastError = ""
	})
	res, err := m.agent.Start(ctx, conn, h.ID, h.RemoteAgentPort)
	if err != nil {
		status := AgentError
		if strings.Contains(err.Error(), "not installed") {
			status = AgentNotInstalled
		}
		m.updateState(h.ID, func(st *RuntimeState) {
			st.AgentStatus = status
			st.TunnelReady = false
			st.HealthCheckPassed = false
			st.Ready = false
			st.LastError = err.Error()
		})
		_ = m.agents.RecordObservation(context.Background(), h.ID, "", status, "", nil)
		return m.currentStatus(ctx, h), err
	}
	m.applyAgentResult(h, res, false)
	return m.currentStatus(ctx, h), nil
}

// StopAgent stops the remote_tool agent process.
func (m *Manager) StopAgent(ctx context.Context, hostID string) (*Status, error) {
	h, err := m.getHost(ctx, hostID)
	if err != nil {
		return nil, err
	}
	if !m.ssh.IsConnected(hostID) {
		return m.currentStatus(ctx, h), protocol.NewAPIError(protocol.CodeInvalidArgument, "host is not connected; connect before stopping the agent")
	}
	conn, err := m.ssh.GetConnection(hostID)
	if err != nil {
		return m.currentStatus(ctx, h), err
	}
	res, err := m.agent.Stop(ctx, conn, hostID)
	if err != nil {
		return m.currentStatus(ctx, h), err
	}
	m.updateState(hostID, func(st *RuntimeState) {
		if res.Installed {
			st.AgentStatus = AgentInstalled
		} else {
			st.AgentStatus = AgentNotInstalled
		}
		st.TunnelReady = false
		st.HealthCheckPassed = false
		st.LocalPort = 0
		st.AgentPID = 0
		st.Ready = false
		st.LastError = ""
	})
	dbStatus := AgentInstalled
	if !res.Installed {
		dbStatus = AgentNotInstalled
	}
	_ = m.agents.RecordObservation(context.Background(), hostID, res.Version, dbStatus, res.InstallPath, nil)
	return m.currentStatus(ctx, h), nil
}

// AgentStatus inspects the remote agent (when connected) or returns the last
// persisted observation (when disconnected).
func (m *Manager) AgentStatus(ctx context.Context, hostID string) (*Status, error) {
	h, err := m.getHost(ctx, hostID)
	if err != nil {
		return nil, err
	}
	if !m.ssh.IsConnected(hostID) {
		st := m.getState(hostID)
		if a, err := m.agents.GetByHostID(ctx, hostID); err == nil {
			st.AgentStatus = a.Status
			if a.Version != "" {
				st.AgentVersion = a.Version
			}
			if a.InstallPath != "" {
				st.InstallPath = a.InstallPath
			}
			if a.LastHealthAt != nil {
				st.LastHealthAt = a.LastHealthAt
			}
		}
		return buildStatus(h, st), nil
	}
	conn, err := m.ssh.GetConnection(hostID)
	if err != nil {
		return m.currentStatus(ctx, h), err
	}
	res, err := m.agent.Status(ctx, conn, hostID, h.RemoteAgentPort)
	if err != nil {
		return m.currentStatus(ctx, h), err
	}
	m.applyAgentResult(h, res, false)
	return m.currentStatus(ctx, h), nil
}

// ---------------------------------------------------------------------------
// READY target resolution

// EnsureReady returns the tunnel target for a READY host or a NotReadyError.
func (m *Manager) EnsureReady(ctx context.Context, hostID string) (*Target, error) {
	h, err := m.getHost(ctx, hostID)
	if err != nil {
		return nil, err
	}
	st := m.getState(hostID)
	notReady := func() error {
		return &NotReadyError{HostID: hostID, Status: *buildStatus(h, st)}
	}
	if !st.Ready || st.SSHStatus != SSHConnected || st.LocalPort <= 0 || !st.TunnelReady || !st.HealthCheckPassed || st.AgentStatus != AgentRunning {
		return nil, notReady()
	}
	conn, err := m.ssh.GetConnection(hostID)
	if err != nil || conn.IsClosed() {
		return nil, notReady()
	}
	tunnel := conn.Tunnel()
	if tunnel == nil || tunnel.IsClosed() || tunnel.LocalPort() != st.LocalPort {
		return nil, notReady()
	}
	token, err := m.readToken(hostID)
	if err != nil {
		return nil, notReady()
	}
	return &Target{
		HostID:    hostID,
		BaseURL:   remote.AgentBaseURL(st.LocalPort),
		Token:     token,
		LocalPort: st.LocalPort,
	}, nil
}

// AutoConnectHosts connects all hosts marked auto_connect=true. It is intended
// to run asynchronously after startup.
func (m *Manager) AutoConnectHosts(ctx context.Context) {
	hosts, err := m.hosts.List(ctx)
	if err != nil {
		m.log.Warn().Err(err).Msg("list auto-connect hosts failed")
		return
	}
	for i := range hosts {
		h := hosts[i]
		if !h.AutoConnect {
			continue
		}
		go func(hostID string) {
			cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			if _, err := m.Connect(cctx, hostID); err != nil {
				m.log.Warn().Err(err).Str("host_id", hostID).Msg("auto-connect failed")
			}
		}(h.ID)
	}
}

// ---------------------------------------------------------------------------
// Background health monitoring

func (m *Manager) healthLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(m.cfg.HealthEvery)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.checkAllHealth()
		}
	}
}

func (m *Manager) checkAllHealth() {
	ctx, cancel := context.WithTimeout(context.Background(), m.cfg.HealthTimeout+2*time.Second)
	defer cancel()
	hosts, err := m.hosts.List(ctx)
	if err != nil {
		return
	}
	for i := range hosts {
		h := hosts[i]
		st := m.getState(h.ID)
		if st.SSHStatus != SSHConnected || st.LocalPort <= 0 {
			continue
		}
		m.refreshHealth(ctx, &h, st)
	}
}

func (m *Manager) refreshHealth(ctx context.Context, h *Host, st RuntimeState) {
	token, err := m.readToken(h.ID)
	if err != nil {
		return
	}
	hctx, cancel := context.WithTimeout(ctx, m.cfg.HealthTimeout)
	defer cancel()
	health, err := m.remote.Health(hctx, remote.AgentBaseURL(st.LocalPort), token)
	if err == nil {
		err = remote.CheckHealth(health)
	}
	now := time.Now().UTC()
	if err == nil {
		m.updateState(h.ID, func(s *RuntimeState) {
			if s.SSHStatus != SSHConnected || s.LocalPort != st.LocalPort {
				return
			}
			s.AgentStatus = AgentRunning
			s.TunnelReady = true
			s.HealthCheckPassed = true
			s.LastHealthAt = &now
			s.LastError = ""
			s.Ready = DeriveReady(true, true, true, true)
		})
		_ = m.agents.RecordObservation(ctx, h.ID, health.Version, AgentRunning, st.InstallPath, &now)
		return
	}
	m.updateState(h.ID, func(s *RuntimeState) {
		if s.SSHStatus != SSHConnected || s.LocalPort != st.LocalPort {
			return
		}
		s.AgentStatus = AgentUnhealthy
		s.HealthCheckPassed = false
		s.Ready = false
		s.LastError = "health check failed: " + err.Error()
	})
	_ = m.agents.RecordObservation(ctx, h.ID, st.AgentVersion, AgentUnhealthy, st.InstallPath, nil)
}

func ptrTime(t time.Time) *time.Time { return &t }
