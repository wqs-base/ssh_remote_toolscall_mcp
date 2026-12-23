package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"ssh-remote-mcp/internal/host"
	"ssh-remote-mcp/pkg/protocol"
)

var sshAddHostSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "host_config": {
      "type": "object",
      "properties": {
        "name": {"type": "string", "minLength": 1, "description": "Unique host display name"},
        "host": {"type": "string", "minLength": 1, "description": "SSH host name or IP address"},
        "port": {"type": "integer", "minimum": 1, "maximum": 65535, "default": 22, "description": "SSH port (default 22)"},
        "username": {"type": "string", "minLength": 1, "description": "SSH username"},
        "auth_type": {"type": "string", "enum": ["password", "key", "agent"], "description": "SSH authentication type"},
        "auth_ref": {"type": "string", "description": "Credential reference: credential:<id>, env:<NAME> or file:<path>"},
        "password": {"type": "string", "description": "Password; stored in the local 0600 credential store, never in SQLite"},
        "password_env": {"type": "string", "description": "Name of an environment variable holding the password"},
        "private_key_path": {"type": "string", "description": "Absolute path of an SSH private key on the local machine"},
        "host_key_fingerprint": {"type": "string", "description": "Pinned SHA256 host key fingerprint; when omitted known_hosts is enforced"},
        "remote_agent_port": {"type": "integer", "minimum": 1, "maximum": 65535, "default": 18765, "description": "Remote agent loopback port"},
        "auto_connect": {"type": "boolean", "default": false, "description": "Connect automatically on server start"}
      },
      "required": ["name", "host", "username"],
      "additionalProperties": false
    }
  },
  "required": ["host_config"],
  "additionalProperties": false
}`)

var sshListHostsSchema = json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)

var sshHostIDSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "host_id": {"type": "string", "minLength": 1, "description": "Host ID returned by ssh_add_host"}
  },
  "required": ["host_id"],
  "additionalProperties": false
}`)

// RegisterSSH registers the SSH management MCP tools.
func RegisterSSH(srv *mcpserver.MCPServer, d *Deps) {
	srv.AddTool(newTool("ssh_add_host", "Add an SSH host configuration. Credentials are stored outside SQLite; host keys are verified via known_hosts or a pinned SHA256 fingerprint.", sshAddHostSchema, false, false, false),
		d.wrap("ssh_add_host", d.handleAddHost))
	srv.AddTool(newTool("ssh_list_hosts", "List configured SSH hosts with their live SSH/agent/tunnel/READY status.", sshListHostsSchema, true, false, true),
		d.wrap("ssh_list_hosts", d.handleListHosts))
	srv.AddTool(newTool("ssh_remove_host", "Disconnect and remove an SSH host configuration and its local credential/token files.", sshHostIDSchema, false, true, true),
		d.wrap("ssh_remove_host", d.handleRemoveHost))
	srv.AddTool(newTool("ssh_connect", "Connect to a host, automatically deploy/start remote_tool, open the SSH tunnel and wait until the host is READY.", sshHostIDSchema, false, false, false),
		d.wrap("ssh_connect", d.handleConnect))
	srv.AddTool(newTool("ssh_disconnect", "Close the SSH connection and tunnel for a host. Remote tasks keep running.", sshHostIDSchema, false, false, true),
		d.wrap("ssh_disconnect", d.handleDisconnect))
	srv.AddTool(newTool("ssh_status", "Return the SSH, agent, tunnel and READY status of a host.", sshHostIDSchema, true, false, true),
		d.wrap("ssh_status", d.handleStatus))
}

func (d *Deps) handleAddHost(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	raw, ok, err := optObjectRaw(args, "host_config")
	if err != nil {
		return nil, "", "", err
	}
	if !ok {
		return nil, "", "", protocol.NewAPIError(protocol.CodeInvalidArgument, "argument \"host_config\" is required")
	}
	var in host.AddHostInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, "", "", protocol.NewAPIErrorf(protocol.CodeInvalidArgument, "invalid host_config: %v", err)
	}
	h, err := d.Hosts.AddHost(ctx, in)
	if err != nil {
		return nil, "", "", err
	}
	st, err := d.Hosts.GetStatus(ctx, h.ID)
	if err != nil {
		return nil, "", h.ID, err
	}
	summary := fmt.Sprintf("Added host %s (%s): %s@%s:%d, remote_agent_port=%d, ssh_status=%s",
		h.Name, h.ID, h.Username, h.Host, h.Port, h.RemoteAgentPort, st.SSHStatus)
	return map[string]any{"host": h, "status": st}, summary, h.ID, nil
}

func (d *Deps) handleListHosts(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	statuses, err := d.Hosts.ListHosts(ctx)
	if err != nil {
		return nil, "", "", err
	}
	parts := make([]string, 0, len(statuses))
	for _, st := range statuses {
		state := "not_ready"
		if st.Ready {
			state = "READY"
		}
		parts = append(parts, fmt.Sprintf("%s(%s)=%s", st.Name, st.HostID, state))
	}
	summary := fmt.Sprintf("%d host(s)", len(statuses))
	if len(parts) > 0 {
		summary += ": " + strings.Join(parts, ", ")
	}
	return map[string]any{"hosts": statuses, "total": len(statuses)}, summary, "", nil
}

func (d *Deps) handleRemoveHost(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	if err := d.Hosts.RemoveHost(ctx, hostID); err != nil {
		return nil, "", hostID, err
	}
	return map[string]any{"removed": true, "host_id": hostID}, fmt.Sprintf("Removed host %s", hostID), hostID, nil
}

func (d *Deps) handleConnect(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	st, err := d.Hosts.Connect(cctx, hostID)
	if err != nil {
		return nil, "", hostID, err
	}
	summary := fmt.Sprintf("Host %s is READY: ssh=%s, agent=%s (version %s), tunnel=127.0.0.1:%d, health_check_passed=%v",
		st.Name, st.SSHStatus, st.AgentStatus, st.AgentVersion, st.LocalPort, st.HealthCheckPassed)
	return st, summary, hostID, nil
}

func (d *Deps) handleDisconnect(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	st, err := d.Hosts.Disconnect(ctx, hostID)
	if err != nil {
		return nil, "", hostID, err
	}
	return st, fmt.Sprintf("Host %s disconnected (ssh_status=%s, ready=%v)", st.Name, st.SSHStatus, st.Ready), hostID, nil
}

func (d *Deps) handleStatus(ctx context.Context, req mcpgo.CallToolRequest, args map[string]any) (any, string, string, error) {
	hostID, err := hostIDArg(args)
	if err != nil {
		return nil, "", "", err
	}
	st, err := d.Hosts.GetStatus(ctx, hostID)
	if err != nil {
		return nil, "", hostID, err
	}
	summary := fmt.Sprintf("Host %s: ready=%v, ssh=%s, agent=%s, tunnel_ready=%v, local_port=%d, health_check_passed=%v",
		st.Name, st.Ready, st.SSHStatus, st.AgentStatus, st.TunnelReady, st.LocalPort, st.HealthCheckPassed)
	if st.LastError != "" {
		summary += ", last_error=" + st.LastError
	}
	return st, summary, hostID, nil
}
