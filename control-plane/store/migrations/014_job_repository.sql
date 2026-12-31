-- The Git repository that a job's run works in, if an event named one.
ALTER TABLE background_jobs ADD COLUMN IF NOT EXISTS repository TEXT NOT NULL DEFAULT '';
