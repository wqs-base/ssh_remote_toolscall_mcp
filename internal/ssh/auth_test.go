package ssh

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	xssh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func genTestKey(t *testing.T) (xssh.Signer, []byte) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := xssh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	pemBytes := pem.EncodeToMemory(block)
	signer, err := xssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	return signer, pemBytes
}

func TestReadSecretReferences(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "host-1"), []byte("s3cret\n"), 0o600))
	t.Setenv("SRM_TEST_PASSWORD", "env-secret")

	got, err := readSecret("credential:host-1", dir)
	require.NoError(t, err)
	require.Equal(t, "s3cret\n", string(got))

	got, err = readSecret("env:SRM_TEST_PASSWORD", dir)
	require.NoError(t, err)
	require.Equal(t, "env-secret", string(got))

	secretFile := filepath.Join(t.TempDir(), "pw")
	require.NoError(t, os.WriteFile(secretFile, []byte("file-secret"), 0o600))
	got, err = readSecret("file:"+secretFile, dir)
	require.NoError(t, err)
	require.Equal(t, "file-secret", string(got))

	_, err = readSecret("credential:../escape", dir)
	require.Error(t, err)
	_, err = readSecret("credential:missing", dir)
	require.Error(t, err)
	_, err = readSecret("env:SRM_TEST_UNSET_VAR", dir)
	require.Error(t, err)
	_, err = readSecret("raw-secret", dir)
	require.Error(t, err)
}

func TestBuildAuthMethods(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "h-pass"), []byte("pw\n"), 0o600))

	methods, cleanup, err := buildAuthMethods(&HostConfig{ID: "h-pass", AuthType: "password", AuthRef: "credential:h-pass"}, dir)
	require.NoError(t, err)
	require.Len(t, methods, 1)
	cleanup()

	_, _, err = buildAuthMethods(&HostConfig{ID: "x", AuthType: "password", AuthRef: "credential:missing"}, dir)
	require.Error(t, err)
	_, _, err = buildAuthMethods(&HostConfig{ID: "x", AuthType: "bogus"}, dir)
	require.Error(t, err)

	// Private key from file.
	_, pemBytes := genTestKey(t)
	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	require.NoError(t, os.WriteFile(keyPath, pemBytes, 0o600))
	methods, cleanup, err = buildAuthMethods(&HostConfig{ID: "h-key", AuthType: "key", AuthRef: "file:" + keyPath}, dir)
	require.NoError(t, err)
	require.Len(t, methods, 1)
	cleanup()

	// Private key from credential store.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "h-key2"), pemBytes, 0o600))
	methods, cleanup, err = buildAuthMethods(&HostConfig{ID: "h-key2", AuthType: "key", AuthRef: "credential:h-key2"}, dir)
	require.NoError(t, err)
	require.Len(t, methods, 1)
	cleanup()

	// Invalid key content.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bad-key"), []byte("not a key"), 0o600))
	_, _, err = buildAuthMethods(&HostConfig{ID: "bad-key", AuthType: "key", AuthRef: "credential:bad-key"}, dir)
	require.Error(t, err)

	// Agent without SSH_AUTH_SOCK.
	t.Setenv("SSH_AUTH_SOCK", "")
	_, _, err = buildAuthMethods(&HostConfig{ID: "h-agent", AuthType: "agent"}, dir)
	require.Error(t, err)
	t.Setenv("SSH_AUTH_SOCK", "/nonexistent/agent.sock")
	_, _, err = buildAuthMethods(&HostConfig{ID: "h-agent", AuthType: "agent"}, dir)
	require.Error(t, err)
}

func TestHostKeyCallbacks(t *testing.T) {
	signer, _ := genTestKey(t)
	otherSigner, _ := genTestKey(t)
	fp := xssh.FingerprintSHA256(signer.PublicKey())

	// Pinned fingerprint.
	cb, err := hostKeyCallback(&HostConfig{HostKeyFingerprint: fp}, "")
	require.NoError(t, err)
	addr := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 2222}
	require.NoError(t, cb("example.com:2222", addr, signer.PublicKey()))
	err = cb("example.com:2222", addr, otherSigner.PublicKey())
	require.Error(t, err)
	require.Contains(t, err.Error(), "mismatch")

	// Bare base64 fingerprint is accepted after normalization.
	bare := fp[len("SHA256:"):]
	cb, err = hostKeyCallback(&HostConfig{HostKeyFingerprint: bare}, "")
	require.NoError(t, err)
	require.NoError(t, cb("example.com:2222", addr, signer.PublicKey()))

	// known_hosts based verification.
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	line := knownhosts.Line([]string{knownhosts.Normalize("example.com:2222")}, signer.PublicKey())
	require.NoError(t, os.WriteFile(khPath, []byte(line+"\n"), 0o600))
	cb, err = hostKeyCallback(&HostConfig{}, khPath)
	require.NoError(t, err)
	require.NoError(t, cb("example.com:2222", addr, signer.PublicKey()))
	err = cb("example.com:2222", addr, otherSigner.PublicKey())
	require.Error(t, err)
	require.Contains(t, err.Error(), "mismatch")
	err = cb("other.example.com:2222", addr, signer.PublicKey())
	require.Error(t, err)
	require.Contains(t, err.Error(), "unknown host key")

	// Missing known_hosts file fails configuration instead of accepting keys.
	_, err = hostKeyCallback(&HostConfig{}, filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)
	_, err = hostKeyCallback(&HostConfig{}, "")
	require.Error(t, err)
}

func TestKnownHostKeyAlgorithms(t *testing.T) {
	edSigner, _ := genTestKey(t)
	_, ecdsaPEM := func() (xssh.Signer, []byte) {
		// Reuse ed25519 generator; algorithm names are what matter here.
		return genTestKey(t)
	}()
	_ = ecdsaPEM

	khPath := filepath.Join(t.TempDir(), "known_hosts")
	lines := knownhosts.Line([]string{knownhosts.Normalize("plain.example.com:22")}, edSigner.PublicKey()) + "\n"
	lines += knownhosts.Line([]string{knownhosts.HashHostname("hashed.example.com")}, edSigner.PublicKey()) + "\n"
	lines += knownhosts.Line([]string{knownhosts.Normalize("port.example.com:2222")}, edSigner.PublicKey()) + "\n"
	require.NoError(t, os.WriteFile(khPath, []byte(lines), 0o600))

	require.Equal(t, []string{"ssh-ed25519"}, knownHostKeyAlgorithms(khPath, "plain.example.com", 22))
	require.Equal(t, []string{"ssh-ed25519"}, knownHostKeyAlgorithms(khPath, "hashed.example.com", 22))
	require.Equal(t, []string{"ssh-ed25519"}, knownHostKeyAlgorithms(khPath, "port.example.com", 2222))
	require.Nil(t, knownHostKeyAlgorithms(khPath, "port.example.com", 22))
	require.Nil(t, knownHostKeyAlgorithms(khPath, "unknown.example.com", 22))
	require.Equal(t, []string{"rsa-sha2-512", "rsa-sha2-256", "ssh-rsa"}, algorithmsForKeyType("ssh-rsa"))
}

func TestShellQuote(t *testing.T) {
	require.Equal(t, "''", ShellQuote(""))
	require.Equal(t, "'abc'", ShellQuote("abc"))
	require.Equal(t, `'it'\''s'`, ShellQuote("it's"))
	require.Equal(t, `'a b; rm -rf /'`, ShellQuote("a b; rm -rf /"))
}
