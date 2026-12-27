CREATE TABLE external_check_capture (
    execution_id text NOT NULL,
    id text NOT NULL,
    finished boolean NOT NULL,
    project_id text NOT NULL,
    task_id text NOT NULL REFERENCES task(id) ON DELETE CASCADE,
    target_id text NOT NULL,
    grant_generation text NOT NULL,
    host_id text NOT NULL,
    observed_at timestamptz NOT NULL,
    content_hash text CHECK (content_hash ~ '^[a-f0-9]{64}$'),
    facts jsonb NOT NULL,
    PRIMARY KEY (execution_id, id, finished),
    CHECK (finished = (content_hash IS NOT NULL))
);
CREATE INDEX external_check_capture_original ON external_check_capture (execution_id, content_hash) WHERE finished;
CREATE INDEX external_check_capture_task ON external_check_capture (task_id);
ALTER TABLE external_check_capture ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
CREATE POLICY capture_read ON external_check_capture FOR SELECT USING (fleet_visible(project_id));
CREATE POLICY capture_insert ON external_check_capture FOR INSERT WITH CHECK (fleet_visible(project_id));
