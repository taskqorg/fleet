CREATE TABLE live_execution_hour (
  hour timestamptz PRIMARY KEY,
  prepared_at timestamptz,
  version integer NOT NULL
);

CREATE TABLE live_execution_hour_scope (
  hour timestamptz NOT NULL REFERENCES live_execution_hour(hour) ON DELETE CASCADE,
  project_id text NOT NULL,
  metric text NOT NULL,
  samples bigint NOT NULL,
  revision text NOT NULL,
  PRIMARY KEY (hour, project_id, metric)
);

-- Each source transaction appends its own intent. The rebuild deletes only
-- intents visible to the same snapshot that it reads the execution facts from.
CREATE TABLE live_execution_hour_dirty (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  hour timestamptz NOT NULL,
  project_id text NOT NULL,
  recorded_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX live_execution_hour_dirty_hour ON live_execution_hour_dirty(hour);

CREATE VIEW live_execution_clock_fact WITH (security_invoker = true) AS
SELECT id, project_id, started_at AS at, 'executions_started'::text AS metric
FROM execution WHERE kind = 'agent_run' AND started_at IS NOT NULL
  AND tombstoned_at IS NULL AND system_actor IS NULL
UNION ALL
SELECT id, project_id, ended_at AS at, 'executions_failed'::text AS metric
FROM execution WHERE kind = 'agent_run' AND state = 'failed' AND ended_at IS NOT NULL
  AND tombstoned_at IS NULL AND system_actor IS NULL;
