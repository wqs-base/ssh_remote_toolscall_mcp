// Command remote_tool is the Linux agent deployed on remote hosts. It listens
// on loopback only, authenticates every request with a per-host bearer token
// and exposes native tools, synchronous shell execution and asynchronous tasks.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog"

	"ssh-remote-mcp/internal/agentapi"
	"ssh-remote-mcp/internal/runtime"
	"ssh-remote-mcp/internal/storage"
	"ssh-remote-mcp/internal/tools"
	"ssh-remote-mcp/migrations"
	"ssh-remote-mcp/pkg/protocol"
)

func main() {
	var (
		configPath  string
		listenFlag  string
		dataDirFlag string
		showVersion bool
	)
	home, _ := os.UserHomeDir()
	defaultConfig := os.Getenv("REMOTE_TOOL_CONFIG")
	if defaultConfig == "" && home != "" {
		defaultConfig = filepath.Join(home, ".remote_tool", "config", "config.yaml")
	}
	flag.StringVar(&configPath, "config", defaultConfig, "path to config.yaml")
	flag.StringVar(&listenFlag, "listen", "", "override listen address (default 127.0.0.1:18765)")
	flag.StringVar(&dataDirFlag, "data-dir", "", "override data directory")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.Parse()

	if showVersion {
		fmt.Printf("remote_tool %s protocol=%d api=%s\n", protocol.Version, protocol.ProtocolVersion, protocol.APIVersion)
		return
	}
	if err := run(configPath, listenFlag, dataDirFlag); err != nil {
		fmt.Fprintf(os.Stderr, "remote_tool: %v\n", err)
		os.Exit(1)
	}
}

func run(configPath, listenFlag, dataDirFlag string) error {
	cfg, err := loadAgentConfig(configPath)
	if err != nil {
		return err
	}
	if listenFlag != "" {
		cfg.Listen = listenFlag
	}
	if dataDirFlag != "" {
		expanded, err := expandHome(dataDirFlag)
		if err != nil {
			return err
		}
		cfg.DataDir = expanded
		if err := cfg.resolve(); err != nil {
			return err
		}
	}

	for _, dir := range []string{
		cfg.DataDir,
		filepath.Join(cfg.DataDir, "bin"),
		filepath.Join(cfg.DataDir, "config"),
		filepath.Join(cfg.DataDir, "data"),
		filepath.Join(cfg.DataDir, "data", "tasks"),
		filepath.Join(cfg.DataDir, "logs"),
		filepath.Join(cfg.DataDir, "runtime"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create directory %s: %w", dir, err)
		}
		_ = os.Chmod(dir, 0o700)
	}

	// Single instance lock: the lock is held for the lifetime of the process.
	lockPath := filepath.Join(cfg.DataDir, "runtime", "agent.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open lock file: %w", err)
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lockFile.Close()
		return errors.New("another remote_tool instance is already running for this data directory")
	}
	defer func() {
		_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
		_ = lockFile.Close()
	}()

	pidPath := filepath.Join(cfg.DataDir, "runtime", "agent.pid")
	pidText := strconv.Itoa(os.Getpid()) + "\n"
	if err := os.WriteFile(pidPath, []byte(pidText), 0o600); err != nil {
		return fmt.Errorf("write pid file: %w", err)
	}
	defer removePIDFile(pidPath, os.Getpid())

	token, err := readToken(cfg.TokenFile)
	if err != nil {
		return err
	}

	logger, closeLog, err := buildLogger(cfg)
	if err != nil {
		return err
	}
	defer closeLog()

	opts := cfg.runtimeOptions()
	opts.ApplyDefaults()
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "data", "tasks"), 0o700); err != nil {
		return err
	}
	guard, err := runtime.NewPathGuard(opts.AllowedRoots)
	if err != nil {
		return err
	}

	db, err := storage.Open(filepath.Join(cfg.DataDir, "data", "remote_tool.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	migrateCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	if err := db.Migrate(migrateCtx, migrations.FS, "remote"); err != nil {
		cancel()
		return fmt.Errorf("migrate task database: %w", err)
	}
	cancel()

	registry := runtime.NewRegistry()
	if err := tools.RegisterAll(registry, guard); err != nil {
		return err
	}
	executor := runtime.NewExecutor(registry, guard, opts)
	shells := runtime.NewShellExecutor(guard, opts)
	tasks, err := runtime.NewTaskManager(db, guard, opts, logger)
	if err != nil {
		return err
	}
	defer tasks.Close()

	apiServer := agentapi.New(agentapi.Options{
		Token:        token,
		DataDir:      cfg.DataDir,
		Listen:       cfg.Listen,
		MaxBodyBytes: cfg.MaxRequestBodyBytes,
		Runtime:      opts,
	}, registry, executor, shells, tasks, logger)

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Listen, err)
	}
	httpServer := &http.Server{
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	host, _, _ := net.SplitHostPort(ln.Addr().String())
	logger.Info().
		Str("listen", ln.Addr().String()).
		Str("version", protocol.Version).
		Int("pid", os.Getpid()).
		Msg("remote_tool started")
	if host != "127.0.0.1" && host != "::1" && host != "localhost" {
		logger.Warn().Str("listen", ln.Addr().String()).Msg("remote_tool is listening on a non-loopback address")
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	select {
	case sig := <-sigCh:
		logger.Info().Str("signal", sig.String()).Msg("remote_tool shutting down")
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	_ = httpServer.Shutdown(shutdownCtx)
	tasks.Close()
	return nil
}

func readToken(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("read token file %s: %w", path, err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		fmt.Fprintf(os.Stderr, "remote_tool: warning: token file %s is accessible by group/others (mode %04o)\n", path, info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read token file: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", errors.New("token file is empty")
	}
	return token, nil
}

func buildLogger(cfg *agentConfig) (zerolog.Logger, func(), error) {
	level, err := zerolog.ParseLevel(strings.ToLower(cfg.LogLevel))
	if err != nil || level == zerolog.NoLevel {
		level = zerolog.InfoLevel
	}
	var out *os.File
	closeFn := func() {}
	if cfg.LogFile != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.LogFile), 0o700); err != nil {
			return zerolog.Logger{}, nil, err
		}
		f, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return zerolog.Logger{}, nil, fmt.Errorf("open log file: %w", err)
		}
		out = f
		closeFn = func() { _ = f.Close() }
	} else {
		out = os.Stderr
	}
	logger := zerolog.New(out).With().Timestamp().Str("component", "remote_tool").Logger().Level(level)
	return logger, closeFn, nil
}

func removePIDFile(path string, pid int) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	if strings.TrimSpace(string(data)) == strconv.Itoa(pid) {
		_ = os.Remove(path)
	}
}
