package config

import "time"

// Duration is a time.Duration that unmarshals from YAML strings such as "10s".
type Duration time.Duration

func (d Duration) Std() time.Duration { return time.Duration(d) }

// Config is the local ssh-remote-mcp server configuration.
type Config struct {
	Server    ServerConfig    `yaml:"server"`
	Storage   StorageConfig   `yaml:"storage"`
	Logging   LoggingConfig   `yaml:"logging"`
	SSH       SSHConfig       `yaml:"ssh"`
	Agent     AgentConfig     `yaml:"agent"`
	Remote    RemoteConfig    `yaml:"remote"`
	Retention RetentionConfig `yaml:"retention"`
}

// ServerConfig controls the local HTTP listener (MCP + management API).
type ServerConfig struct {
	Listen            string   `yaml:"listen"`
	ShutdownTimeout   Duration `yaml:"shutdown_timeout"`
	ReadHeaderTimeout Duration `yaml:"read_header_timeout"`
	MCPMaxBodyBytes   int64    `yaml:"mcp_max_body_bytes"`
}

// StorageConfig controls local data paths.
type StorageConfig struct {
	DataDir string `yaml:"data_dir"`
	DBPath  string `yaml:"db_path"`
}

// LoggingConfig controls structured logging.
type LoggingConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
	File   string `yaml:"file"`
}

// SSHConfig controls SSH connection behaviour and credential references.
type SSHConfig struct {
	ConnectTimeout    Duration `yaml:"connect_timeout"`
	KeepaliveInterval Duration `yaml:"keepalive_interval"`
	KeepaliveTimeout  Duration `yaml:"keepalive_timeout"`
	KeepaliveFailures int      `yaml:"keepalive_failures"`
	CommandTimeout    Duration `yaml:"command_timeout"`
	KnownHostsPath    string   `yaml:"known_hosts_path"`
	CredentialsDir    string   `yaml:"credentials_dir"`
	TokensDir         string   `yaml:"tokens_dir"`
}

// AgentConfig controls remote agent deployment and supervision.
type AgentConfig struct {
	BinariesDir   string   `yaml:"binaries_dir"`
	StartTimeout  Duration `yaml:"start_timeout"`
	StopTimeout   Duration `yaml:"stop_timeout"`
	HealthTimeout Duration `yaml:"health_timeout"`
	HealthEvery   Duration `yaml:"health_interval"`
	DefaultPort   int      `yaml:"default_port"`
}

// RemoteConfig controls HTTP requests made through the SSH tunnel.
type RemoteConfig struct {
	ControlTimeout   Duration `yaml:"control_timeout"`
	RequestTimeout   Duration `yaml:"request_timeout"`
	MaxResponseBytes int64    `yaml:"max_response_bytes"`
}

// RetentionConfig controls pruning of local history tables.
type RetentionConfig struct {
	OperationsDays  int      `yaml:"operations_days"`
	ConnectionsDays int      `yaml:"connections_days"`
	CleanupInterval Duration `yaml:"cleanup_interval"`
}

// Resolved paths derived from the configuration.
type Paths struct {
	DataDir    string
	DBPath     string
	LogDir     string
	RuntimeDir string
	CredDir    string
	TokensDir  string
	LogFile    string
	ConfigFile string
	KnownHosts string
}

