-- Threads' workspace files, when several control-plane instances share them and no
-- S3 bucket is configured. The key is the thread's id plus ".tar.gz".
CREATE TABLE IF NOT EXISTS workspace_snapshots (
    key TEXT PRIMARY KEY,
    data BYTEA NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
