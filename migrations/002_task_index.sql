-- Host key pinning is stored alongside the host record so the SSH manager can
-- verify the server key without relying on an unconditional accept callback.
ALTER TABLE hosts ADD COLUMN host_key_fingerprint TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_agents_status ON agents(status);
CREATE INDEX IF NOT EXISTS idx_agents_last_health_at ON agents(last_health_at);
