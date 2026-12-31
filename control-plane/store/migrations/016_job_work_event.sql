-- What an event is about that a piece of work takes in.
ALTER TABLE background_jobs ADD COLUMN IF NOT EXISTS work_about TEXT NOT NULL DEFAULT '';
ALTER TABLE background_jobs ADD COLUMN IF NOT EXISTS work_title TEXT NOT NULL DEFAULT '';

-- Pieces of work from before pull requests had a state, and before open work was listed by itself.
UPDATE control_plane_state SET data = data || jsonb_build_object('unfinished', data->>'tenantId')
    WHERE kind = 'agent_work' AND COALESCE(data->>'closed', '') = '' AND NOT data ? 'unfinished';
UPDATE control_plane_state SET data = data || jsonb_build_object(
        'pullRequests', (SELECT jsonb_agg('{"state": "open"}'::jsonb || p) FROM jsonb_array_elements(data->'pullRequests') p),
        'awaitsPulls', data->>'tenantId')
    WHERE kind = 'agent_work' AND COALESCE(data->>'closed', '') <> 'cancelled' AND jsonb_typeof(data->'pullRequests') = 'array'
        AND jsonb_path_exists(data, '$.pullRequests[*] ? (!exists(@.state))');
