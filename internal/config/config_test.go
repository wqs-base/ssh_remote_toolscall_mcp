package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDefaultsAndResolve(t *testing.T) {
	cfg := Default()
	require.Equal(t, "127.0.0.1:8899", cfg.Server.Listen)
	require.Equal(t, 18765, cfg.Agent.DefaultPort)
	require.Equal(t, 15*time.Second, cfg.SSH.KeepaliveInterval.Std())
	require.NoError(t, cfg.Validate())

	paths, err := cfg.Resolve()
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(paths.DataDir))
	require.Equal(t, filepath.Join(paths.DataDir, "data.db"), paths.DBPath)
	require.Equal(t, filepath.Join(paths.DataDir, "credentials"), paths.CredDir)
	require.Equal(t, filepath.Join(paths.DataDir, "tokens"), paths.TokensDir)
	require.NoError(t, paths.EnsureDirs())
	info, err := os.Stat(paths.CredDir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}

func TestLoadYAMLAndEnvOverride(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `
server:
  listen: "127.0.0.1:9999"
  shutdown_timeout: 5s
storage:
  data_dir: "` + filepath.ToSlash(dir) + `/data"
logging:
  level: "debug"
  format: "json"
ssh:
  connect_timeout: 3s
  keepalive_interval: 1s
  keepalive_failures: 2
  known_hosts_path: "` + filepath.ToSlash(dir) + `/known_hosts"
agent:
  binaries_dir: "` + filepath.ToSlash(dir) + `/bins"
  start_timeout: 4s
retention:
  operations_days: 3
  connections_days: 2
  cleanup_interval: 30m
`
	require.NoError(t, os.WriteFile(cfgPath, []byte(content), 0o600))
	t.Setenv(EnvListen, "127.0.0.1:7777")
	t.Setenv(EnvLogLevel, "warn")

	cfg, paths, err := Load(cfgPath)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:7777", cfg.Server.Listen, "env must override file")
	require.Equal(t, "warn", cfg.Logging.Level)
	require.Equal(t, "json", cfg.Logging.Format)
	require.Equal(t, 5*time.Second, cfg.Server.ShutdownTimeout.Std())
	require.Equal(t, 3*time.Second, cfg.SSH.ConnectTimeout.Std())
	require.Equal(t, 1*time.Second, cfg.SSH.KeepaliveInterval.Std())
	require.Equal(t, 2, cfg.SSH.KeepaliveFailures)
	require.Equal(t, 4*time.Second, cfg.Agent.StartTimeout.Std())
	require.Equal(t, 3, cfg.Retention.OperationsDays)
	require.Equal(t, 30*time.Minute, cfg.Retention.CleanupInterval.Std())
	require.Equal(t, filepath.Join(dir, "data"), paths.DataDir)
	require.Equal(t, filepath.Join(dir, "data", "logs"), paths.LogDir)
	require.Equal(t, filepath.Join(dir, "data", "tokens"), paths.TokensDir)
}

func TestLoadMissingFileUsesDefaults(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "d")
	t.Setenv(EnvDataDir, dataDir)
	cfg, paths, err := Load(filepath.Join(t.TempDir(), "does-not-exist.yaml"))
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:8899", cfg.Server.Listen)
	require.Equal(t, dataDir, paths.DataDir)
	require.Equal(t, filepath.Join(dataDir, "data.db"), paths.DBPath)
	require.Equal(t, filepath.Join(dataDir, "logs", "ssh-remote-mcp.log"), cfg.Logging.File)
}

func TestInvalidConfigRejected(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "bad.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("ssh:\n  connect_timeout: not-a-duration\n"), 0o600))
	_, _, err := Load(cfgPath)
	require.Error(t, err)

	cfg := Default()
	cfg.Server.Listen = ""
	require.Error(t, cfg.Validate())

	cfg = Default()
	cfg.Agent.DefaultPort = 70000
	require.Error(t, cfg.Validate())

	cfg = Default()
	cfg.Logging.Format = "xml"
	require.Error(t, cfg.Validate())
}

func TestExpandPath(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	p, err := ExpandPath("~/x")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, "x"), p)
	p, err = ExpandPath("~")
	require.NoError(t, err)
	require.Equal(t, home, p)
	p, err = ExpandPath("/abs")
	require.NoError(t, err)
	require.Equal(t, "/abs", p)
}