// Default returns the built-in configuration with paths based on the user's
// home directory.
func Default() *Config {
	home := userHome()
	base := joinPath(home, ".ssh-remote-mcp")
	return &Config{
		Server: ServerConfig{
			Listen:            "127.0.0.1:8899",
			ShutdownTimeout:   Duration(10 * time.Second),
			ReadHeaderTimeout: Duration(10 * time.Second),
			MCPMaxBodyBytes:   16 << 20,
		},
		Storage: StorageConfig{
			DataDir: base,
		},
		Logging: LoggingConfig{
			Level:  "info",
			Format: "text",
		},
		SSH: SSHConfig{
			ConnectTimeout:    Duration(10 * time.Second),
			KeepaliveInterval: Duration(15 * time.Second),
			KeepaliveTimeout:  Duration(10 * time.Second),
			KeepaliveFailures: 3,
			CommandTimeout:    Duration(20 * time.Second),
			KnownHostsPath:    joinPath(home, ".ssh", "known_hosts"),
		},
		Agent: AgentConfig{
			BinariesDir:   "dist",
			StartTimeout:  Duration(15 * time.Second),
			StopTimeout:   Duration(5 * time.Second),
			HealthTimeout: Duration(3 * time.Second),
			HealthEvery:   Duration(30 * time.Second),
			DefaultPort:   18765,
		},
		Remote: RemoteConfig{
			ControlTimeout:   Duration(20 * time.Second),
			RequestTimeout:   Duration(60 * time.Second),
			MaxResponseBytes: 32 << 20,
		},
		Retention: RetentionConfig{
			OperationsDays:  30,
			ConnectionsDays: 7,
			CleanupInterval: Duration(time.Hour),
		},
	}
}

// Resolve fills derived paths and expands "~" prefixes.
func (c *Config) Resolve() (*Paths, error) {
	if c.Storage.DataDir == "" {
		c.Storage.DataDir = Default().Storage.DataDir
	}
	dataDir, err := ExpandPath(c.Storage.DataDir)
	if err != nil {
		return nil, err
	}
	dataDir, err = absPath(dataDir)
	if err != nil {
		return nil, err
	}
	c.Storage.DataDir = dataDir

	dbPath := c.Storage.DBPath
	if dbPath == "" {
		dbPath = joinPath(dataDir, "data.db")
	} else {
		dbPath, err = ExpandPath(dbPath)
		if err != nil {
			return nil, err
		}
		if !isAbs(dbPath) {
			dbPath = joinPath(dataDir, dbPath)
		}
	}
	c.Storage.DBPath = dbPath

	if c.SSH.CredentialsDir == "" {
		c.SSH.CredentialsDir = joinPath(dataDir, "credentials")
	} else if c.SSH.CredentialsDir, err = expandMaybeAbs(c.SSH.CredentialsDir, dataDir); err != nil {
		return nil, err
	}
	if c.SSH.TokensDir == "" {
		c.SSH.TokensDir = joinPath(dataDir, "tokens")
	} else if c.SSH.TokensDir, err = expandMaybeAbs(c.SSH.TokensDir, dataDir); err != nil {
		return nil, err
	}
	if c.SSH.KnownHostsPath != "" {
		if c.SSH.KnownHostsPath, err = ExpandPath(c.SSH.KnownHostsPath); err != nil {
			return nil, err
		}
	}
	if c.Logging.File != "" {
		if c.Logging.File, err = expandMaybeAbs(c.Logging.File, dataDir); err != nil {
			return nil, err
		}
	}
	p := &Paths{
		DataDir:    dataDir,
		DBPath:     c.Storage.DBPath,
		LogDir:     joinPath(dataDir, "logs"),
		RuntimeDir: joinPath(dataDir, "runtime"),
		CredDir:    c.SSH.CredentialsDir,
		TokensDir:  c.SSH.TokensDir,
		LogFile:    c.Logging.File,
		ConfigFile: joinPath(dataDir, "config.yaml"),
		KnownHosts: c.SSH.KnownHostsPath,
	}
	return p, nil
}

// EnsureDirs creates the data directories with restricted permissions.
func (p *Paths) EnsureDirs() error {
	for _, d := range []string{p.DataDir, p.LogDir, p.RuntimeDir, p.CredDir, p.TokensDir} {
		if d == "" {
			continue
		}
		if err := mkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if p.LogFile != "" {
		if err := mkdirAll(dirOf(p.LogFile), 0o700); err != nil {
			return err
		}
	}
	return nil
}
