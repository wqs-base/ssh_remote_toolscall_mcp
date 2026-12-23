package mcp

import (
	mcpserver "github.com/mark3labs/mcp-go/server"

	"ssh-remote-mcp/internal/mcp/tools"
	"ssh-remote-mcp/pkg/protocol"
)

// Config configures the MCP server and its Streamable HTTP transport.
type Config struct {
	Version      string
	MaxBodyBytes int64
}

// NewMCPServer registers the stable MCP tool set on a new MCP server.
func NewMCPServer(deps *tools.Deps, cfg Config) *mcpserver.MCPServer {
	if cfg.Version == "" {
		cfg.Version = protocol.Version
	}
	srv := mcpserver.NewMCPServer(
		"ssh-remote-mcp",
		cfg.Version,
		mcpserver.WithToolCapabilities(false),
		mcpserver.WithRecovery(),
		mcpserver.WithInstructions("SSH Remote MCP: add SSH hosts, connect to deploy and start remote_tool over an SSH tunnel, then run native tools, shell commands and asynchronous tasks on READY hosts."),
	)
	tools.RegisterSSH(srv, deps)
	tools.RegisterRemote(srv, deps)
	tools.RegisterTask(srv, deps)
	return srv
}
