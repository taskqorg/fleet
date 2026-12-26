CREATE TABLE delivery_test_report (
  run_id bigint NOT NULL,
  attempt bigint NOT NULL,
  job_id bigint NOT NULL,
  head text NOT NULL,
  pr_number bigint,
  event text NOT NULL,
  runner text NOT NULL,
  conclusion text NOT NULL,
  completed_at timestamptz NOT NULL,
  state text NOT NULL CHECK (state IN ('missing', 'complete', 'partial', 'cancelled', 'reused')),
  artifact_id bigint,
  archive_digest text,
  compressed_report bytea,
  summary jsonb,
  source_run_id bigint,
  source_attempt bigint,
  PRIMARY KEY (run_id, attempt, job_id)
);
CREATE INDEX delivery_test_report_recent_idx ON delivery_test_report (completed_at DESC);
