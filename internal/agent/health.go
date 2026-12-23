package agent

import (
	"context"
	"fmt"

	"ssh-remote-mcp/internal/remote"
	"ssh-remote-mcp/internal/ssh"
	"ssh-remote-mcp/pkg/protocol"
)

// CheckHealth performs an authenticated health check through the tunnel and
// verifies the agent protocol and API versions.
func (m *Manager) CheckHealth(ctx context.Context, tunnel *ssh.Tunnel, token string) (*protocol.HealthData, error) {
	if tunnel == nil || tunnel.IsClosed() {
		return nil, fmt.Errorf("ssh tunnel is not available")
	}
	return m.checkHealth(ctx, remote.AgentBaseURL(tunnel.LocalPort()), token)
}

func (m *Manager) checkHealth(ctx context.Context, baseURL, token string) (*protocol.HealthData, error) {
	hctx, cancel := context.WithTimeout(ctx, m.cfg.HealthTimeout)
	defer cancel()
	h, err := m.client.Health(hctx, baseURL, token)
	if err != nil {
		return nil, err
	}
	if err := remote.CheckHealth(h); err != nil {
		return nil, err
	}
	return h, nil
}
