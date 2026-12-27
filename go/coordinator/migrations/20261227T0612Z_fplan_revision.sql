CREATE TABLE fplan_revision (
    task_id text NOT NULL REFERENCES task(id) ON DELETE CASCADE,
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

CREATE TABLE fplan_tracker (
    task_id text PRIMARY KEY REFERENCES task(id) ON DELETE CASCADE,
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
