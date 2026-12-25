-- Durable control-plane state: workspace members, managed API keys, browser sessions,
-- workspace and SSO settings, pending OIDC logins and run records. Each row is one
-- JSON document addressed by (kind, id), so replicas share sign-ins and history.
CREATE TABLE IF NOT EXISTS control_plane_state (
    kind TEXT NOT NULL,
    id TEXT NOT NULL,
    data JSONB NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (kind, id)
);
CREATE INDEX IF NOT EXISTS idx_control_plane_state_kind_updated ON control_plane_state(kind, updated_at DESC);

CREATE INDEX IF NOT EXISTS idx_audit_created ON audit_logs(created_at);
CREATE INDEX IF NOT EXISTS idx_metering_created ON usage_metering(created_at);
