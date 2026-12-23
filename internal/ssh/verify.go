package ssh

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	xssh "golang.org/x/crypto/ssh"
)

// VerifyPasswordConnectivity performs a full SSH handshake with password
// authentication and strict host key verification, then closes the connection.
// It is used by the credential management subcommand to verify that a password
// is usable before the credential is stored. Errors never include the password.
func VerifyPasswordConnectivity(ctx context.Context, cfg Config, host string, port int, username, password, hostKeyFingerprint, knownHostsPath string) error {
	host = strings.TrimSpace(host)
	username = strings.TrimSpace(username)
	if host == "" {
		return errors.New("host is required")
	}
	if strings.ContainsAny(host, " \t\r\n/") {
		return fmt.Errorf("invalid host %q", host)
	}
	if username == "" {
		return errors.New("username is required")
	}
	if password == "" {
		return errors.New("password is empty")
	}
	if port == 0 {
		port = 22
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("port out of range: %d", port)
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 10 * time.Second
	}
	if knownHostsPath == "" {
		knownHostsPath = cfg.KnownHostsPath
	}
	hc := &HostConfig{
		Host:               host,
		Port:               port,
		Username:           username,
		AuthType:           "password",
		HostKeyFingerprint: hostKeyFingerprint,
	}
	callback, err := hostKeyCallback(hc, knownHostsPath)
	if err != nil {
		return err
	}
	clientCfg := &xssh.ClientConfig{
		User:            username,
		Auth:            []xssh.AuthMethod{xssh.Password(password)},
		HostKeyCallback: callback,
		Timeout:         cfg.ConnectTimeout,
		ClientVersion:   "SSH-2.0-ssh-remote-mcp",
	}
	if strings.TrimSpace(hostKeyFingerprint) == "" && knownHostsPath != "" {
		if khPath, err := expandHome(knownHostsPath); err == nil {
			if algos := knownHostKeyAlgorithms(khPath, host, port); len(algos) > 0 {
				clientCfg.HostKeyAlgorithms = algos
			}
		}
	}

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	dialer := net.Dialer{Timeout: cfg.ConnectTimeout}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("dial %s: %w", addr, err)
	}
	deadline := time.Now().Add(cfg.ConnectTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = rawConn.SetDeadline(deadline)

	handshakeDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = rawConn.Close()
		case <-handshakeDone:
		}
	}()
	sshConn, chans, reqs, err := xssh.NewClientConn(rawConn, addr, clientCfg)
	close(handshakeDone)
	if err != nil {
		_ = rawConn.Close()
		if ctx.Err() != nil {
			return fmt.Errorf("ssh handshake with %s failed: %w", addr, ctx.Err())
		}
		return fmt.Errorf("ssh handshake with %s failed: %w", addr, err)
	}
	_ = rawConn.SetDeadline(time.Time{})
	client := xssh.NewClient(sshConn, chans, reqs)
	_ = client.Close()
	return nil
}
