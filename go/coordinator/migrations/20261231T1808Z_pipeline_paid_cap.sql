-- Hard maximum paid cap and atomic pre-spend reservation for video-make pipeline_run requests (T-FLT-1975).
CREATE TABLE IF NOT EXISTS pipeline_paid_cap (
  run_id text PRIMARY KEY REFERENCES execution(id) ON DELETE CASCADE,
  project_id text NOT NULL,
  request_id text NOT NULL,
  currency text NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
  cap_micros bigint NOT NULL CHECK (cap_micros >= 0),
  reserved_micros bigint NOT NULL CHECK (reserved_micros >= 0 AND reserved_micros <= cap_micros),
  actual_micros bigint CHECK (actual_micros IS NULL OR actual_micros >= 0),
  known_min_micros bigint NOT NULL DEFAULT 0 CHECK (known_min_micros >= 0),
  status text NOT NULL CHECK (status IN ('reserved', 'finalized', 'unfinalized')),
  reconcile_reason text,
  price_ids jsonb NOT NULL DEFAULT '[]'::jsonb,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  finalized_at timestamptz,
  UNIQUE (project_id, request_id)
);

CREATE INDEX IF NOT EXISTS pipeline_paid_cap_project_request_idx ON pipeline_paid_cap (project_id, request_id);
