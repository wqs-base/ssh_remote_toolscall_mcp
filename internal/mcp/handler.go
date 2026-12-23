package mcp

import (
	"context"
	"net/http"

	mcpserver "github.com/mark3labs/mcp-go/server"

	"ssh-remote-mcp/internal/mcp/tools"
)

// Server bundles the MCP protocol server with its Streamable HTTP handler.
type Server struct {
	MCP  *mcpserver.MCPServer
	HTTP *mcpserver.StreamableHTTPServer
}

// New builds the MCP server and its Streamable HTTP handler. The transport is
// stateless so clients can POST /mcp directly without server-side sessions.
func New(deps *tools.Deps, cfg Config) *Server {
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 16 << 20
	}
	mcpSrv := NewMCPServer(deps, cfg)
	httpHandler := mcpserver.NewStreamableHTTPServer(
		mcpSrv,
		mcpserver.WithStateLess(true),
		mcpserver.WithMaxRequestBodyBytes(cfg.MaxBodyBytes),
		mcpserver.WithEndpointPath("/mcp"),
	)
	return &Server{MCP: mcpSrv, HTTP: httpHandler}
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.HTTP.ServeHTTP(w, r)
}

// Shutdown releases transport resources.
func (s *Server) Shutdown(ctx context.Context) error {
	if s.HTTP == nil {
		return nil
	}
	return s.HTTP.Shutdown(ctx)
}
