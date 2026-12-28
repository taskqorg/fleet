CREATE TABLE telemetry_check_read (
    id text PRIMARY KEY,
    execution_id text NOT NULL,
    project_id text NOT NULL,
    task_id text NOT NULL REFERENCES task(id) ON DELETE CASCADE,
    check_key text NOT NULL,
    observed_at timestamptz NOT NULL,
    facts jsonb NOT NULL,
    sample text
);
CREATE INDEX telemetry_check_read_execution ON telemetry_check_read (execution_id);
CREATE INDEX telemetry_check_read_task ON telemetry_check_read (task_id);
CREATE INDEX telemetry_check_read_sample ON telemetry_check_read (observed_at) WHERE sample IS NOT NULL;
ALTER TABLE telemetry_check_read ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
CREATE POLICY project_scope ON telemetry_check_read FOR ALL USING (fleet_visible(project_id));
