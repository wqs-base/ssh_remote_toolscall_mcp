package ssh

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	xssh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// HostConfig is the SSH connection configuration resolved from the host store.
type HostConfig struct {
	ID                 string
	Host               string
	Port               int
	Username           string
	AuthType           string
	AuthRef            string
	HostKeyFingerprint string
}

var credentialIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ValidCredentialID reports whether id is a safe credential store identifier.
func ValidCredentialID(id string) bool {
	return id != "" && id != "." && id != ".." && credentialIDPattern.MatchString(id)
}

// buildAuthMethods creates SSH auth methods for the configured auth type.
// The returned cleanup function releases resources such as the SSH agent
// connection and must be called when the SSH connection closes.
func buildAuthMethods(hc *HostConfig, credentialsDir string) ([]xssh.AuthMethod, func(), error) {
	noop := func() {}
	switch strings.ToLower(hc.AuthType) {
	case "password":
		secret, err := readSecret(hc.AuthRef, credentialsDir)
		if err != nil {
			return nil, noop, fmt.Errorf("resolve password credential: %w", err)
		}
		password := strings.TrimRight(string(secret), "\r\n")
		if password == "" {
			return nil, noop, fmt.Errorf("password credential for host %s is empty", hc.ID)
		}
		return []xssh.AuthMethod{xssh.Password(password)}, noop, nil
	case "key":
		keyBytes, err := readKeyMaterial(hc.AuthRef, credentialsDir)
		if err != nil {
			return nil, noop, fmt.Errorf("resolve private key: %w", err)
		}
		signer, err := xssh.ParsePrivateKey(keyBytes)
		if err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "passphrase") {
				return nil, noop, fmt.Errorf("private key is passphrase-protected, which is not supported; use auth_type=agent: %w", err)
			}
			return nil, noop, fmt.Errorf("parse private key: %w", err)
		}
		return []xssh.AuthMethod{xssh.PublicKeys(signer)}, noop, nil
	case "agent":
		sock := os.Getenv("SSH_AUTH_SOCK")
		if sock == "" {
			return nil, noop, fmt.Errorf("SSH_AUTH_SOCK is not set; auth_type=agent requires a running ssh-agent")
		}
		conn, err := net.Dial("unix", sock)
		if err != nil {
			return nil, noop, fmt.Errorf("connect to ssh-agent: %w", err)
		}
		agentClient := agent.NewClient(conn)
		signers, err := agentClient.Signers()
		if err != nil {
			conn.Close()
			return nil, noop, fmt.Errorf("list ssh-agent keys: %w", err)
		}
		if len(signers) == 0 {
			conn.Close()
			return nil, noop, fmt.Errorf("ssh-agent has no identities")
		}
		cleanup := func() { _ = conn.Close() }
		return []xssh.AuthMethod{xssh.PublicKeys(signers...)}, cleanup, nil
	default:
		return nil, noop, fmt.Errorf("unsupported auth_type %q (supported: password, key, agent)", hc.AuthType)
	}
}

// readSecret resolves a credential reference to its secret bytes. Supported
// references: "credential:<id>" (local credential store), "env:<NAME>" and
// "file:<absolute or ~ path>".
func readSecret(ref, credentialsDir string) ([]byte, error) {
	switch {
	case strings.HasPrefix(ref, "credential:"):
		id := strings.TrimPrefix(ref, "credential:")
		if !credentialIDPattern.MatchString(id) {
			return nil, fmt.Errorf("invalid credential reference %q", ref)
		}
		data, err := os.ReadFile(filepath.Join(credentialsDir, id))
		if err != nil {
			return nil, fmt.Errorf("read credential %q: %w", id, err)
		}
		return data, nil
	case strings.HasPrefix(ref, "env:"):
		name := strings.TrimPrefix(ref, "env:")
		if name == "" {
			return nil, fmt.Errorf("empty environment variable name in auth_ref")
		}
		val, ok := os.LookupEnv(name)
		if !ok || val == "" {
			return nil, fmt.Errorf("environment variable %s is not set or empty", name)
		}
		return []byte(val), nil
	case strings.HasPrefix(ref, "file:"):
		path, err := expandHome(strings.TrimPrefix(ref, "file:"))
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read secret file %s: %w", path, err)
		}
		return data, nil
	default:
		return nil, fmt.Errorf("unsupported auth_ref format (expected credential:<id>, env:<NAME> or file:<path>)")
	}
}

