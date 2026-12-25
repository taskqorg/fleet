-- name: SilentNativeTurns :many
-- Polls confirm process ownership. Only retained native records advance progress.
SELECT e.id, coalesce(e.project_id, '')::text AS project_id, coalesce(s.bot_id, '')::text AS bot_id
FROM execution e
JOIN host_observation h ON h.id = e.host_id
LEFT JOIN session s ON s.id = e.session_id
WHERE e.kind = 'agent_run' AND e.state = 'running' AND e.observation = 'confirmed'
  AND e.data->>'stopRequested' IS DISTINCT FROM 'true'
  AND e.started_at < @cutoff::timestamptz
  AND h.last_seen_at > now() - interval '5 minutes'
  AND h.payload->'activeExecutions' ? e.id
  AND (sqlc.narg(id)::text IS NULL OR e.id = sqlc.narg(id)::text)
  AND NOT EXISTS (
    SELECT 1 FROM event ev WHERE ev.execution_id = e.id AND ev.updated_at >= @cutoff::timestamptz
      AND fleet_run_activity(ev.type, ev.delta, ev.payload)
  )
  AND NOT EXISTS (
    SELECT 1 FROM closed_delta_identity cd WHERE cd.execution_id = e.id AND coalesce(cd.updated_at, cd.event_at) >= @cutoff::timestamptz
      AND cd.event_type NOT IN ('protocol.write', 'limit_reading', 'steer.result', 'resource.observation')
  )
ORDER BY e.seq;

-- name: BotLaunchOwner :one
-- Serialize the first native work observation with failed-launch settlement for the same bot.
SELECT s.bot_id::text AS bot_id FROM execution e JOIN session s ON s.id = e.session_id
JOIN bot b ON b.id = s.bot_id
WHERE e.id = @id AND e.kind = 'agent_run' AND b.tombstoned_at IS NULL
FOR NO KEY UPDATE OF b;

-- name: HasNativeLaunchWork :one
SELECT EXISTS (
  SELECT 1 FROM event ev WHERE ev.execution_id = @id AND fleet_native_launch_work(ev.type, ev.payload)
);

-- name: BotRecentLaunches :many
-- Look back from the latest two failed launches. Only executions that still had a chance to launch in that
-- interval are candidates for a successful outcome that resets their sequence.
WITH closed AS (
  SELECT coalesce(max(p.closed_at), '-infinity'::timestamptz) AS at FROM problem p WHERE p.cause = @cause::text
), failures AS MATERIALIZED (
  -- A run without its Fleet operations keeps its place but matches no cause: the failed wakes count it.
  SELECT e.id, e.seq, CASE WHEN run_had_operations(e.id) IS FALSE THEN '' ELSE coalesce(e.problem, '') END::text AS problem, e.ended_at
  FROM execution e JOIN session s ON s.id = e.session_id AND s.bot_id = e.bot_id
  WHERE e.bot_id = @bot_id::text AND e.kind = 'agent_run' AND e.state = 'failed' AND e.observation = 'confirmed'
    AND e.ended_at > (SELECT at FROM closed)
    AND NOT EXISTS (SELECT 1 FROM event ev WHERE ev.execution_id = e.id AND fleet_native_launch_work(ev.type, ev.payload))
    AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind = 'start' AND c.status = 'completed')
  ORDER BY e.ended_at DESC, e.seq DESC LIMIT 2
), prior AS (
  SELECT min(f.ended_at) AS at FROM failures f HAVING count(*) = 2
), candidates AS MATERIALIZED (
  -- Fence the candidate set before the lateral event lookup. RLS can delay predicate application inside a join.
  SELECT e.id, e.state, e.ended_at, prior.at
  FROM execution e JOIN session s ON s.id = e.session_id AND s.bot_id = e.bot_id
  CROSS JOIN prior
  WHERE e.bot_id = @bot_id::text AND e.kind = 'agent_run' AND (e.ended_at IS NULL OR e.ended_at > prior.at)
)
SELECT f.id, f.problem
FROM failures f CROSS JOIN prior
WHERE NOT EXISTS (
  SELECT 1
  FROM candidates e
  CROSS JOIN LATERAL (
    SELECT min(ev.updated_at) AS at FROM event ev WHERE ev.execution_id = e.id AND fleet_native_launch_work(ev.type, ev.payload)
  ) native
  CROSS JOIN LATERAL (
    SELECT min(c.updated_at) AS at FROM command c WHERE c.execution_id = e.id AND c.kind = 'start' AND c.status = 'completed'
  ) receipt
  WHERE coalesce(least(native.at, receipt.at), CASE WHEN e.state = 'succeeded' THEN e.ended_at END) > e.at
);

-- name: BotSuppressedFailures :many
SELECT e.id FROM execution e
JOIN session s ON s.id = e.session_id AND s.bot_id = @bot_id::text
WHERE e.id = ANY(@ids::text[]) AND e.kind = 'agent_run' AND e.state = 'failed'
  AND EXISTS (SELECT 1 FROM problem p WHERE p.cause = @cause::text AND p.state = 'open');
