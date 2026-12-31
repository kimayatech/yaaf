-- A thread can have Git repositories of its own, in place of its agent's.
ALTER TABLE threads ADD COLUMN IF NOT EXISTS repositories JSONB;
