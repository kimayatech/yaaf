-- The piece of work, and its step, that a job's run is for.
ALTER TABLE background_jobs ADD COLUMN IF NOT EXISTS work_id TEXT NOT NULL DEFAULT '';
ALTER TABLE background_jobs ADD COLUMN IF NOT EXISTS work_step TEXT NOT NULL DEFAULT '';
