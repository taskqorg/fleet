-- A request can resolve to an existing YouTrack task, so more than one
-- request identity may name the same task. Keep identity separate from state.
CREATE TABLE task_create_request (
    requested_by text NOT NULL,
    request_id bytea NOT NULL,
    request_sha text NOT NULL,
    task_id text NOT NULL REFERENCES task(id) ON DELETE CASCADE,
    PRIMARY KEY (requested_by, request_id)
);

CREATE INDEX task_create_request_task ON task_create_request (task_id);

-- Index the normalized value as a column so PostgreSQL can apply the title
-- equality as an index condition under row-level security.
ALTER TABLE task ADD COLUMN duplicate_anchor text,
    ADD COLUMN normalized_title text GENERATED ALWAYS AS
        (lower(btrim(regexp_replace(title, '[[:space:]]+', ' ', 'g')))) STORED;

CREATE INDEX task_open_title_created ON task
    (project_id, normalized_title, created_at, seq)
    WHERE tombstoned_at IS NULL AND state IN ('queued', 'in_progress', 'waiting', 'paused');

CREATE INDEX task_duplicate_anchor ON task (duplicate_anchor) WHERE duplicate_anchor IS NOT NULL;
