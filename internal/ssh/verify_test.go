package ssh

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	xssh "golang.org/x/crypto/ssh"
)

func TestVerifyPasswordConnectivity(t *testing.T) {
	srv := newTestSSHServer(t, "tester", "secret")
	khPath := writeKnownHosts(t, srv.Addr(), srv.HostKey())
	cfg := Config{ConnectTimeout: 2 * time.Second, KnownHostsPath: khPath}
	ctx := context.Background()

	require.NoError(t, VerifyPasswordConnectivity(ctx, cfg, "127.0.0.1", srv.Port(), "tester", "secret", "", ""))

	// Wrong password must fail and must not leak the password in the error.
	err := VerifyPasswordConnectivity(ctx, cfg, "127.0.0.1", srv.Port(), "tester", "wrong-password-value", "", "")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "wrong-password-value")

	// Wrong username fails authentication.
	err = VerifyPasswordConnectivity(ctx, cfg, "127.0.0.1", srv.Port(), "other", "secret", "", "")
	require.Error(t, err)

	// Pinned host key fingerprint works without known_hosts.
	fp := xssh.FingerprintSHA256(srv.HostKey())
	require.NoError(t, VerifyPasswordConnectivity(ctx, cfg, "127.0.0.1", srv.Port(), "tester", "secret", fp, ""))

	// Wrong pinned fingerprint is rejected.
	otherSigner, _ := genTestKey(t)
	err = VerifyPasswordConnectivity(ctx, cfg, "127.0.0.1", srv.Port(), "tester", "secret", xssh.FingerprintSHA256(otherSigner.PublicKey()), "")
	require.Error(t, err)
	require.Contains(t, err.Error(), "mismatch")

	// Unknown host key is rejected when no known_hosts entry exists.
	emptyKH := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, os.WriteFile(emptyKH, []byte(""), 0o600))
	err = VerifyPasswordConnectivity(ctx, cfg, "127.0.0.1", srv.Port(), "tester", "secret", "", emptyKH)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unknown host key")

	// Missing known_hosts file is rejected.
	err = VerifyPasswordConnectivity(ctx, cfg, "127.0.0.1", srv.Port(), "tester", "secret", "", filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)

	// Input validation.
	require.Error(t, VerifyPasswordConnectivity(ctx, cfg, "", srv.Port(), "tester", "secret", "", ""))
	require.Error(t, VerifyPasswordConnectivity(ctx, cfg, "127.0.0.1", srv.Port(), "", "secret", "", ""))
	require.Error(t, VerifyPasswordConnectivity(ctx, cfg, "127.0.0.1", srv.Port(), "tester", "", "", ""))
	require.Error(t, VerifyPasswordConnectivity(ctx, cfg, "127.0.0.1", 70000, "tester", "secret", "", ""))
}
