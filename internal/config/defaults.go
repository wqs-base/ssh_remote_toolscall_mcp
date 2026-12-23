package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Environment variables that override configuration values.
const (
	EnvConfig      = "SSH_REMOTE_MCP_CONFIG"
	EnvListen      = "SSH_REMOTE_MCP_LISTEN"
	EnvDataDir     = "SSH_REMOTE_MCP_DATA_DIR"
	EnvLogLevel    = "SSH_REMOTE_MCP_LOG_LEVEL"
	EnvLogFormat   = "SSH_REMOTE_MCP_LOG_FORMAT"
	EnvKnownHosts  = "SSH_REMOTE_MCP_KNOWN_HOSTS"
	EnvBinariesDir = "SSH_REMOTE_MCP_AGENT_BINARIES_DIR"
)

// Load reads the YAML configuration from path (if it exists), applies
// environment overrides and returns the resolved configuration.
func Load(path string) (*Config, *Paths, error) {
	cfg := Default()
	if path == "" {
		path = os.Getenv(EnvConfig)
	}
	if path == "" {
		path = joinPath(userHome(), ".ssh-remote-mcp", "config.yaml")
	}
	expanded, err := ExpandPath(path)
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(expanded)
	switch {
	case err == nil:
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, nil, fmt.Errorf("parse config %s: %w", expanded, err)
		}
	case errors.Is(err, fs.ErrNotExist):
		// defaults are used
	default:
		return nil, nil, fmt.Errorf("read config %s: %w", expanded, err)
	}
	applyEnv(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, nil, err
	}
	paths, err := cfg.Resolve()
	if err != nil {
		return nil, nil, err
	}
	if cfg.Logging.File == "" {
		cfg.Logging.File = paths.LogDir + "/ssh-remote-mcp.log"
	}
	return cfg, paths, nil
}

func applyEnv(cfg *Config) {
	if v := os.Getenv(EnvListen); v != "" {
		cfg.Server.Listen = v
	}
	if v := os.Getenv(EnvDataDir); v != "" {
		cfg.Storage.DataDir = v
	}
	if v := os.Getenv(EnvLogLevel); v != "" {
		cfg.Logging.Level = v
	}
	if v := os.Getenv(EnvLogFormat); v != "" {
		cfg.Logging.Format = v
	}
	if v := os.Getenv(EnvKnownHosts); v != "" {
		cfg.SSH.KnownHostsPath = v
	}
	if v := os.Getenv(EnvBinariesDir); v != "" {
		cfg.Agent.BinariesDir = v
	}
}

// Validate checks invariants of the configuration.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.Server.Listen) == "" {
		return errors.New("server.listen must not be empty")
	}
	if c.SSH.KeepaliveInterval.Std() <= 0 {
		return errors.New("ssh.keepalive_interval must be positive")
	}
	if c.SSH.KeepaliveFailures <= 0 {
		c.SSH.KeepaliveFailures = 3
	}
	if c.Agent.DefaultPort <= 0 || c.Agent.DefaultPort > 65535 {
		return fmt.Errorf("agent.default_port out of range: %d", c.Agent.DefaultPort)
	}
	if c.Agent.HealthEvery.Std() <= 0 {
		c.Agent.HealthEvery = Duration(30 * time.Second)
	}
	if c.Retention.CleanupInterval.Std() <= 0 {
		c.Retention.CleanupInterval = Duration(time.Hour)
	}
	switch strings.ToLower(c.Logging.Format) {
	case "", "text", "json":
	default:
		return fmt.Errorf("unsupported logging.format %q", c.Logging.Format)
	}
	return nil
}

// ExpandPath expands a leading "~" or "~/" to the user's home directory.
func ExpandPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if p == "~" {
		return userHome(), nil
	}
	if strings.HasPrefix(p, "~/") {
		return joinPath(userHome(), p[2:]), nil
	}
	if strings.HasPrefix(p, `~\`) {
		return joinPath(userHome(), p[2:]), nil
	}
	return p, nil
}

func expandMaybeAbs(p, base string) (string, error) {
	p, err := ExpandPath(p)
	if err != nil {
		return "", err
	}
	if !isAbs(p) {
		p = joinPath(base, p)
	}
	return p, nil
}

func userHome() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	return "."
}

func joinPath(elem ...string) string   { return filepath.Join(elem...) }
func absPath(p string) (string, error) { return filepath.Abs(p) }
func isAbs(p string) bool              { return filepath.IsAbs(p) }
func dirOf(p string) string            { return filepath.Dir(p) }

func mkdirAll(path string, perm os.FileMode) error {
	if err := os.MkdirAll(path, perm); err != nil {
		return err
	}
	return os.Chmod(path, perm)
}
