package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"ssh-remote-mcp/internal/agent"
	"ssh-remote-mcp/internal/config"
	"ssh-remote-mcp/internal/host"
	mcpserver "ssh-remote-mcp/internal/mcp"
	"ssh-remote-mcp/internal/mcp/tools"
	"ssh-remote-mcp/internal/remote"
	"ssh-remote-mcp/internal/ssh"
	"ssh-remote-mcp/internal/storage"
	"ssh-remote-mcp/migrations"
	"ssh-remote-mcp/pkg/protocol"
)

const (
	defaultToolTimeout  = 30 * time.Second
	defaultShellTimeout = 30 * time.Second
)

// App wires configuration, storage, SSH/agent/host managers, the MCP server
// and the local HTTP API into one process.
type App struct {
	cfg      *config.Config
	paths    *config.Paths
	log      zerolog.Logger
	closeLog func()

	db        *storage.DB
	hostRepo  *storage.HostRepo
	agentRepo *storage.AgentRepo
	connRepo  *storage.ConnectionRepo
	opRepo    *storage.OperationRepo
	opLogger  *storage.OperationLogger

	sshMgr       *ssh.Manager
	agentMgr     *agent.Manager
	remoteClient *remote.Client
	hostMgr      *host.Manager
	mcpServer    *mcpserver.Server

	router     http.Handler
	httpServer *http.Server

	cleanupStop chan struct{}
	cleanupWG   sync.WaitGroup
	cleanupOnce sync.Once
	closeOnce   sync.Once
}

// New constructs the application, opens and migrates the database and starts
// background maintenance goroutines.
func New(cfg *config.Config, paths *config.Paths) (*App, error) {
	if cfg == nil {
		cfg = config.Default()
	}
	if paths == nil {
		var err error
		paths, err = cfg.Resolve()
		if err != nil {
			return nil, err
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := paths.EnsureDirs(); err != nil {
		return nil, fmt.Errorf("create data directories: %w", err)
	}
	logger, closeLog, err := buildLogger(cfg)
	if err != nil {
		return nil, err
	}

	db, err := storage.Open(paths.DBPath)
	if err != nil {
		closeLog()
		return nil, err
	}
	migrateCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	if err := db.Migrate(migrateCtx, migrations.FS, ""); err != nil {
		cancel()
		_ = db.Close()
		closeLog()
		return nil, fmt.Errorf("migrate local database: %w", err)
	}
	cancel()

	hostRepo := storage.NewHostRepo(db)
	agentRepo := storage.NewAgentRepo(db)
	connRepo := storage.NewConnectionRepo(db)
	opRepo := storage.NewOperationRepo(db)
	opLogger := storage.NewOperationLogger(opRepo, 1024)

	sshMgr := ssh.NewManager(ssh.Config{
		ConnectTimeout:    cfg.SSH.ConnectTimeout.Std(),
		KeepaliveInterval: cfg.SSH.KeepaliveInterval.Std(),
		KeepaliveTimeout:  cfg.SSH.KeepaliveTimeout.Std(),
		KeepaliveFailures: cfg.SSH.KeepaliveFailures,
		CommandTimeout:    cfg.SSH.CommandTimeout.Std(),
		KnownHostsPath:    paths.KnownHosts,
		CredentialsDir:    paths.CredDir,
	}, func(ctx context.Context, hostID string) (*ssh.HostConfig, error) {
		h, err := hostRepo.GetByID(ctx, hostID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return nil, fmt.Errorf("host %s: %w", hostID, storage.ErrNotFound)
			}
			return nil, err
		}
		return &ssh.HostConfig{
			ID:                 h.ID,
			Host:               h.Host,
			Port:               h.Port,
			Username:           h.Username,
			AuthType:           h.AuthType,
			AuthRef:            h.AuthRef,
			HostKeyFingerprint: h.HostKeyFingerprint,
		}, nil
	}, logger.With().Str("component", "ssh").Logger())

	agentMgr := agent.NewManager(agent.Config{
		BinariesDir:    cfg.Agent.BinariesDir,
		TokensDir:      paths.TokensDir,
		CommandTimeout: cfg.SSH.CommandTimeout.Std(),
		StartTimeout:   cfg.Agent.StartTimeout.Std(),
		StopTimeout:    cfg.Agent.StopTimeout.Std(),
		HealthTimeout:  cfg.Agent.HealthTimeout.Std(),
		DefaultPort:    cfg.Agent.DefaultPort,
	}, logger.With().Str("component", "agent").Logger())

	remoteClient := remote.NewClient(cfg.Remote.MaxResponseBytes)

	hostMgr := host.NewManager(host.Config{
		TokensDir:        paths.TokensDir,
		CredentialsDir:   paths.CredDir,
		DefaultAgentPort: cfg.Agent.DefaultPort,
		HealthTimeout:    cfg.Agent.HealthTimeout.Std(),
		HealthEvery:      cfg.Agent.HealthEvery.Std(),
		ControlTimeout:   cfg.Remote.ControlTimeout.Std(),
	}, hostRepo, agentRepo, connRepo, sshMgr, agentMgr, remoteClient, logger.With().Str("component", "host").Logger())

	deps := &tools.Deps{
		Hosts:               hostMgr,
		Remote:              remoteClient,
		Ops:                 opLogger,
		Log:                 logger.With().Str("component", "mcp").Logger(),
		ControlTimeout:      cfg.Remote.ControlTimeout.Std(),
		RequestTimeout:      cfg.Remote.RequestTimeout.Std(),
		DefaultToolTimeout:  defaultToolTimeout,
		DefaultShellTimeout: defaultShellTimeout,
	}
	mcpSrv := mcpserver.New(deps, mcpserver.Config{
		Version:      protocol.Version,
		MaxBodyBytes: cfg.Server.MCPMaxBodyBytes,
	})

	a := &App{
		cfg:          cfg,
		paths:        paths,
		log:          logger,
		closeLog:     closeLog,
		db:           db,
		hostRepo:     hostRepo,
		agentRepo:    agentRepo,
		connRepo:     connRepo,
		opRepo:       opRepo,
		opLogger:     opLogger,
		sshMgr:       sshMgr,
		agentMgr:     agentMgr,
		remoteClient: remoteClient,
		hostMgr:      hostMgr,
		mcpServer:    mcpSrv,
	}
	a.router = a.buildRouter()
	a.httpServer = &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           a.router,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout.Std(),
		IdleTimeout:       120 * time.Second,
	}
	a.cleanupHistory()
	a.startCleanupLoop()
	return a, nil
}

