-- A thread's messages are read from the events its turns start and complete with
-- (PostgresStore.ThreadMessages). Without this, that would read every event of the thread.
CREATE INDEX IF NOT EXISTS idx_events_thread_messages ON canonical_events(thread_id, seq)
    WHERE event_type IN ('run.started', 'run.completed');
