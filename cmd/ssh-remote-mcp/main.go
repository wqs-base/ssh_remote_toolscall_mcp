// Command ssh-remote-mcp is the local MCP server. It manages SSH hosts,
// deploys remote_tool, opens SSH tunnels and exposes MCP tools over Streamable
// HTTP plus a local management REST API.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"ssh-remote-mcp/internal/app"
	"ssh-remote-mcp/internal/config"
	"ssh-remote-mcp/pkg/protocol"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "credential" {
		os.Exit(runCredentialCommand(os.Args[2:]))
	}

	var (
		configPath  string
		listenFlag  string
		dataDirFlag string
		logLevel    string
		showVersion bool
	)
	flag.StringVar(&configPath, "config", "", "path to config.yaml (default ~/.ssh-remote-mcp/config.yaml or $SSH_REMOTE_MCP_CONFIG)")
	flag.StringVar(&listenFlag, "listen", "", "override listen address (default 127.0.0.1:8899)")
	flag.StringVar(&dataDirFlag, "data-dir", "", "override data directory")
	flag.StringVar(&logLevel, "log-level", "", "override log level (debug, info, warn, error)")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.Usage = func() {
		out := flag.CommandLine.Output()
		fmt.Fprintln(out, "Usage:")
		fmt.Fprintln(out, "  ssh-remote-mcp [flags]                 start the local MCP server")
		fmt.Fprintln(out, "  ssh-remote-mcp credential <command>    manage local SSH credentials")
		fmt.Fprintln(out)
		fmt.Fprintln(out, "Credential commands: set, import, remove, list (see 'ssh-remote-mcp credential --help').")
		fmt.Fprintln(out)
		fmt.Fprintln(out, "Server flags:")
		flag.PrintDefaults()
	}
	flag.Parse()

	if showVersion {
		fmt.Printf("ssh-remote-mcp %s protocol=%d api=%s\n", protocol.Version, protocol.ProtocolVersion, protocol.APIVersion)
		return
	}
	if listenFlag != "" {
		_ = os.Setenv(config.EnvListen, listenFlag)
	}
	if dataDirFlag != "" {
		_ = os.Setenv(config.EnvDataDir, dataDirFlag)
	}
	if logLevel != "" {
		_ = os.Setenv(config.EnvLogLevel, logLevel)
	}

	cfg, paths, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ssh-remote-mcp: %v\n", err)
		os.Exit(1)
	}
	application, err := app.New(cfg, paths)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ssh-remote-mcp: %v\n", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := application.Run(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "ssh-remote-mcp: %v\n", err)
		os.Exit(1)
	}
}
