package host

import "time"

// RuntimeState is the live, in-memory observation of one host. READY is
// derived from the individual conditions rather than persisted.
type RuntimeState struct {
	HostID            string     `json:"host_id"`
	SSHStatus         string     `json:"ssh_status"`
	AgentStatus       string     `json:"agent_status"`
	TunnelReady       bool       `json:"tunnel_ready"`
	HealthCheckPassed bool       `json:"health_check_passed"`
	Ready             bool       `json:"ready"`
	LocalPort         int        `json:"local_port,omitempty"`
	AgentVersion      string     `json:"agent_version,omitempty"`
	AgentPID          int        `json:"agent_pid,omitempty"`
	InstallPath       string     `json:"install_path,omitempty"`
	LastHealthAt      *time.Time `json:"last_health_at,omitempty"`
	ConnectedAt       *time.Time `json:"connected_at,omitempty"`
	LastError         string     `json:"last_error,omitempty"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

// DeriveReady implements the READY predicate from the design document.
func DeriveReady(sshConnected, agentRunning, tunnelReady, healthPassed bool) bool {
	return sshConnected && agentRunning && tunnelReady && healthPassed
}

// Status is the API/MCP view of a host combined with its runtime state.
type Status struct {
	HostID            string     `json:"host_id"`
	Name              string     `json:"name"`
	Host              string     `json:"host"`
	Port              int        `json:"port"`
	Username          string     `json:"username"`
	AuthType          string     `json:"auth_type"`
	RemoteAgentPort   int        `json:"remote_agent_port"`
	AutoConnect       bool       `json:"auto_connect"`
	SSHStatus         string     `json:"ssh_status"`
	SSHConnected      bool       `json:"ssh_connected"`
	AgentStatus       string     `json:"agent_status"`
	TunnelReady       bool       `json:"tunnel_ready"`
	LocalPort         int        `json:"local_port,omitempty"`
	HealthCheckPassed bool       `json:"health_check_passed"`
	Ready             bool       `json:"ready"`
	AgentVersion      string     `json:"agent_version,omitempty"`
	AgentPID          int        `json:"agent_pid,omitempty"`
	InstallPath       string     `json:"install_path,omitempty"`
	LastHealthAt      *time.Time `json:"last_health_at,omitempty"`
	ConnectedAt       *time.Time `json:"connected_at,omitempty"`
	LastError         string     `json:"last_error,omitempty"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

func newRuntimeState(hostID string) RuntimeState {
	return RuntimeState{
		HostID:      hostID,
		SSHStatus:   SSHDisconnected,
		AgentStatus: AgentUnknown,
		UpdatedAt:   time.Now().UTC(),
	}
}

func (s RuntimeState) clone() RuntimeState {
	cp := s
	if s.LastHealthAt != nil {
		t := *s.LastHealthAt
		cp.LastHealthAt = &t
	}
	if s.ConnectedAt != nil {
		t := *s.ConnectedAt
		cp.ConnectedAt = &t
	}
	return cp
}

func buildStatus(h *Host, st RuntimeState) *Status {
	return &Status{
		HostID:            h.ID,
		Name:              h.Name,
		Host:              h.Host,
		Port:              h.Port,
		Username:          h.Username,
		AuthType:          h.AuthType,
		RemoteAgentPort:   h.RemoteAgentPort,
		AutoConnect:       h.AutoConnect,
		SSHStatus:         st.SSHStatus,
		SSHConnected:      st.SSHStatus == SSHConnected,
		AgentStatus:       st.AgentStatus,
		TunnelReady:       st.TunnelReady,
		LocalPort:         st.LocalPort,
		HealthCheckPassed: st.HealthCheckPassed,
		Ready:             st.Ready,
		AgentVersion:      st.AgentVersion,
		AgentPID:          st.AgentPID,
		InstallPath:       st.InstallPath,
		LastHealthAt:      st.LastHealthAt,
		ConnectedAt:       st.ConnectedAt,
		LastError:         st.LastError,
		UpdatedAt:         st.UpdatedAt,
	}
}
