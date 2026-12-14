CREATE TABLE IF NOT EXISTS task_external_live_check (
 id text PRIMARY KEY,
 task_id text NOT NULL REFERENCES task(id) ON DELETE CASCADE,
 project_id text,
 verification_key text NOT NULL,
 matches boolean NOT NULL,
 affirmative boolean NOT NULL,
 checked_by text NOT NULL,
 checked_at timestamptz NOT NULL,
 observed text NOT NULL,
 installed_version text NOT NULL,
 recorded_by text NOT NULL,
 recorded_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS task_external_live_check_task ON task_external_live_check(task_id, checked_at);
