-- Current outside-Fleet work is scoped to one task and an exact observed pull request.
CREATE TABLE external_handoff (
 task_id text PRIMARY KEY REFERENCES task(id),
 project_id text NOT NULL,
 execution_id text NOT NULL REFERENCES execution(id),
 provider text NOT NULL,
 host text NOT NULL,
 repository text NOT NULL,
 pull_number bigint NOT NULL CHECK (pull_number > 0),
 branch text NOT NULL,
 head_sha text NOT NULL CHECK (head_sha ~ '^[a-f0-9]{40}$'),
 observed_at timestamptz NOT NULL,
 generation bigint NOT NULL CHECK (generation > 0),
 active boolean NOT NULL,
 updated_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE external_handoff ENABLE ROW LEVEL SECURITY;
ALTER TABLE external_handoff FORCE ROW LEVEL SECURITY;
CREATE POLICY project_scope ON external_handoff USING (fleet_visible(project_id));
-- Receipts are retained independently of the current row to prevent request ID reuse.
CREATE TABLE external_handoff_request (
 project_id text NOT NULL,
 request_id text NOT NULL,
 task_id text NOT NULL REFERENCES task(id),
 payload_sha text NOT NULL CHECK (payload_sha ~ '^[a-f0-9]{64}$'),
 generation bigint NOT NULL CHECK (generation > 0),
 actor text NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (project_id, request_id)
);
ALTER TABLE external_handoff_request ENABLE ROW LEVEL SECURITY;
ALTER TABLE external_handoff_request FORCE ROW LEVEL SECURITY;
CREATE POLICY project_scope ON external_handoff_request USING (fleet_visible(project_id));
