package ssh

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	xssh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// testSSHServer is a minimal real SSH server (x/crypto/ssh) used to exercise
// the SSH manager, SFTP upload, exec and local port forwarding without an
// external host.
type testSSHServer struct {
	ln       net.Listener
	hostKey  xssh.Signer
	user     string
	password string
	accepts  atomic.Int32
	wg       sync.WaitGroup
	mu       sync.Mutex
	conns    []*xssh.ServerConn
	closed   atomic.Bool
}

type execPayload struct {
	Command string
}

type subsystemPayload struct {
	Name string
}

type directTCPIPPayload struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

type exitStatusPayload struct {
	Status uint32
}

func newTestSSHServer(t *testing.T, user, password string) *testSSHServer {
	t.Helper()
	signer, _ := genTestKey(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &testSSHServer{ln: ln, hostKey: signer, user: user, password: password}
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(s.Close)
	return s
}

func (s *testSSHServer) Port() int               { return s.ln.Addr().(*net.TCPAddr).Port }
func (s *testSSHServer) Addr() string            { return s.ln.Addr().String() }
func (s *testSSHServer) HostKey() xssh.PublicKey { return s.hostKey.PublicKey() }

func (s *testSSHServer) Close() {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	_ = s.ln.Close()
	s.mu.Lock()
	conns := append([]*xssh.ServerConn(nil), s.conns...)
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	s.wg.Wait()
}

// DropClients closes all active client connections without stopping the
// listener, simulating a network failure.
func (s *testSSHServer) DropClients() {
	s.mu.Lock()
	conns := append([]*xssh.ServerConn(nil), s.conns...)
	s.conns = nil
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *testSSHServer) acceptLoop() {
	defer s.wg.Done()
	for {
		raw, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleConn(raw)
		}()
	}
}

func (s *testSSHServer) handleConn(raw net.Conn) {
	cfg := &xssh.ServerConfig{
		ServerVersion: "SSH-2.0-testssh",
		PasswordCallback: func(c xssh.ConnMetadata, password []byte) (*xssh.Permissions, error) {
			if c.User() == s.user && string(password) == s.password {
				return &xssh.Permissions{}, nil
			}
			return nil, io.EOF
		},
	}
	cfg.AddHostKey(s.hostKey)
	conn, chans, reqs, err := xssh.NewServerConn(raw, cfg)
	if err != nil {
		_ = raw.Close()
		return
	}
	s.accepts.Add(1)
	s.mu.Lock()
	s.conns = append(s.conns, conn)
	s.mu.Unlock()
	defer conn.Close()

	go func() {
		for req := range reqs {
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
		}
	}()
	for newChannel := range chans {
		switch newChannel.ChannelType() {
		case "session":
			ch, creqs, err := newChannel.Accept()
			if err != nil {
				continue
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.handleSession(ch, creqs)
			}()
		case "direct-tcpip":
			var p directTCPIPPayload
			if err := xssh.Unmarshal(newChannel.ExtraData(), &p); err != nil {
				_ = newChannel.Reject(xssh.ConnectionFailed, "bad payload")
				continue
			}
			ch, creqs, err := newChannel.Accept()
			if err != nil {
				continue
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.handleDirectTCPIP(ch, creqs, p)
			}()
		default:
			_ = newChannel.Reject(xssh.UnknownChannelType, "unsupported")
		}
	}
}

