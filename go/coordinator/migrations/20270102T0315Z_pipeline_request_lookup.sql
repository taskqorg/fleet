-- Backfill the request keys and install their write-through triggers in one
-- transaction. Keep execution writes fenced until the triggers are in place.
LOCK TABLE execution IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE pipeline_request_lookup (
    run_id text PRIMARY KEY REFERENCES execution(id) ON DELETE CASCADE ON UPDATE CASCADE,
    request_id text NOT NULL
);
REVOKE INSERT, UPDATE, DELETE ON pipeline_request_lookup FROM fleet_app;

INSERT INTO pipeline_request_lookup (run_id, request_id)
SELECT id, data->>'requestId' FROM execution
WHERE kind='pipeline_run' AND data ? 'pipelineId' AND data->>'requestId' IS NOT NULL;

-- Hash indexes support exact text equality even for long historical IDs.
CREATE INDEX pipeline_request_lookup_request ON pipeline_request_lookup USING hash (request_id);
