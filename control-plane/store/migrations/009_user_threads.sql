-- An end user's own list of conversations: threads that another agent or a schedule
-- started for them are internal, and the list reads only the user's rows.
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = current_schema() AND table_name = 'threads' AND column_name = 'internal'
    ) THEN
        -- Read the events before the ALTER locks the table.
        CREATE TEMP TABLE delegated_threads ON COMMIT DROP AS
            SELECT DISTINCT payload_json->>'childThreadId' AS id FROM canonical_events
            WHERE event_type = 'subagent.event' AND payload_json->>'childThreadId' IS NOT NULL;
        ALTER TABLE threads ADD COLUMN internal BOOLEAN NOT NULL DEFAULT FALSE;
        UPDATE threads SET internal = TRUE FROM delegated_threads d WHERE threads.id = d.id;
    END IF;
END $$;
CREATE INDEX IF NOT EXISTS idx_threads_user_updated ON threads(end_user_id, updated_at DESC);
