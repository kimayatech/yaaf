-- What was said in each thread. It is what an agent is told about earlier turns, and what
-- Studio shows as the transcript.
--
-- Threads from before this table only have events, so the first start copies their messages
-- from there. A turn counts from its run.completed event; a failed one has no reply.
DO $$
BEGIN
    IF to_regclass(quote_ident(current_schema()) || '.thread_messages') IS NOT NULL THEN
        RETURN;
    END IF;

    CREATE TABLE thread_messages (
        seq BIGSERIAL PRIMARY KEY,
        thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
        role TEXT NOT NULL,
        content TEXT NOT NULL,
        harness TEXT NOT NULL DEFAULT '',
        model TEXT NOT NULL DEFAULT '',
        created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
    );
    CREATE INDEX idx_thread_messages_thread_seq ON thread_messages(thread_id, seq);

    INSERT INTO thread_messages (thread_id, role, content, harness, model, created_at)
    SELECT thread_id, role, content, harness, model, created_at
    FROM (
        SELECT seq, thread_id, 'user' AS role, payload_json->>'prompt' AS content,
               '' AS harness, '' AS model, created_at
        FROM canonical_events
        WHERE event_type = 'run.started'
        UNION ALL
        SELECT seq, thread_id, 'assistant', payload_json->>'finalText', harness, model, created_at
        FROM canonical_events
        WHERE event_type = 'run.completed'
    ) said
    WHERE content <> ''
    ORDER BY seq;
END
$$;