func (s *testSSHServer) handleSession(ch xssh.Channel, reqs <-chan *xssh.Request) {
	defer ch.Close()
	for req := range reqs {
		switch req.Type {
		case "env":
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
		case "subsystem":
			var p subsystemPayload
			if err := xssh.Unmarshal(req.Payload, &p); err != nil || p.Name != "sftp" {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			srv, err := sftp.NewServer(ch)
			if err != nil {
				return
			}
			_ = srv.Serve()
			_ = srv.Close()
			return
		case "exec":
			var p execPayload
			if err := xssh.Unmarshal(req.Payload, &p); err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			cmd := exec.Command("sh", "-c", p.Command)
			cmd.Stdin = ch
			cmd.Stdout = ch
			cmd.Stderr = ch.Stderr()
			err := cmd.Run()
			status := uint32(0)
			if err != nil {
				if exitErr, ok := err.(interface{ ExitCode() int }); ok {
					status = uint32(exitErr.ExitCode())
				} else {
					status = 127
				}
			}
			_, _ = ch.SendRequest("exit-status", false, xssh.Marshal(exitStatusPayload{Status: status}))
			return
		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func (s *testSSHServer) handleDirectTCPIP(ch xssh.Channel, reqs <-chan *xssh.Request, p directTCPIPPayload) {
	defer ch.Close()
	go xssh.DiscardRequests(reqs)
	target, err := net.DialTimeout("tcp", net.JoinHostPort(p.DestAddr, strconv.Itoa(int(p.DestPort))), 2*time.Second)
	if err != nil {
		return
	}
	defer target.Close()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(target, ch)
		if tc, ok := target.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(ch, target)
		_ = ch.CloseWrite()
	}()
	wg.Wait()
}

func writeKnownHosts(t *testing.T, addr string, key xssh.PublicKey) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "known_hosts")
	line := knownhosts.Line([]string{knownhosts.Normalize(addr)}, key)
	require.NoError(t, os.WriteFile(path, []byte(line+"\n"), 0o600))
	return path
}

func TestManagerConnectExecSFTPTunnelAndDisconnect(t *testing.T) {
	srv := newTestSSHServer(t, "tester", "secret")
	credsDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(credsDir, "host-1"), []byte("secret"), 0o600))
	khPath := writeKnownHosts(t, srv.Addr(), srv.HostKey())

	var disconnected atomic.Int32
	disconnectedCh := make(chan string, 4)
	mgr := NewManager(Config{
		ConnectTimeout:    3 * time.Second,
		KeepaliveInterval: 100 * time.Millisecond,
		KeepaliveTimeout:  200 * time.Millisecond,
		KeepaliveFailures: 2,
		CommandTimeout:    5 * time.Second,
		KnownHostsPath:    khPath,
		CredentialsDir:    credsDir,
	}, func(ctx context.Context, hostID string) (*HostConfig, error) {
		return &HostConfig{
			ID: hostID, Host: "127.0.0.1", Port: srv.Port(), Username: "tester",
			AuthType: "password", AuthRef: "credential:host-1",
		}, nil
	}, zerolog.Nop())
	mgr.SetOnDisconnect(func(hostID string, err error) {
		disconnected.Add(1)
		disconnectedCh <- hostID
	})

	ctx := context.Background()

	// Concurrent Connect calls must create exactly one SSH session.
	var wg sync.WaitGroup
	conns := make([]*Connection, 8)
	errs := make([]error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			conns[i], errs[i] = mgr.Connect(ctx, "host-1")
		}(i)
	}
	wg.Wait()
	for i := range conns {
		require.NoError(t, errs[i])
		require.Same(t, conns[0], conns[i])
	}
	require.Equal(t, int32(1), srv.accepts.Load())
	require.True(t, mgr.IsConnected("host-1"))
	conn := conns[0]

	// Exec command: stdout/stderr/exit code.
	stdout, stderr, code, err := ExecCommand(ctx, conn.Client, "echo hello", 3*time.Second)
	require.NoError(t, err)
	require.Equal(t, 0, code)
	require.Equal(t, "hello\n", stdout)
	require.Empty(t, stderr)

	stdout, stderr, code, err = ExecCommand(ctx, conn.Client, "echo oops >&2; exit 4", 3*time.Second)
	require.NoError(t, err)
	require.Equal(t, 4, code)
	require.Equal(t, "oops\n", stderr)

	// Exec timeout interrupts the session.
	start := time.Now()
	_, _, _, err = ExecCommand(ctx, conn.Client, "sleep 5", 150*time.Millisecond)
	require.Error(t, err)
	require.Less(t, time.Since(start), 3*time.Second)

	// SFTP upload with remote SHA256 verification.
	tmpDir := t.TempDir()
	target := filepath.Join(tmpDir, "uploaded.bin")
	payload := bytes.Repeat([]byte("remote-tool-payload-"), 1024)
	require.NoError(t, SFTPWriteFile(ctx, conn.Client, target, payload, 0o700, true))
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, payload, got)
	info, err := os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())

	exists, err := SFTPExists(ctx, conn.Client, target)
	require.NoError(t, err)
	require.True(t, exists)
	exists, err = SFTPExists(ctx, conn.Client, target+".missing")
	require.NoError(t, err)
	require.False(t, exists)

	readBack, err := SFTPReadFile(ctx, conn.Client, target)
	require.NoError(t, err)
	require.Equal(t, payload, readBack)
	sum, err := SFTPRemoteSHA256(ctx, conn.Client, target)
	require.NoError(t, err)
	require.Len(t, sum, 64)

	// Atomic replace over an existing file.
	require.NoError(t, SFTPWriteFile(ctx, conn.Client, target, []byte("v2"), 0o600, true))
	got, _ = os.ReadFile(target)
	require.Equal(t, "v2", string(got))

	// SFTP upload from a reader.
	readerTarget := filepath.Join(tmpDir, "reader.bin")
	sum, err = SFTPUploadReader(ctx, conn.Client, bytes.NewReader([]byte("streamed")), readerTarget, 0o755)
	require.NoError(t, err)
	require.Len(t, sum, 64)
	got, _ = os.ReadFile(readerTarget)
	require.Equal(t, "streamed", string(got))

	// Local port forward to an HTTP server.
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("via-tunnel"))
	}))
	defer httpSrv.Close()
	targetAddr := httpSrv.Listener.Addr().String()

	tunnel, err := conn.EnsureTunnel(targetAddr)
	require.NoError(t, err)
	require.NotNil(t, tunnel)
	require.Greater(t, tunnel.LocalPort(), 0)
	require.Equal(t, targetAddr, tunnel.RemoteAddr())

	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}}
	resp, err := client.Get("http://127.0.0.1:" + strconv.Itoa(tunnel.LocalPort()) + "/")
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.Equal(t, "via-tunnel", string(body))

	// EnsureTunnel returns the same tunnel for the same target.
	tunnel2, err := conn.EnsureTunnel(targetAddr)
	require.NoError(t, err)
	require.Same(t, tunnel, tunnel2)

	// Keepalive succeeds against a responsive server.
	time.Sleep(350 * time.Millisecond)
	require.True(t, mgr.IsConnected("host-1"))
	require.Zero(t, disconnected.Load())

	// Server-side drop must be detected and reported, closing the tunnel.
	srv.DropClients()
	select {
	case hostID := <-disconnectedCh:
		require.Equal(t, "host-1", hostID)
	case <-time.After(3 * time.Second):
		t.Fatal("disconnect callback was not invoked")
	}
	require.Eventually(t, func() bool { return !mgr.IsConnected("host-1") }, 2*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool { return tunnel.IsClosed() }, 2*time.Second, 20*time.Millisecond)
	_, err = mgr.GetConnection("host-1")
	require.Error(t, err)

	// Reconnect and disconnect cleanly; intentional disconnect must not fire
	// the unexpected-disconnect callback.
	conn2, err := mgr.Connect(ctx, "host-1")
	require.NoError(t, err)
	require.NotSame(t, conn, conn2)
	tunnel3, err := conn2.EnsureTunnel(targetAddr)
	require.NoError(t, err)
	require.NoError(t, mgr.Disconnect("host-1"))
	require.False(t, mgr.IsConnected("host-1"))
	require.True(t, tunnel3.IsClosed())
	require.Equal(t, int32(1), disconnected.Load())
	require.NoError(t, mgr.Disconnect("host-1"), "disconnect must be idempotent")
	require.Equal(t, int32(2), srv.accepts.Load())
}

func TestConnectRejectsUnknownHostKey(t *testing.T) {
	srv := newTestSSHServer(t, "tester", "secret")
	credsDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(credsDir, "host-1"), []byte("secret"), 0o600))
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, os.WriteFile(khPath, []byte(""), 0o600))

	mgr := NewManager(Config{
		ConnectTimeout: 2 * time.Second, KeepaliveInterval: time.Second, KeepaliveTimeout: time.Second,
		KeepaliveFailures: 1, CommandTimeout: 3 * time.Second, KnownHostsPath: khPath, CredentialsDir: credsDir,
	}, func(ctx context.Context, hostID string) (*HostConfig, error) {
		return &HostConfig{ID: hostID, Host: "127.0.0.1", Port: srv.Port(), Username: "tester", AuthType: "password", AuthRef: "credential:host-1"}, nil
	}, zerolog.Nop())

	_, err := mgr.Connect(context.Background(), "host-1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "unknown host key")
	require.False(t, mgr.IsConnected("host-1"))

	// Wrong password must fail authentication.
	require.NoError(t, os.WriteFile(filepath.Join(credsDir, "host-1"), []byte("wrong"), 0o600))
	_, err = mgr.Connect(context.Background(), "host-1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "handshake")
}
