package agent

import "ssh-remote-mcp/pkg/protocol"

// ExpectedVersion returns the remote_tool version matching this local build.
func ExpectedVersion() string { return protocol.Version }

// ExpectedProtocolVersion returns the supported agent protocol version.
func ExpectedProtocolVersion() int { return protocol.ProtocolVersion }
