CREATE TABLE review_result_work (
    execution_id text PRIMARY KEY REFERENCES execution(id) ON DELETE CASCADE,
    status text NOT NULL,
    artifact_id text,
    delivered_at timestamptz,
    attempts int NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    last_error text
);
CREATE INDEX review_result_due ON review_result_work(next_attempt_at, execution_id) WHERE delivered_at IS NULL;
