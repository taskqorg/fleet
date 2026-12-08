CREATE TABLE publishing_gc_work (
  project_id text NOT NULL,
  provider text NOT NULL,
  host text NOT NULL,
  repo text NOT NULL,
  number bigint NOT NULL,
  id text NOT NULL UNIQUE,
  branch text NOT NULL,
  head_sha text NOT NULL,
  task_id text NOT NULL,
  reason text NOT NULL,
  attempts integer NOT NULL DEFAULT 0,
  next_attempt_at timestamp with time zone NOT NULL DEFAULT now(),
  last_error text,
  created_at timestamp with time zone NOT NULL DEFAULT now(),
  PRIMARY KEY (project_id, provider, host, repo, number)
);

CREATE INDEX publishing_gc_work_due ON publishing_gc_work (next_attempt_at, id);
