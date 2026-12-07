CREATE TABLE forge_retirement (
  id text PRIMARY KEY,
  project_id text NOT NULL,
  request_id text NOT NULL,
  provider text NOT NULL,
  forge_host text NOT NULL,
  repo text NOT NULL,
  repo_id text NOT NULL,
  provider_repository_id bigint NOT NULL,
  request_number bigint NOT NULL,
  source_ref text NOT NULL,
  base_ref text NOT NULL,
  branch_prefix text NOT NULL,
  expected_head_sha text NOT NULL,
  directed_by text NOT NULL,
  closing_comment text,
  command_id text REFERENCES command(id) ON DELETE SET NULL,
  state text NOT NULL CHECK (state IN ('closing', 'closed', 'blocked', 'done')),
  closed_at text,
  closed_by text,
  blocked_reason text,
  attempts integer NOT NULL DEFAULT 0,
  next_attempt_at timestamptz NOT NULL DEFAULT now(),
  last_error text,
  deleted_at timestamptz,
  UNIQUE (project_id, request_id),
  CHECK ((closed_at IS NULL) = (closed_by IS NULL)),
  CHECK (state NOT IN ('closed', 'done') OR closed_at IS NOT NULL)
);

CREATE UNIQUE INDEX forge_retirement_active_target ON forge_retirement (provider, forge_host, provider_repository_id, request_number)
  WHERE state IN ('closing', 'closed') AND deleted_at IS NULL;

CREATE INDEX forge_retirement_due ON forge_retirement (next_attempt_at, id)
  WHERE state IN ('closing', 'closed') AND deleted_at IS NULL;
