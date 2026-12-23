package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"ssh-remote-mcp/internal/runtime"
)

// agentConfig is the remote_tool configuration file format.
type agentConfig struct {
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

func defaultAgentConfig() *agentConfig {
	home, _ := os.UserHomeDir()
	if home == "" {
		home = os.Getenv("HOME")
	}
	base := filepath.Join(home, ".remote_tool")
	return &agentConfig{
		Listen:                "127.0.0.1:18765",
		DataDir:               base,
		TokenFile:             filepath.Join(base, "config", "token"),
		LogFile:               filepath.Join(base, "logs", "agent.log"),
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
}

func loadAgentConfig(path string) (*agentConfig, error) {
	cfg := defaultAgentConfig()
	if path != "" {
		expanded, err := expandHome(path)
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(expanded)
		switch {
		case err == nil:
			if err := yaml.Unmarshal(data, cfg); err != nil {
				return nil, fmt.Errorf("parse config %s: %w", expanded, err)
			}
		case errors.Is(err, fs.ErrNotExist):
			// defaults are used
		default:
			return nil, fmt.Errorf("read config %s: %w", expanded, err)
		}
	}
	if err := cfg.resolve(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *agentConfig) resolve() error {
	var err error
	if c.DataDir, err = expandHome(c.DataDir); err != nil {
		return err
	}
	if c.DataDir, err = filepath.Abs(c.DataDir); err != nil {
		return err
	}
	if c.TokenFile == "" {
		c.TokenFile = filepath.Join(c.DataDir, "config", "token")
	} else if c.TokenFile, err = expandHome(c.TokenFile); err != nil {
		return err
	}
	if !filepath.IsAbs(c.TokenFile) {
		c.TokenFile = filepath.Join(c.DataDir, "config", "token")
	}
	if c.LogFile == "" {
		c.LogFile = filepath.Join(c.DataDir, "logs", "agent.log")
	} else if c.LogFile, err = expandHome(c.LogFile); err != nil {
		return err
	}
	if !filepath.IsAbs(c.LogFile) {
		c.LogFile = filepath.Join(c.DataDir, "logs", "agent.log")
	}
	if strings.TrimSpace(c.Listen) == "" {
		c.Listen = "127.0.0.1:18765"
	}
	if len(c.AllowedRoots) == 0 {
		c.AllowedRoots = []string{"/"}
	}
	if c.TaskRetentionHours <= 0 {
		c.TaskRetentionHours = 168
	}
	if c.MaxRequestBodyBytes <= 0 {
		c.MaxRequestBodyBytes = 8 << 20
	}
	return nil
}

func expandHome(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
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

func (c *agentConfig) runtimeOptions() runtime.Options {
	return runtime.Options{
		DataDir:              c.DataDir,
		AllowedRoots:         c.AllowedRoots,
		MaxConcurrentTools:   c.MaxConcurrentTools,
		MaxConcurrentTasks:   c.MaxConcurrentTasks,
		DefaultToolTimeout:   time.Duration(c.DefaultToolTimeoutMs) * time.Millisecond,
		MaxToolTimeout:       time.Duration(c.MaxToolTimeoutMs) * time.Millisecond,
		DefaultShellTimeout:  time.Duration(c.DefaultShellTimeoutMs) * time.Millisecond,
		MaxShellTimeout:      time.Duration(c.MaxShellTimeoutMs) * time.Millisecond,
		DefaultTaskTimeout:   time.Duration(c.DefaultTaskTimeoutMs) * time.Millisecond,
		MaxTaskTimeout:       time.Duration(c.MaxTaskTimeoutMs) * time.Millisecond,
		DefaultMaxOutputSize: c.DefaultMaxOutputSize,
		MaxOutputSizeCap:     c.MaxOutputSizeCap,
		OutputSegmentSize:    c.OutputSegmentSize,
		MaxOutputReadSize:    c.MaxOutputReadSize,
		MaxTasksRetained:     c.MaxTasksRetained,
		TaskRetention:        time.Duration(c.TaskRetentionHours) * time.Hour,
		KillGrace:            time.Duration(c.KillGraceMs) * time.Millisecond,
	}
}
