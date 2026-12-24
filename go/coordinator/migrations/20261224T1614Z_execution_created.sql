-- BotRunRates (queries/problems.sql) reads when every bot run was created, once a minute. That time is in execution.data,
-- large and stored out of line: 13.8k values were loaded for it. This row holds the time alone; the trigger
-- execution_created (schema/) keeps it, and a run without a row is still read from data.
CREATE TABLE execution_created (
 execution_id text PRIMARY KEY REFERENCES execution(id) ON DELETE CASCADE,
 created_at timestamptz NOT NULL
);
INSERT INTO execution_created (execution_id, created_at)
 SELECT id, to_timestamp((data->>'createdAt')::float8 / 1000) FROM execution
 WHERE bot_id IS NOT NULL AND kind = 'agent_run' AND jsonb_typeof(data->'createdAt') = 'number';
