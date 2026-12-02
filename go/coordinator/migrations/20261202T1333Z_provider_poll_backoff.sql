CREATE TABLE provider_poll_backoff (
  id text PRIMARY KEY,
  status smallint NOT NULL CHECK (status IN (0, 400, 403, 404)),
  streak smallint NOT NULL CHECK (streak BETWEEN 0 AND 6),
  skip_reason text NOT NULL,
  retry_at timestamptz
);
