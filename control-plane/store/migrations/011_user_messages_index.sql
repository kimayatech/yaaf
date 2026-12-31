-- A thread's messages now include what its user said during a long-running run. This replaces
-- the index from 008.
CREATE INDEX IF NOT EXISTS idx_events_said_in_thread ON canonical_events(thread_id, seq)
    WHERE event_type IN ('run.started', 'run.completed', 'message.user');
DROP INDEX IF EXISTS idx_events_thread_messages;