// Router exposes the HTTP handler (MCP endpoint + local management API).
func (a *App) Router() http.Handler { return a.router }

// HostManager exposes the host manager (used by tests).
func (a *App) HostManager() *host.Manager { return a.hostMgr }

// Config returns the effective configuration.
func (a *App) Config() *config.Config { return a.cfg }

// Paths returns the resolved paths.
func (a *App) Paths() *config.Paths { return a.paths }

// Run starts the HTTP server, triggers auto-connect and blocks until ctx is
// canceled or the server fails. It then shuts down gracefully.
func (a *App) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", a.cfg.Server.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", a.cfg.Server.Listen, err)
	}
	a.log.Info().
		Str("listen", ln.Addr().String()).
		Str("version", protocol.Version).
		Str("data_dir", a.paths.DataDir).
		Msg("ssh-remote-mcp started")

	errCh := make(chan error, 1)
	go func() {
		err := a.httpServer.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	autoCtx, autoCancel := context.WithCancel(context.Background())
	defer autoCancel()
	go a.hostMgr.AutoConnectHosts(autoCtx)

	var runErr error
	select {
	case <-ctx.Done():
		a.log.Info().Msg("shutdown signal received")
	case err := <-errCh:
		runErr = err
		if err != nil {
			a.log.Error().Err(err).Msg("http server stopped unexpectedly")
		}
	}
	autoCancel()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), a.cfg.Server.ShutdownTimeout.Std())
	defer cancel()
	_ = a.httpServer.Shutdown(shutdownCtx)
	a.Close()
	return runErr
}

// Close releases application resources. It is safe to call more than once and
// does not stop remote agents or their running tasks.
func (a *App) Close() {
	a.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if a.mcpServer != nil {
			_ = a.mcpServer.Shutdown(ctx)
		}
		a.hostMgr.Close()
		a.sshMgr.DisconnectAll()
		a.stopCleanupLoop()
		a.opLogger.Close()
		_ = a.db.Close()
		if a.closeLog != nil {
			a.closeLog()
		}
	})
}

// cleanupHistory prunes expired connection and operation records.
func (a *App) cleanupHistory() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	now := time.Now().UTC()
	if a.cfg.Retention.ConnectionsDays > 0 {
		if n, err := a.connRepo.DeleteOlderThan(ctx, now.AddDate(0, 0, -a.cfg.Retention.ConnectionsDays)); err == nil && n > 0 {
			a.log.Debug().Int64("deleted", n).Msg("pruned old connection records")
		}
	}
	if a.cfg.Retention.OperationsDays > 0 {
		if n, err := a.opRepo.DeleteOlderThan(ctx, now.AddDate(0, 0, -a.cfg.Retention.OperationsDays)); err == nil && n > 0 {
			a.log.Debug().Int64("deleted", n).Msg("pruned old operation records")
		}
	}
}

func (a *App) startCleanupLoop() {
	a.cleanupStop = make(chan struct{})
	a.cleanupWG.Add(1)
	go func() {
		defer a.cleanupWG.Done()
		interval := a.cfg.Retention.CleanupInterval.Std()
		if interval <= 0 {
			interval = time.Hour
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-a.cleanupStop:
				return
			case <-ticker.C:
				a.cleanupHistory()
			}
		}
	}()
}

func (a *App) stopCleanupLoop() {
	a.cleanupOnce.Do(func() {
		if a.cleanupStop != nil {
			close(a.cleanupStop)
		}
	})
	a.cleanupWG.Wait()
}

func buildLogger(cfg *config.Config) (zerolog.Logger, func(), error) {
	level, err := zerolog.ParseLevel(strings.ToLower(cfg.Logging.Level))
	if err != nil || level == zerolog.NoLevel {
		level = zerolog.InfoLevel
	}
	var writers []io.Writer
	writers = append(writers, os.Stderr)
	closeFn := func() {}
	if cfg.Logging.File != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.Logging.File), 0o700); err != nil {
			return zerolog.Logger{}, nil, err
		}
		f, err := os.OpenFile(cfg.Logging.File, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return zerolog.Logger{}, nil, fmt.Errorf("open log file: %w", err)
		}
		writers = append(writers, f)
		closeFn = func() { _ = f.Close() }
	}
	out := io.MultiWriter(writers...)
	var logger zerolog.Logger
	if strings.EqualFold(cfg.Logging.Format, "json") {
		logger = zerolog.New(out).With().Timestamp().Str("component", "ssh-remote-mcp").Logger().Level(level)
	} else {
		cw := zerolog.ConsoleWriter{Out: out, TimeFormat: time.RFC3339, NoColor: true}
		logger = zerolog.New(cw).With().Timestamp().Str("component", "ssh-remote-mcp").Logger().Level(level)
	}
	return logger, closeFn, nil
}
