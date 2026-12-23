package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"ssh-remote-mcp/internal/ssh"
)

const remoteBaseDirName = ".remote_tool"

// layout describes the remote agent installation paths.
type layout struct {
	Home       string
	Base       string
	Bin        string
	Prev       string
	Config     string
	Token      string
	DataDir    string
	TasksDir   string
	DB         string
	Log        string
	RuntimeDir string
	PID        string
	Lock       string
}

func newLayout(home string) *layout {
	base := ssh.JoinRemote(home, remoteBaseDirName)
	return &layout{
		Home:       home,
		Base:       base,
		Bin:        ssh.JoinRemote(base, "bin", "remote_tool"),
		Prev:       ssh.JoinRemote(base, "bin", "remote_tool.prev"),
		Config:     ssh.JoinRemote(base, "config", "config.yaml"),
		Token:      ssh.JoinRemote(base, "config", "token"),
		DataDir:    ssh.JoinRemote(base, "data"),
		TasksDir:   ssh.JoinRemote(base, "data", "tasks"),
		DB:         ssh.JoinRemote(base, "data", "remote_tool.db"),
		Log:        ssh.JoinRemote(base, "logs", "agent.log"),
		RuntimeDir: ssh.JoinRemote(base, "runtime"),
		PID:        ssh.JoinRemote(base, "runtime", "agent.pid"),
		Lock:       ssh.JoinRemote(base, "runtime", "agent.lock"),
	}
}

func (m *Manager) resolveLayout(ctx context.Context, conn *ssh.Connection) (*layout, error) {
	stdout, stderr, code, err := ssh.ExecCommand(ctx, conn.Client, `sh -c 'printf "%s" "$HOME"'`, m.cfg.CommandTimeout)
	if err != nil {
		return nil, fmt.Errorf("resolve remote home directory: %w", err)
	}
	home := strings.TrimSpace(stdout)
	if code != 0 || home == "" || !strings.HasPrefix(home, "/") {
		return nil, fmt.Errorf("resolve remote home directory: unexpected result (exit %d, stderr %q)", code, strings.TrimSpace(stderr))
	}
	return newLayout(home), nil
}

