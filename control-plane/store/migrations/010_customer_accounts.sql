-- Customer accounts: a workspace can group its end users by the customer of its own that
-- they belong to. An empty account_id is a user without one.
ALTER TABLE threads ADD COLUMN IF NOT EXISTS account_id TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_threads_account ON threads(account_id, end_user_id) WHERE account_id <> '';
ALTER TABLE usage_metering ADD COLUMN IF NOT EXISTS account_id TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_metering_account ON usage_metering(tenant_id, account_id, created_at) WHERE account_id <> '';
ALTER TABLE background_jobs ADD COLUMN IF NOT EXISTS account_id TEXT NOT NULL DEFAULT '';
