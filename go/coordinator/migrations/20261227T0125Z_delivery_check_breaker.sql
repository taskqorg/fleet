CREATE TABLE task_delivery_check_breaker (
 task_id text NOT NULL REFERENCES task(id) ON DELETE CASCADE,
 project_id text,
 signature text NOT NULL,
 verification_key text NOT NULL,
 execution_id text NOT NULL,
 window_started_at timestamptz,
 resumed_by text,
 repair_task_id text,
 PRIMARY KEY (task_id,signature)
);
