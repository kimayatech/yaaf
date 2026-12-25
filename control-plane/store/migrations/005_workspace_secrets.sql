-- Workspace secrets (MCP credentials, model-provider keys, cluster
-- credentials), encrypted by the vault before they reach the database.
CREATE TABLE IF NOT EXISTS workspace_secrets (
    name TEXT PRIMARY KEY,
    ciphertext BYTEA NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
