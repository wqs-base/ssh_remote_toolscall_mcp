package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	xssh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// cliTestSSHServer is a minimal SSH server that only accepts password
// authentication; it is enough to test the connectivity verification
// performed by the credential subcommand.
type cliTestSSHServer struct {
	ln      net.Listener
	hostKey xssh.Signer
	user    string
	pass    string
	wg      sync.WaitGroup
	mu      sync.Mutex
	conns   []*xssh.ServerConn
	closed  bool
}

func startCLITestSSHServer(t *testing.T, user, pass string) *cliTestSSHServer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := xssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &cliTestSSHServer{ln: ln, hostKey: signer, user: user, pass: pass}
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(s.Close)
	return s
}

func (s *cliTestSSHServer) acceptLoop() {
	defer s.wg.Done()
	cfg := &xssh.ServerConfig{
		ServerVersion: "SSH-2.0-clitest",
		PasswordCallback: func(c xssh.ConnMetadata, pw []byte) (*xssh.Permissions, error) {
			if c.User() == s.user && string(pw) == s.pass {
				return &xssh.Permissions{}, nil
			}
			return nil, errors.New("permission denied")
		},
	}
	cfg.AddHostKey(s.hostKey)
	for {
		raw, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			conn, chans, reqs, err := xssh.NewServerConn(raw, cfg)
			if err != nil {
				_ = raw.Close()
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, conn)
			s.mu.Unlock()
			go xssh.DiscardRequests(reqs)
			for ch := range chans {
				_ = ch.Reject(xssh.UnknownChannelType, "unsupported")
			}
			_ = conn.Close()
		}()
	}
}

func (s *cliTestSSHServer) Port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *cliTestSSHServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	conns := append([]*xssh.ServerConn(nil), s.conns...)
	s.mu.Unlock()
	_ = s.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
	s.wg.Wait()
}

func writeCLITestKnownHosts(t *testing.T, srv *cliTestSSHServer) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "known_hosts")
	line := knownhosts.Line([]string{knownhosts.Normalize(srv.ln.Addr().String())}, srv.hostKey.PublicKey())
	require.NoError(t, os.WriteFile(path, []byte(line+"\n"), 0o600))
	return path
}

func runCLI(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runCredential(args, strings.NewReader(stdin), &stdout, &stderr, false)
	return code, stdout.String(), stderr.String()
}

func baseCredArgs(dataDir, khPath string, srv *cliTestSSHServer) []string {
	return []string{
		"--config", filepath.Join(dataDir, "missing-config.yaml"),
		"--data-dir", dataDir,
		"--known-hosts", khPath,
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(srv.Port()),
		"--username", "tester",
	}
}

func TestCredentialSetVerifiesAndStores(t *testing.T) {
	srv := startCLITestSSHServer(t, "tester", "secret")
	khPath := writeCLITestKnownHosts(t, srv)
	dataDir := t.TempDir()

	// Flags after the positional id must also work.
	args := append([]string{"set", "lab1"}, baseCredArgs(dataDir, khPath, srv)...)
	args = append(args, "--stdin")
	code, out, errOut := runCLI(t, "secret\n", args...)
	require.Equal(t, 0, code, "stderr: %s", errOut)
	require.Contains(t, out, `credential "lab1" saved`)
	require.Contains(t, out, "verified tester@127.0.0.1")
	require.NotContains(t, out, "secret")
	require.NotContains(t, errOut, "secret")

	credPath := filepath.Join(dataDir, "credentials", "lab1")
	data, err := os.ReadFile(credPath)
	require.NoError(t, err)
	require.Equal(t, "secret", string(data))
	if runtime.GOOS != "windows" {
		info, err := os.Stat(credPath)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		dirInfo, err := os.Stat(filepath.Dir(credPath))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())
	}

	// Pinned host key fingerprint works without known_hosts.
	fp := xssh.FingerprintSHA256(srv.hostKey.PublicKey())
	pinArgs := []string{
		"set", "lab-pinned", "--stdin",
		"--config", filepath.Join(dataDir, "missing-config.yaml"),
		"--data-dir", dataDir,
		"--known-hosts", filepath.Join(t.TempDir(), "does-not-exist"),
		"--host", "127.0.0.1", "--port", strconv.Itoa(srv.Port()), "--username", "tester",
		"--host-key-fingerprint", fp,
	}
	code, _, errOut = runCLI(t, "secret\n", pinArgs...)
	require.Equal(t, 0, code, "stderr: %s", errOut)
	pinned, err := os.ReadFile(filepath.Join(dataDir, "credentials", "lab-pinned"))
	require.NoError(t, err)
	require.Equal(t, "secret", string(pinned))
}

