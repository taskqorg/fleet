-- External live-check proof (docs/contracts/task-lifecycle.md, External live-check proof): raw evidence of a check
-- made outside Fleet. Rows are never edited; whether one counts is computed at read by one predicate.
CREATE TABLE IF NOT EXISTS task_live_check_attestation (
  id text PRIMARY KEY,
  task_id text NOT NULL REFERENCES task(id) ON DELETE CASCADE,
  project_id text,
  verification_key text NOT NULL,
  outcome text NOT NULL CHECK (outcome IN ('affirmative', 'partial', 'failed')),
  complete boolean NOT NULL,
  observed text NOT NULL,
  installed_version text NOT NULL,
  checked_at timestamptz,
  recorded_by text NOT NULL,
  recorded_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS task_live_check_attestation_task ON task_live_check_attestation(task_id);
