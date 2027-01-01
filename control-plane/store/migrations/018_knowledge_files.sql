-- The file that a document's text was read from, so that it isn't read again without need.
ALTER TABLE knowledge_documents ADD COLUMN IF NOT EXISTS file_hash TEXT NOT NULL DEFAULT '';