func TestCredentialSetFailures(t *testing.T) {
	srv := startCLITestSSHServer(t, "tester", "secret")
	khPath := writeCLITestKnownHosts(t, srv)
	dataDir := t.TempDir()

	// Wrong password: verification fails, no file is written, secret is not echoed.
	args := append([]string{"set", "bad-pass", "--stdin"}, baseCredArgs(dataDir, khPath, srv)...)
	code, out, errOut := runCLI(t, "wrong-pass-value\n", args...)
	require.Equal(t, 1, code)
	require.Empty(t, out)
	require.Contains(t, errOut, "connectivity verification failed")
	require.NotContains(t, errOut, "wrong-pass-value")
	_, err := os.Stat(filepath.Join(dataDir, "credentials", "bad-pass"))
	require.True(t, os.IsNotExist(err))

	// Existing credential is preserved when a failed verification uses the same id.
	okArgs := append([]string{"set", "keep", "--stdin"}, baseCredArgs(dataDir, khPath, srv)...)
	code, _, errOut = runCLI(t, "secret\n", okArgs...)
	require.Equal(t, 0, code, errOut)
	code, _, _ = runCLI(t, "wrong\n", okArgs...)
	require.Equal(t, 1, code)
	data, err := os.ReadFile(filepath.Join(dataDir, "credentials", "keep"))
	require.NoError(t, err)
	require.Equal(t, "secret", string(data))

	// Unknown host key is rejected.
	emptyKH := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, os.WriteFile(emptyKH, nil, 0o600))
	args = append([]string{"set", "unknown-host", "--stdin"}, baseCredArgs(dataDir, emptyKH, srv)...)
	code, _, errOut = runCLI(t, "secret\n", args...)
	require.Equal(t, 1, code)
	require.Contains(t, errOut, "unknown host key")
	_, err = os.Stat(filepath.Join(dataDir, "credentials", "unknown-host"))
	require.True(t, os.IsNotExist(err))

	// Wrong pinned fingerprint is rejected.
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	otherSigner, err := xssh.NewSignerFromKey(otherPriv)
	require.NoError(t, err)
	args = append([]string{"set", "wrong-fp", "--stdin", "--host-key-fingerprint", xssh.FingerprintSHA256(otherSigner.PublicKey())}, baseCredArgs(dataDir, khPath, srv)...)
	code, _, errOut = runCLI(t, "secret\n", args...)
	require.Equal(t, 1, code)
	require.Contains(t, errOut, "mismatch")
	_, err = os.Stat(filepath.Join(dataDir, "credentials", "wrong-fp"))
	require.True(t, os.IsNotExist(err))

	// Invalid id, missing host and empty password fail before storing.
	code, _, _ = runCLI(t, "secret\n", "set", "bad/id", "--stdin", "--data-dir", dataDir)
	require.Equal(t, 2, code)
	code, _, errOut = runCLI(t, "secret\n", "set", "nohost", "--stdin", "--data-dir", dataDir, "--username", "tester")
	require.Equal(t, 2, code)
	require.Contains(t, errOut, "--host")
	args = append([]string{"set", "empty-pass", "--stdin"}, baseCredArgs(dataDir, khPath, srv)...)
	code, _, errOut = runCLI(t, "\n", args...)
	require.Equal(t, 1, code)
	require.Contains(t, errOut, "password is empty")
}

