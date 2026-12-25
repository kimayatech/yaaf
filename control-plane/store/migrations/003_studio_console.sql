-- Studio console: version notes, deployment history, archive/owner.
ALTER TABLE agents ADD COLUMN IF NOT EXISTS archived BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE agents ADD COLUMN IF NOT EXISTS owner TEXT NOT NULL DEFAULT '';

ALTER TABLE agent_versions ADD COLUMN IF NOT EXISTS author TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_versions ADD COLUMN IF NOT EXISTS note TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS agent_deployments (
    id BIGSERIAL PRIMARY KEY,
    agent_id TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    environment TEXT NOT NULL,
    version INT NOT NULL,
    from_version INT NOT NULL DEFAULT 0,
    actor TEXT NOT NULL DEFAULT '',
    note TEXT NOT NULL DEFAULT '',
    deployed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS agent_deployments_agent_idx ON agent_deployments (agent_id, deployed_at);
