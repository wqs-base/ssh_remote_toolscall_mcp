CREATE TABLE IF NOT EXISTS hosts (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    host TEXT NOT NULL,
    port INTEGER NOT NULL DEFAULT 22,
    username TEXT NOT NULL,
    auth_type TEXT NOT NULL,
    auth_ref TEXT,
    remote_agent_port INTEGER NOT NULL DEFAULT 18765,
    auto_connect INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS agents (
    id TEXT PRIMARY KEY,
    host_id TEXT NOT NULL UNIQUE,
    version TEXT,
    status TEXT NOT NULL DEFAULT 'unknown',
    install_path TEXT,
    last_health_at DATETIME,
    updated_at DATETIME NOT NULL,
    FOREIGN KEY(host_id) REFERENCES hosts(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS connections (
    id TEXT PRIMARY KEY,
    host_id TEXT NOT NULL,
    status TEXT NOT NULL,
    local_port INTEGER,
    connected_at DATETIME,
    disconnected_at DATETIME,
    error TEXT,
    FOREIGN KEY(host_id) REFERENCES hosts(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS operations (
    id TEXT PRIMARY KEY,
    host_id TEXT,
    tool_name TEXT NOT NULL,
    request_id TEXT,
    status TEXT NOT NULL,
    started_at DATETIME NOT NULL,
    duration_ms INTEGER,
    error TEXT,
    FOREIGN KEY(host_id) REFERENCES hosts(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_connections_host_id ON connections(host_id);
CREATE INDEX IF NOT EXISTS idx_operations_host_id ON operations(host_id);
CREATE INDEX IF NOT EXISTS idx_operations_started_at ON operations(started_at);
CREATE INDEX IF NOT EXISTS idx_operations_tool_name ON operations(tool_name);