func (m *Manager) ensureDirs(ctx context.Context, conn *ssh.Connection, l *layout) error {
	for _, dir := range []string{l.Base, ssh.JoinRemote(l.Base, "bin"), ssh.JoinRemote(l.Base, "config"),
		l.DataDir, l.TasksDir, ssh.JoinRemote(l.Base, "logs"), l.RuntimeDir} {
		if err := ssh.SFTPMkdirAll(ctx, conn.Client, dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// ProbePlatform identifies the remote OS and CPU architecture using uname.
func ProbePlatform(ctx context.Context, conn *ssh.Connection, timeout time.Duration) (goos, goarch string, err error) {
	stdout, stderr, code, err := ssh.ExecCommand(ctx, conn.Client, "uname -s && uname -m", timeout)
	if err != nil {
		return "", "", fmt.Errorf("probe remote platform: %w", err)
	}
	if code != 0 {
		return "", "", fmt.Errorf("probe remote platform failed (exit %d): %s", code, strings.TrimSpace(stderr))
	}
	lines := strings.Fields(stdout)
	if len(lines) < 2 {
		return "", "", fmt.Errorf("probe remote platform returned unexpected output %q", strings.TrimSpace(stdout))
	}
	sys := strings.ToLower(lines[0])
	if sys != "linux" {
		return "", "", fmt.Errorf("unsupported remote OS %q: only linux is supported", lines[0])
	}
	switch strings.ToLower(lines[1]) {
	case "x86_64", "amd64":
		return "linux", "amd64", nil
	case "aarch64", "arm64":
		return "linux", "arm64", nil
	default:
		return "linux", "", fmt.Errorf("unsupported remote architecture %q: no remote_tool build available", lines[1])
	}
}

// binaryName returns the release artifact name for a platform.
func binaryName(goos, goarch string) string {
	return fmt.Sprintf("remote_tool-%s-%s", goos, goarch)
}

// ResolveBinary locates the local remote_tool binary for the target platform.
func (m *Manager) ResolveBinary(goos, goarch string) (string, error) {
	exeDir := ""
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}
	return m.resolveBinary(goos, goarch, exeDir)
}

// resolveBinary resolves the agent binary relative to the working directory
// and then the executable directory. The executable directory fallback lets
// release packages keep ssh-remote-mcp(.exe) next to dist/remote_tool-linux-*.
func (m *Manager) resolveBinary(goos, goarch, exeDir string) (string, error) {
	name := binaryName(goos, goarch)
	dir := m.cfg.BinariesDir
	if dir == "" {
		dir = "dist"
	}
	var candidates []string
	if filepath.IsAbs(dir) {
		candidates = append(candidates, filepath.Join(dir, name))
	} else {
		if cwd, err := os.Getwd(); err == nil {
			candidates = append(candidates, filepath.Join(cwd, dir, name))
		}
		if exeDir != "" {
			candidates = append(candidates, filepath.Join(exeDir, dir, name))
		}
	}
	for _, c := range candidates {
		info, err := os.Stat(c)
		if err == nil && info.Mode().IsRegular() {
			return c, nil
		}
	}
	shown := strings.Join(candidates, ", ")
	if shown == "" {
		shown = filepath.Join(dir, name)
	}
	return "", fmt.Errorf("no remote_tool binary for %s/%s found (looked for %s); build it with scripts/build.sh", goos, goarch, shown)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// tokenStore manages per-host agent tokens on the local side. Tokens are kept
// outside SQLite in 0600 files and are never logged.
type tokenStore struct {
	dir string
}

func (s *tokenStore) path(hostID string) string {
	return filepath.Join(s.dir, hostID)
}

func (s *tokenStore) read(hostID string) (string, bool) {
	data, err := os.ReadFile(s.path(hostID))
	if err != nil {
		return "", false
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", false
	}
	return token, true
}

func (s *tokenStore) write(hostID, token string) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	path := s.path(hostID)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(token+"\n"), 0o600); err != nil {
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

func (s *tokenStore) remove(hostID string) {
	_ = os.Remove(s.path(hostID))
}

func generateToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// ensureToken resolves the shared agent token for hostID. Local token store is
// authoritative; a missing local token is fetched from the remote host, and if
// neither exists a new token is generated. It returns the token, whether the
// remote token file must be written, and whether the remote token changed.
func (m *Manager) ensureToken(ctx context.Context, conn *ssh.Connection, l *layout, hostID string) (token string, remoteNeedsWrite bool, err error) {
	store := &tokenStore{dir: m.cfg.TokensDir}
	localToken, hasLocal := store.read(hostID)
	remoteRaw, remoteErr := ssh.SFTPReadFile(ctx, conn.Client, l.Token)
	remoteToken := ""
	if remoteErr == nil {
		remoteToken = strings.TrimSpace(string(remoteRaw))
	}
	if hasLocal {
		token = localToken
		if remoteToken != token {
			remoteNeedsWrite = true
		}
		return token, remoteNeedsWrite, nil
	}
	if remoteToken != "" {
		if err := store.write(hostID, remoteToken); err != nil {
			return "", false, fmt.Errorf("save remote agent token locally: %w", err)
		}
		return remoteToken, false, nil
	}
	token, err = generateToken()
	if err != nil {
		return "", false, fmt.Errorf("generate agent token: %w", err)
	}
	if err := store.write(hostID, token); err != nil {
		return "", false, fmt.Errorf("save agent token: %w", err)
	}
	return token, true, nil
}

// remoteConfig is the config.yaml written to the remote host.
type remoteConfig struct {
	Listen                string   `yaml:"listen"`
	DataDir               string   `yaml:"data_dir"`
	TokenFile             string   `yaml:"token_file"`
	LogFile               string   `yaml:"log_file"`
	LogLevel              string   `yaml:"log_level"`
	AllowedRoots          []string `yaml:"allowed_roots"`
	MaxConcurrentTools    int      `yaml:"max_concurrent_tools"`
	MaxConcurrentTasks    int      `yaml:"max_concurrent_tasks"`
	DefaultToolTimeoutMs  int64    `yaml:"default_tool_timeout_ms"`
	MaxToolTimeoutMs      int64    `yaml:"max_tool_timeout_ms"`
	DefaultShellTimeoutMs int64    `yaml:"default_shell_timeout_ms"`
	MaxShellTimeoutMs     int64    `yaml:"max_shell_timeout_ms"`
	DefaultTaskTimeoutMs  int64    `yaml:"default_task_timeout_ms"`
	MaxTaskTimeoutMs      int64    `yaml:"max_task_timeout_ms"`
	DefaultMaxOutputSize  int64    `yaml:"default_max_output_size"`
	MaxOutputSizeCap      int64    `yaml:"max_output_size_cap"`
	OutputSegmentSize     int64    `yaml:"output_segment_size"`
	MaxOutputReadSize     int64    `yaml:"max_output_read_size"`
	MaxTasksRetained      int      `yaml:"max_tasks_retained"`
	TaskRetentionHours    int      `yaml:"task_retention_hours"`
	KillGraceMs           int64    `yaml:"kill_grace_ms"`
	MaxRequestBodyBytes   int64    `yaml:"max_request_body_bytes"`
}

func renderRemoteConfig(l *layout, port int) ([]byte, error) {
	cfg := remoteConfig{
		Listen:                fmt.Sprintf("127.0.0.1:%d", port),
		DataDir:               l.Base,
		TokenFile:             l.Token,
		LogFile:               l.Log,
		LogLevel:              "info",
		AllowedRoots:          []string{"/"},
		MaxConcurrentTools:    8,
		MaxConcurrentTasks:    16,
		DefaultToolTimeoutMs:  30_000,
		MaxToolTimeoutMs:      300_000,
		DefaultShellTimeoutMs: 30_000,
		MaxShellTimeoutMs:     3_600_000,
		DefaultTaskTimeoutMs:  3_600_000,
		MaxTaskTimeoutMs:      86_400_000,
		DefaultMaxOutputSize:  1 << 20,
		MaxOutputSizeCap:      64 << 20,
		OutputSegmentSize:     1 << 20,
		MaxOutputReadSize:     1 << 20,
		MaxTasksRetained:      500,
		TaskRetentionHours:    168,
		KillGraceMs:           3_000,
		MaxRequestBodyBytes:   8 << 20,
	}
	data, err := yaml.Marshal(&cfg)
	if err != nil {
		return nil, err
	}
	header := "# Managed by ssh-remote-mcp; changes may be overwritten on agent install.\n"
	return append([]byte(header), data...), nil
}

// installBinary uploads localPath to l.Bin, keeping the previous binary at
// l.Prev for rollback. It returns whether a backup was created.
func (m *Manager) installBinary(ctx context.Context, conn *ssh.Connection, l *layout, localPath string) (backedUp bool, err error) {
	exists, err := ssh.SFTPExists(ctx, conn.Client, l.Bin)
	if err != nil {
		return false, fmt.Errorf("check remote binary: %w", err)
	}
	if exists {
		// Move the current binary aside; remove any older backup first.
		_ = m.removeRemote(ctx, conn, l.Prev)
		if err := m.renameRemote(ctx, conn, l.Bin, l.Prev); err != nil {
			return false, fmt.Errorf("backup existing remote_tool binary: %w", err)
		}
		backedUp = true
	}
	f, err := os.Open(localPath)
	if err != nil {
		if backedUp {
			_ = m.renameRemote(ctx, conn, l.Prev, l.Bin)
		}
		return false, fmt.Errorf("open local binary: %w", err)
	}
	defer f.Close()
	if _, err := ssh.SFTPUploadReader(ctx, conn.Client, f, l.Bin, 0o755); err != nil {
		if backedUp {
			_ = m.renameRemote(ctx, conn, l.Prev, l.Bin)
		}
		return false, fmt.Errorf("upload remote_tool binary: %w", err)
	}
	return backedUp, nil
}

// rollbackBinary restores the previous binary.
func (m *Manager) rollbackBinary(ctx context.Context, conn *ssh.Connection, l *layout) error {
	exists, err := ssh.SFTPExists(ctx, conn.Client, l.Prev)
	if err != nil {
		return err
	}
	if !exists {
		return errors.New("no previous binary available for rollback")
	}
	return m.renameRemote(ctx, conn, l.Prev, l.Bin)
}

func (m *Manager) renameRemote(ctx context.Context, conn *ssh.Connection, from, to string) error {
	_, stderr, code, err := ssh.ExecCommand(ctx, conn.Client,
		"mv -f -- "+ssh.ShellQuote(from)+" "+ssh.ShellQuote(to), m.cfg.CommandTimeout)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("mv %s -> %s failed (exit %d): %s", from, to, code, strings.TrimSpace(stderr))
	}
	return nil
}

func (m *Manager) removeRemote(ctx context.Context, conn *ssh.Connection, remotePath string) error {
	_, _, code, err := ssh.ExecCommand(ctx, conn.Client, "rm -f -- "+ssh.ShellQuote(remotePath), m.cfg.CommandTimeout)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("remove %s failed (exit %d)", remotePath, code)
	}
	return nil
}

func (m *Manager) writeConfig(ctx context.Context, conn *ssh.Connection, l *layout, port int) error {
	data, err := renderRemoteConfig(l, port)
	if err != nil {
		return err
	}
	if err := ssh.SFTPWriteFile(ctx, conn.Client, l.Config, data, 0o600, false); err != nil {
		return fmt.Errorf("write agent config: %w", err)
	}
	return nil
}

func (m *Manager) writeToken(ctx context.Context, conn *ssh.Connection, l *layout, token string) error {
	if err := ssh.SFTPWriteFile(ctx, conn.Client, l.Token, []byte(token+"\n"), 0o600, false); err != nil {
		return fmt.Errorf("write agent token: %w", err)
	}
	return nil
}

// remoteBinaryVersion runs `remote_tool --version` over SSH.
func (m *Manager) remoteBinaryVersion(ctx context.Context, conn *ssh.Connection, l *layout) (string, error) {
	stdout, stderr, code, err := ssh.ExecCommand(ctx, conn.Client,
		ssh.ShellQuote(l.Bin)+" --version", m.cfg.CommandTimeout)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("remote_tool --version failed (exit %d): %s", code, strings.TrimSpace(stderr))
	}
	fields := strings.Fields(stdout)
	if len(fields) >= 2 && fields[0] == "remote_tool" {
		return fields[1], nil
	}
	return strings.TrimSpace(stdout), nil
}
