CREATE TABLE fplan_revision (
    task_id text NOT NULL REFERENCES task(id),
    project_id text NOT NULL,
    revision integer NOT NULL,
    request_id text NOT NULL,
    request jsonb NOT NULL,
    snapshot jsonb NOT NULL,
    recorded_by text NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, revision),
    UNIQUE (task_id, request_id)
);
ALTER TABLE fplan_revision ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
CREATE POLICY project_scope ON fplan_revision FOR ALL TO public
    USING (fleet_visible(project_id)) WITH CHECK (fleet_visible(project_id));

CREATE TABLE fplan_tracker (
    task_id text PRIMARY KEY REFERENCES task(id),
    project_id text NOT NULL,
    binding_id text,
    issue_id text,
    issue_key text,
    created_issue boolean NOT NULL DEFAULT false,
    send_hash text,
    synced_hash text,
    sent_at timestamptz,
    attempts integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    last_error text
);
ALTER TABLE fplan_tracker ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
CREATE POLICY project_scope ON fplan_tracker FOR ALL TO public
    USING (fleet_visible(project_id)) WITH CHECK (fleet_visible(project_id));
