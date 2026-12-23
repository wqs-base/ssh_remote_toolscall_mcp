package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestResolveBinary(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(Config{BinariesDir: dir}, zerolog.Nop())

	_, err := mgr.ResolveBinary("linux", "amd64")
	require.Error(t, err)
	require.Contains(t, err.Error(), "remote_tool-linux-amd64")

	amd64 := filepath.Join(dir, "remote_tool-linux-amd64")
	arm64 := filepath.Join(dir, "remote_tool-linux-arm64")
	require.NoError(t, os.WriteFile(amd64, []byte("amd"), 0o755))
	require.NoError(t, os.WriteFile(arm64, []byte("arm"), 0o755))

	got, err := mgr.ResolveBinary("linux", "amd64")
	require.NoError(t, err)
	require.Equal(t, amd64, got)
	got, err = mgr.ResolveBinary("linux", "arm64")
	require.NoError(t, err)
	require.Equal(t, arm64, got)

	// A directory with the expected name is not a valid binary.
	require.NoError(t, os.Remove(arm64))
	require.NoError(t, os.Mkdir(arm64, 0o755))
	_, err = mgr.ResolveBinary("linux", "arm64")
	require.Error(t, err)

	// Relative binaries_dir also resolves against the executable directory,
	// which is the layout used by release packages (exe + dist/remote_tool-*).
	exeDir := t.TempDir()
	distDir := filepath.Join(exeDir, "dist")
	require.NoError(t, os.MkdirAll(distDir, 0o755))
	exeBin := filepath.Join(distDir, "remote_tool-linux-arm64")
	require.NoError(t, os.WriteFile(exeBin, []byte("arm"), 0o755))
	relMgr := NewManager(Config{BinariesDir: "dist"}, zerolog.Nop())
	got, err = relMgr.resolveBinary("linux", "arm64", exeDir)
	require.NoError(t, err)
	require.Equal(t, exeBin, got)

	// Working directory wins when both locations contain the binary.
	cwdDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(cwdDir, "dist"), 0o755))
	cwdBin := filepath.Join(cwdDir, "dist", "remote_tool-linux-arm64")
	require.NoError(t, os.WriteFile(cwdBin, []byte("cwd-arm"), 0o755))
	t.Chdir(cwdDir)
	got, err = relMgr.resolveBinary("linux", "arm64", exeDir)
	require.NoError(t, err)
	require.Equal(t, cwdBin, got)
}

func TestTokenStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tokens")
	store := &tokenStore{dir: dir}

	_, ok := store.read("host-1")
	require.False(t, ok)

	token, err := generateToken()
	require.NoError(t, err)
	require.Len(t, token, 64)
	require.NotEqual(t, token, func() string { t2, _ := generateToken(); return t2 }())

	require.NoError(t, store.write("host-1", token))
	got, ok := store.read("host-1")
	require.True(t, ok)
	require.Equal(t, token, got)

	info, err := os.Stat(filepath.Join(dir, "host-1"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	dirInfo, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

	store.remove("host-1")
	_, ok = store.read("host-1")
	require.False(t, ok)
	store.remove("host-1") // idempotent
}

func TestRenderRemoteConfigAndLayout(t *testing.T) {
	home := "/home/o'brien user"
	l := newLayout(home)
	require.Equal(t, filepath.Join(home, ".remote_tool"), l.Base)
	require.Equal(t, l.Base+"/bin/remote_tool", l.Bin)
	require.Equal(t, l.Base+"/bin/remote_tool.prev", l.Prev)
	require.Equal(t, l.Base+"/config/config.yaml", l.Config)
	require.Equal(t, l.Base+"/config/token", l.Token)
	require.Equal(t, l.Base+"/data/remote_tool.db", l.DB)
	require.Equal(t, l.Base+"/runtime/agent.pid", l.PID)
	require.Equal(t, l.Base+"/runtime/agent.lock", l.Lock)

	raw, err := renderRemoteConfig(l, 18765)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(raw), "# Managed by ssh-remote-mcp"))
	var cfg remoteConfig
	require.NoError(t, yaml.Unmarshal(raw, &cfg))
	require.Equal(t, "127.0.0.1:18765", cfg.Listen)
	require.Equal(t, l.Base, cfg.DataDir)
	require.Equal(t, l.Token, cfg.TokenFile)
	require.Equal(t, l.Log, cfg.LogFile)
	require.Equal(t, []string{"/"}, cfg.AllowedRoots)
	require.Equal(t, 8, cfg.MaxConcurrentTools)
	require.Equal(t, 16, cfg.MaxConcurrentTasks)
	require.Equal(t, int64(64<<20), cfg.MaxOutputSizeCap)

	raw, err = renderRemoteConfig(l, 29999)
	require.NoError(t, err)
	require.Contains(t, string(raw), "127.0.0.1:29999")
}

func TestLaunchCommandDetachesAndQuotesPaths(t *testing.T) {
	home := filepath.Join(t.TempDir(), "o'brien user")
	l := newLayout(home)
	for _, d := range []string{filepath.Dir(l.Bin), filepath.Dir(l.Config), filepath.Dir(l.Log)} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$(dirname \"$0\")/../started.txt\"\n"
	require.NoError(t, os.WriteFile(l.Bin, []byte(script), 0o755))
	require.NoError(t, os.WriteFile(l.Config, []byte("listen: 127.0.0.1:1\n"), 0o600))

	cmd := launchCommand(l)
	require.Contains(t, cmd, "nohup setsid")
	require.Contains(t, cmd, "< /dev/null &")
	require.Contains(t, cmd, "sh -c ")

	// Execute the real launch command locally: it must background the process,
	// return promptly and pass the quoted config path as one argument.
	start := time.Now()
	out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
	require.NoError(t, err, string(out))
	require.Less(t, time.Since(start), 2*time.Second)

	startedFile := filepath.Join(l.Base, "started.txt")
	require.Eventually(t, func() bool {
		_, err := os.Stat(startedFile)
		return err == nil
	}, 2*time.Second, 20*time.Millisecond)
	data, err := os.ReadFile(startedFile)
	require.NoError(t, err)
	require.Contains(t, string(data), "--config")
	require.Contains(t, string(data), l.Config)
}

func TestNewManagerDefaults(t *testing.T) {
	mgr := NewManager(Config{}, zerolog.Nop())
	require.Equal(t, 20*time.Second, mgr.cfg.CommandTimeout)
	require.Equal(t, 15*time.Second, mgr.cfg.StartTimeout)
	require.Equal(t, 5*time.Second, mgr.cfg.StopTimeout)
	require.Equal(t, 3*time.Second, mgr.cfg.HealthTimeout)
	require.Equal(t, 18765, mgr.cfg.DefaultPort)
	require.Equal(t, "0.1.0", ExpectedVersion())
	require.Equal(t, 1, ExpectedProtocolVersion())
}
