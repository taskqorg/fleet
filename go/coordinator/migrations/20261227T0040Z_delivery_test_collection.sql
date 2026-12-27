CREATE TABLE delivery_test_scan (
  day timestamptz NOT NULL,
  event text NOT NULL,
  page integer NOT NULL DEFAULT 1,
  checked_at timestamptz,
  PRIMARY KEY (day, event)
);

CREATE TABLE delivery_test_work (
  key text PRIMARY KEY,
  day timestamptz NOT NULL,
  observed_at timestamptz NOT NULL,
  run jsonb NOT NULL,
  attempt bigint NOT NULL,
  pr_number bigint,
  next_attempt_at timestamptz,
  attempts integer NOT NULL DEFAULT 0,
  last_error text
);
CREATE INDEX delivery_test_work_due_idx ON delivery_test_work (next_attempt_at)
WHERE next_attempt_at IS NOT NULL;
