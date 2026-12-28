-- Usage is totalled per organization, which a deleted workspace's records still belong
-- to. idle_ms is the part of duration_ms in which a run used no capacity of its own.
ALTER TABLE usage_metering ADD COLUMN IF NOT EXISTS org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_metering ADD COLUMN IF NOT EXISTS idle_ms BIGINT NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_metering_org_created ON usage_metering(org_id, created_at DESC);
