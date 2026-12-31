-- The trigger that a job was started by, if an event did.
ALTER TABLE background_jobs ADD COLUMN IF NOT EXISTS trigger_id TEXT NOT NULL DEFAULT '';
