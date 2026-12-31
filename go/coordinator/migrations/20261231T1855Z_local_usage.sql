-- Daily local Claude and Codex token counts reported by host executors (T-FLT-1982).
CREATE TABLE IF NOT EXISTS local_usage (
  host_id            text        NOT NULL,
  harness            text        NOT NULL CHECK (harness IN ('claude', 'codex')),
  day                text        NOT NULL CHECK (day ~ '^\d{4}-\d{2}-\d{2}$'),
  model              text        NOT NULL,
  input_tokens       bigint      NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
  cache_read_tokens  bigint      NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
  cache_write_tokens bigint      NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
  output_tokens      bigint      NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
  reported_at        timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (host_id, harness, day, model)
);