func TestCredentialImport(t *testing.T) {
	srv := startCLITestSSHServer(t, "tester", "secret")
	khPath := writeCLITestKnownHosts(t, srv)
	dataDir := t.TempDir()
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "pw.txt")
	require.NoError(t, os.WriteFile(src, []byte("secret\r\n"), 0o600))

	args := append([]string{"import"}, baseCredArgs(dataDir, khPath, srv)...)
	args = append(args, "labimp", src)
	code, out, errOut := runCLI(t, "", args...)
	require.Equal(t, 0, code, "stderr: %s", errOut)
	require.Contains(t, out, `credential "labimp" saved`)
	require.NotContains(t, out, "secret")

	data, err := os.ReadFile(filepath.Join(dataDir, "credentials", "labimp"))
	require.NoError(t, err)
	require.Equal(t, "secret", string(data))

	// Wrong password in source file: verification fails and nothing is stored.
	badSrc := filepath.Join(srcDir, "bad.txt")
	require.NoError(t, os.WriteFile(badSrc, []byte("bad-secret\n"), 0o600))
	args = append([]string{"import"}, baseCredArgs(dataDir, khPath, srv)...)
	args = append(args, "labbad", badSrc)
	code, _, errOut = runCLI(t, "", args...)
	require.Equal(t, 1, code)
	require.Contains(t, errOut, "connectivity verification failed")
	_, err = os.Stat(filepath.Join(dataDir, "credentials", "labbad"))
	require.True(t, os.IsNotExist(err))

	// Missing source file and missing positional args.
	args = append([]string{"import"}, baseCredArgs(dataDir, khPath, srv)...)
	args = append(args, "labmissing", filepath.Join(srcDir, "missing.txt"))
	code, _, _ = runCLI(t, "", args...)
	require.Equal(t, 1, code)
	code, _, _ = runCLI(t, "", "import", "--data-dir", dataDir)
	require.Equal(t, 2, code)
}

func TestCredentialListRemoveAndHelp(t *testing.T) {
	srv := startCLITestSSHServer(t, "tester", "secret")
	khPath := writeCLITestKnownHosts(t, srv)
	dataDir := t.TempDir()

	code, out, _ := runCLI(t, "", "list", "--data-dir", dataDir)
	require.Equal(t, 0, code)
	require.Contains(t, out, "no credentials")

	for _, id := range []string{"zeta", "alpha"} {
		args := append([]string{"set", id, "--stdin"}, baseCredArgs(dataDir, khPath, srv)...)
		code, _, errOut := runCLI(t, "secret\n", args...)
		require.Equal(t, 0, code, errOut)
	}

	code, out, errOut := runCLI(t, "", "list", "--data-dir", dataDir)
	require.Equal(t, 0, code, errOut)
	require.Equal(t, "alpha\nzeta\n", out)
	require.NotContains(t, out, "secret")

	code, out, errOut = runCLI(t, "", "remove", "alpha", "--data-dir", dataDir)
	require.Equal(t, 0, code, errOut)
	require.Contains(t, out, `credential "alpha" removed`)
	_, err := os.Stat(filepath.Join(dataDir, "credentials", "alpha"))
	require.True(t, os.IsNotExist(err))

	code, _, errOut = runCLI(t, "", "remove", "alpha", "--data-dir", dataDir)
	require.Equal(t, 1, code)
	require.Contains(t, errOut, "not found")

	code, out, _ = runCLI(t, "", "list", "--data-dir", dataDir)
	require.Equal(t, 0, code)
	require.Equal(t, "zeta\n", out)

	code, _, _ = runCLI(t, "", "remove", "../escape", "--data-dir", dataDir)
	require.Equal(t, 2, code)

	code, out, _ = runCLI(t, "", "credential", "--help")
	require.Equal(t, 2, code)
	code, out, _ = runCLI(t, "", "--help")
	require.Equal(t, 0, code)
	require.Contains(t, out, "credential set")
	code, _, errOut = runCLI(t, "", "unknown")
	require.Equal(t, 2, code)
	require.Contains(t, errOut, "unknown subcommand")
}
