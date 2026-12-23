package ssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/rs/zerolog"
	xssh "golang.org/x/crypto/ssh"
)

// Config holds SSH client behaviour settings.
type Config struct {
	ConnectTimeout    time.Duration
	KeepaliveInterval time.Duration
	KeepaliveTimeout  time.Duration
	KeepaliveFailures int
	CommandTimeout    time.Duration
	KnownHostsPath    string
	CredentialsDir    string
}

// HostResolver resolves a host ID to its SSH connection configuration.
type HostResolver func(ctx context.Context, hostID string) (*HostConfig, error)

type connectCall struct {
	done chan struct{}
	conn *Connection
	err  error
}

// Manager owns one SSH connection (and tunnel) per host ID and ensures that
// concurrent Connect calls for the same host never create duplicate sessions.
type Manager struct {
	cfg          Config
	resolver     HostResolver
	log          zerolog.Logger
	mu           sync.Mutex
	conns        map[string]*Connection
	inflight     map[string]*connectCall
	onDisconnect func(hostID string, err error)
}

// NewManager creates an SSH connection manager.
func NewManager(cfg Config, resolver HostResolver, logger zerolog.Logger) *Manager {
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 10 * time.Second
	}
	if cfg.KeepaliveInterval <= 0 {
		cfg.KeepaliveInterval = 15 * time.Second
	}
	if cfg.KeepaliveTimeout <= 0 {
		cfg.KeepaliveTimeout = 10 * time.Second
	}
	if cfg.KeepaliveFailures <= 0 {
		cfg.KeepaliveFailures = 3
	}
	if cfg.CommandTimeout <= 0 {
		cfg.CommandTimeout = 20 * time.Second
	}
	return &Manager{
		cfg:      cfg,
		resolver: resolver,
		log:      logger,
		conns:    make(map[string]*Connection),
		inflight: make(map[string]*connectCall),
	}
}

// SetOnDisconnect registers a callback invoked when an established connection
// drops unexpectedly (keepalive failure or remote close).
func (m *Manager) SetOnDisconnect(fn func(hostID string, err error)) {
	m.mu.Lock()
	m.onDisconnect = fn
	m.mu.Unlock()
}