// readKeyMaterial resolves private key PEM bytes. auth_ref may point to a key
// file ("file:<path>", a plain absolute path, "env:<NAME>" holding a path or
// PEM, or "credential:<id>" holding PEM bytes).
func readKeyMaterial(ref, credentialsDir string) ([]byte, error) {
	readPath := func(path string) ([]byte, error) {
		expanded, err := expandHome(path)
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(expanded)
		if err != nil {
			return nil, fmt.Errorf("read private key file %s: %w", expanded, err)
		}
		return data, nil
	}
	isPEM := func(b []byte) bool { return strings.Contains(string(b), "-----BEGIN") }
	switch {
	case strings.HasPrefix(ref, "credential:"):
		return readSecret(ref, credentialsDir)
	case strings.HasPrefix(ref, "env:"):
		name := strings.TrimPrefix(ref, "env:")
		val, ok := os.LookupEnv(name)
		if !ok || val == "" {
			return nil, fmt.Errorf("environment variable %s is not set or empty", name)
		}
		if isPEM([]byte(val)) {
			return []byte(val), nil
		}
		return readPath(val)
	case strings.HasPrefix(ref, "file:"):
		return readPath(strings.TrimPrefix(ref, "file:"))
	case strings.HasPrefix(ref, "/") || strings.HasPrefix(ref, "~/"):
		return readPath(ref)
	default:
		return nil, fmt.Errorf("unsupported key auth_ref format (expected file:<path>, absolute path, env:<NAME> or credential:<id>)")
	}
}

func expandHome(p string) (string, error) {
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

// normalizeFingerprint accepts "SHA256:abc..." or bare base64 and returns the
// canonical SHA256 form.
func normalizeFingerprint(fp string) string {
	fp = strings.TrimSpace(fp)
	if fp == "" {
		return ""
	}
	if !strings.HasPrefix(fp, "SHA256:") {
		fp = "SHA256:" + fp
	}
	return fp
}

// hostKeyCallback returns a strict host key verification callback. It never
// accepts unknown keys unconditionally: either the host config pins a SHA256
// fingerprint or the key must be present in known_hosts.
func hostKeyCallback(hc *HostConfig, knownHostsPath string) (xssh.HostKeyCallback, error) {
	if fp := normalizeFingerprint(hc.HostKeyFingerprint); fp != "" {
		return func(hostname string, remote net.Addr, key xssh.PublicKey) error {
			got := xssh.FingerprintSHA256(key)
			if subtle.ConstantTimeCompare([]byte(got), []byte(fp)) != 1 {
				return fmt.Errorf("host key mismatch for %s: got %s, expected pinned %s", hostname, got, fp)
			}
			return nil
		}, nil
	}
	if knownHostsPath == "" {
		return nil, fmt.Errorf("host key verification is not configured: set ssh.known_hosts_path or host_key_fingerprint")
	}
	expanded, err := expandHome(knownHostsPath)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(expanded); err != nil {
		return nil, fmt.Errorf("known_hosts file %s is not readable: %w; add the host key or set host_key_fingerprint", expanded, err)
	}
	kh, err := knownhosts.New(expanded)
	if err != nil {
		return nil, fmt.Errorf("load known_hosts %s: %w", expanded, err)
	}
	return func(hostname string, remote net.Addr, key xssh.PublicKey) error {
		if err := kh(hostname, remote, key); err != nil {
			fp := xssh.FingerprintSHA256(key)
			var keyErr *knownhosts.KeyError
			if ok := asKeyError(err, &keyErr); ok {
				if len(keyErr.Want) == 0 {
					return fmt.Errorf("unknown host key for %s (fingerprint %s); add it to known_hosts or set host_key_fingerprint", hostname, fp)
				}
				return fmt.Errorf("host key mismatch for %s (got %s); refusing connection", hostname, fp)
			}
			return fmt.Errorf("host key verification failed for %s: %w", hostname, err)
		}
		return nil
	}, nil
}

func asKeyError(err error, target **knownhosts.KeyError) bool {
	return errors.As(err, target)
}
