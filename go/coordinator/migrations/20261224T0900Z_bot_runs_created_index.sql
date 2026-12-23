-- The bot runs page (bot_runs, queries/bots.sql BotRunsList) orders by the run's creation time, read from execution.data:
-- without an index every bot run's data was read and sorted per request (2.4 s over 12.5k runs). The expression is the
-- query's sort key, written the same way (AT TIME ZONE 'UTC' keeps the
-- expression immutable).
CREATE INDEX execution_bot_run_created ON execution (
  ((extract(epoch FROM (coalesce(to_timestamp((data->>'createdAt')::float8 / 1000), started_at, updated_at) AT TIME ZONE 'UTC')) * 1000000)::bigint) DESC,
  id DESC
) WHERE bot_id IS NOT NULL AND kind = 'agent_run' AND tombstoned_at IS NULL;