// Connect establishes an SSH connection to hostID or returns the existing
// connection. Concurrent calls for the same host share a single attempt.
func (m *Manager) Connect(ctx context.Context, hostID string) (*Connection, error) {
	m.mu.Lock()
	if c, ok := m.conns[hostID]; ok && !c.IsClosed() {
		m.mu.Unlock()
		return c, nil
	}
	if call, ok := m.inflight[hostID]; ok {
		m.mu.Unlock()
		select {
		case <-call.done:
			return call.conn, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &connectCall{done: make(chan struct{})}
	m.inflight[hostID] = call
	m.mu.Unlock()

	conn, err := m.connect(ctx, hostID)

	m.mu.Lock()
	delete(m.inflight, hostID)
	if err == nil {
		if existing, ok := m.conns[hostID]; ok && !existing.IsClosed() {
			// Should not happen, but never replace a live connection.
			m.mu.Unlock()
			_ = conn.Close()
			call.conn, call.err = existing, nil
			close(call.done)
			return existing, nil
		}
		m.conns[hostID] = conn
	}
	call.conn, call.err = conn, err
	close(call.done)
	m.mu.Unlock()
	return conn, err
}

func (m *Manager) connect(ctx context.Context, hostID string) (*Connection, error) {
	hc, err := m.resolver(ctx, hostID)
	if err != nil {
		return nil, fmt.Errorf("resolve host config: %w", err)
	}
	addr := net.JoinHostPort(hc.Host, strconv.Itoa(hc.Port))
	authMethods, cleanup, err := buildAuthMethods(hc, m.cfg.CredentialsDir)
	if err != nil {
		return nil, err
	}
	callback, err := hostKeyCallback(hc, m.cfg.KnownHostsPath)
	if err != nil {
		cleanup()
		return nil, err
	}
	clientCfg := &xssh.ClientConfig{
		User:            hc.Username,
		Auth:            authMethods,
		HostKeyCallback: callback,
		Timeout:         m.cfg.ConnectTimeout,
		ClientVersion:   "SSH-2.0-ssh-remote-mcp",
	}
	if hc.HostKeyFingerprint == "" && m.cfg.KnownHostsPath != "" {
		if khPath, err := expandHome(m.cfg.KnownHostsPath); err == nil {
			if algos := knownHostKeyAlgorithms(khPath, hc.Host, hc.Port); len(algos) > 0 {
				clientCfg.HostKeyAlgorithms = algos
			}
		}
	}
	dialer := net.Dialer{Timeout: m.cfg.ConnectTimeout}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	deadline := time.Now().Add(m.cfg.ConnectTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = rawConn.SetDeadline(deadline)
	sshConn, chans, reqs, err := xssh.NewClientConn(rawConn, addr, clientCfg)
	if err != nil {
		_ = rawConn.Close()
		cleanup()
		return nil, fmt.Errorf("ssh handshake with %s failed: %w", addr, err)
	}
	_ = rawConn.SetDeadline(time.Time{})
	client := xssh.NewClient(sshConn, chans, reqs)

	conn := &Connection{
		HostID:      hostID,
		Client:      client,
		ConnectedAt: time.Now().UTC(),
		manager:     m,
		cfg:         m.cfg,
		log:         m.log.With().Str("host_id", hostID).Logger(),
		cleanupAuth: cleanup,
		closedCh:    make(chan struct{}),
	}
	go conn.waitLoop()
	go conn.keepaliveLoop()
	return conn, nil
}

// Disconnect closes the connection and tunnel for hostID. It is idempotent.
func (m *Manager) Disconnect(hostID string) error {
	m.mu.Lock()
	conn, ok := m.conns[hostID]
	if ok {
		delete(m.conns, hostID)
	}
	m.mu.Unlock()
	if !ok {
		return nil
	}
	return conn.Close()
}

// DisconnectAll closes all active connections.
func (m *Manager) DisconnectAll() {
	m.mu.Lock()
	conns := make([]*Connection, 0, len(m.conns))
	for id, c := range m.conns {
		conns = append(conns, c)
		delete(m.conns, id)
	}
	m.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// GetConnection returns the active connection for hostID.
func (m *Manager) GetConnection(hostID string) (*Connection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.conns[hostID]
	if !ok || c.IsClosed() {
		return nil, fmt.Errorf("host %s is not connected", hostID)
	}
	return c, nil
}

// IsConnected reports whether hostID has an active SSH connection.
func (m *Manager) IsConnected(hostID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.conns[hostID]
	return ok && !c.IsClosed()
}

// connectionClosed is called by the Wait goroutine when the transport ends.
func (m *Manager) connectionClosed(c *Connection, waitErr error) {
	c.closeStateMu.Lock()
	unexpected := !c.intentional
	reason := c.closeErr
	if reason == nil && waitErr != nil {
		reason = waitErr
	}
	tunnel := c.tunnel
	c.closed = true
	c.closeStateMu.Unlock()

	if tunnel != nil {
		_ = tunnel.Close()
	}
	_ = c.cleanupAuthOnce()
	_ = c.Client.Close()

	m.mu.Lock()
	if cur, ok := m.conns[c.HostID]; ok && cur == c {
		delete(m.conns, c.HostID)
	}
	cb := m.onDisconnect
	m.mu.Unlock()

	c.closedOnce.Do(func() { close(c.closedCh) })
	if unexpected {
		if reason == nil {
			reason = errors.New("ssh connection closed")
		}
		c.log.Warn().Err(reason).Msg("ssh connection lost")
		if cb != nil {
			go cb(c.HostID, reason)
		}
	}
}

// Connection is a single SSH connection with its optional tunnel.
type Connection struct {
	HostID      string
	Client      *xssh.Client
	ConnectedAt time.Time

	manager     *Manager
	cfg         Config
	log         zerolog.Logger
	cleanupAuth func()
	authOnce    sync.Once

	closeStateMu sync.Mutex
	intentional  bool
	closed       bool
	closeErr     error
	tunnel       *Tunnel

	closedCh   chan struct{}
	closedOnce sync.Once
	closeOnce  sync.Once
}

// IsClosed reports whether the connection has been closed or lost.
func (c *Connection) IsClosed() bool {
	c.closeStateMu.Lock()
	defer c.closeStateMu.Unlock()
	return c.closed
}

func (c *Connection) cleanupAuthOnce() error {
	c.authOnce.Do(func() {
		if c.cleanupAuth != nil {
			c.cleanupAuth()
		}
	})
	return nil
}

// Close intentionally closes the tunnel and the SSH connection.
func (c *Connection) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.closeStateMu.Lock()
		c.intentional = true
		tunnel := c.tunnel
		c.tunnel = nil
		c.closeStateMu.Unlock()
		if tunnel != nil {
			_ = tunnel.Close()
		}
		err = c.Client.Close()
		select {
		case <-c.closedCh:
		case <-time.After(2 * time.Second):
		}
	})
	return err
}

// Tunnel returns the current tunnel, if any.
func (c *Connection) Tunnel() *Tunnel {
	c.closeStateMu.Lock()
	defer c.closeStateMu.Unlock()
	return c.tunnel
}

// EnsureTunnel opens (or returns the existing) local port forward to
// remoteAddr through this SSH connection.
func (c *Connection) EnsureTunnel(remoteAddr string) (*Tunnel, error) {
	c.closeStateMu.Lock()
	if c.closed {
		c.closeStateMu.Unlock()
		return nil, errors.New("ssh connection is closed")
	}
	if c.tunnel != nil && !c.tunnel.IsClosed() && c.tunnel.RemoteAddr() == remoteAddr {
		t := c.tunnel
		c.closeStateMu.Unlock()
		return t, nil
	}
	old := c.tunnel
	c.tunnel = nil
	c.closeStateMu.Unlock()
	if old != nil {
		_ = old.Close()
	}

	t, err := NewTunnel(c.Client, remoteAddr, c.log)
	if err != nil {
		return nil, err
	}
	c.closeStateMu.Lock()
	if c.closed {
		c.closeStateMu.Unlock()
		_ = t.Close()
		return nil, errors.New("ssh connection is closed")
	}
	c.tunnel = t
	c.closeStateMu.Unlock()
	return t, nil
}

func (c *Connection) waitLoop() {
	err := c.Client.Wait()
	c.manager.connectionClosed(c, err)
}

// ExecCommand runs a command over SSH and returns stdout, stderr and the exit
// code. It is used for agent deployment and management commands.
func ExecCommand(ctx context.Context, client *xssh.Client, command string, timeout time.Duration) (string, string, int, error) {
	session, err := client.NewSession()
	if err != nil {
		return "", "", -1, fmt.Errorf("open ssh session: %w", err)
	}
	defer session.Close()
	var stdout, stderr limitedBuffer
	stdout.limit = 4 << 20
	stderr.limit = 4 << 20
	session.Stdout = &stdout
	session.Stderr = &stderr

	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	done := make(chan error, 1)
	go func() { done <- session.Run(command) }()

	var runErr error
	select {
	case runErr = <-done:
	case <-runCtx.Done():
		_ = session.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
		return stdout.String(), stderr.String(), -1, fmt.Errorf("ssh command failed: %w", runCtx.Err())
	}
	exitCode := 0
	if runErr != nil {
		var exitErr *xssh.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitStatus()
		} else {
			return stdout.String(), stderr.String(), -1, runErr
		}
	}
	return stdout.String(), stderr.String(), exitCode, nil
}

type limitedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int64
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.limit - int64(b.buf.Len())
	if remaining > 0 {
		if int64(len(p)) > remaining {
			b.buf.Write(p[:remaining])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var _ io.Writer = (*limitedBuffer)(nil)
