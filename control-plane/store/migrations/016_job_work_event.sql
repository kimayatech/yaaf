-- What an event is about that a piece of work takes in.
ALTER TABLE background_jobs ADD COLUMN IF NOT EXISTS work_about TEXT NOT NULL DEFAULT '';
ALTER TABLE background_jobs ADD COLUMN IF NOT EXISTS work_title TEXT NOT NULL DEFAULT '';
