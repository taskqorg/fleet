-- The flow read reconstructs hourly observations from retained facts under the caller's RLS.
-- name: LiveFlowByReason :many
WITH hours AS (
    SELECT generate_series(sqlc.arg(win_from)::pg_catalog.timestamptz,
        sqlc.arg(win_to)::pg_catalog.timestamptz - interval '1 hour', interval '1 hour') AS hour_at
), tasks AS MATERIALIZED (
    SELECT id, created_at, state_at, state, pause_reason, wait_reason, updated_at
    FROM task
    WHERE tombstoned_at IS NULL AND created_at < sqlc.arg(win_to)::pg_catalog.timestamptz
      AND (sqlc.narg(project_id)::text IS NULL OR project_id = sqlc.narg(project_id)::text)
      AND (state NOT IN ('completed', 'cancelled', 'failed') OR state_at > sqlc.arg(win_from)::pg_catalog.timestamptz)
), state_events AS (
    SELECT a.task_id, CASE WHEN a.verb = 'created'
             THEN coalesce(lead(a.detail->>'from') OVER (PARTITION BY a.task_id ORDER BY a.at, a.seq), t.state::text)
             ELSE a.verb END AS state,
           a.at, a.seq, false AS change_feed
    FROM activity a JOIN tasks t ON t.id = a.task_id
    WHERE a.kind = 'task' AND a.verb IN ('created','queued','in_progress','waiting','paused','completed','failed','cancelled')
    UNION ALL
    SELECT c.task_id, c.task_watch_state, c.at, c.seq, true
    FROM change c JOIN tasks t ON t.id = c.task_id
    WHERE c.kind = 'task' AND c.task_watch_state <> '' AND c.at < sqlc.arg(win_to)::pg_catalog.timestamptz
), states AS MATERIALIZED (
    SELECT v.task_id, v.state, v.at,
           lead(v.at) OVER (PARTITION BY v.task_id ORDER BY v.at, v.change_feed, v.seq) AS until
    FROM state_events v
), task_runs AS (
    SELECT t.id AS task_id, e.started_at, e.ended_at, e.state, e.observation, e.updated_at, e.wait_reason, e.seq
    FROM execution e LEFT JOIN session s ON s.id=e.session_id
    JOIN tasks t ON t.id = coalesce(s.task_id, e.task_id)
    WHERE e.kind = 'agent_run' AND e.tombstoned_at IS NULL
      AND (e.ended_at > sqlc.arg(win_from)::pg_catalog.timestamptz OR e.ended_at IS NULL)
      AND (e.started_at < sqlc.arg(win_to)::pg_catalog.timestamptz OR e.state = 'preparing')
), runs AS (
    SELECT task_id, range_agg(tstzrange(started_at, ended_at, '[)')) AS during
    FROM task_runs
    WHERE started_at IS NOT NULL AND (ended_at > started_at
       OR (ended_at IS NULL AND state = 'running' AND observation = 'confirmed'))
    GROUP BY task_id
), preparing AS MATERIALIZED (
    SELECT task_id, updated_at, wait_reason, seq FROM task_runs WHERE state = 'preparing'
), waits AS (
    SELECT q.task_id,
           CASE WHEN q.kind = 'acceptance' THEN 'awaiting_acceptance' ELSE 'human_decision' END AS reason,
           q.asked_at AS since, CASE WHEN q.state <> 'open' THEN coalesce(q.answered_at, q.updated_at) END AS until
    FROM question q JOIN tasks t ON t.id = q.task_id
    WHERE q.tombstoned_at IS NULL AND (q.kind = 'acceptance'
       OR (q.kind = 'operator_decision' AND coalesce(q.addressed_to,'') NOT LIKE 'bot:%'
           AND task_recovery_question_cause(q.kind::text,q.asked_by,q.data) IS NULL)
       OR (q.kind = 'agent_question' AND position('@' IN q.addressed_to) > 0))
    UNION ALL
    SELECT s.task_id, 'scheduled_observation', greatest(tr.effective_since, tr.last_fire_at), tr.next_at
    FROM trigger tr JOIN session s ON s.id=tr.session_id JOIN tasks t ON t.id=s.task_id
    WHERE s.tombstoned_at IS NULL AND tr.enabled AND tr.when_kind <> 'manual'
      AND cardinality(tr.if_changed) = 0 AND tr.next_at IS NOT NULL
    UNION ALL
    SELECT t.id, 'blocked_problem', p.opened_at, CASE WHEN p.state <> 'open' THEN p.closed_at END
    FROM problem p LEFT JOIN question q ON q.id=p.question_id
    JOIN tasks t ON t.id=coalesce(p.data->>'taskId', q.task_id,
        CASE WHEN p.source='task-recovery' THEN split_part(p.cause,':',3) END)
    WHERE p.tombstoned_at IS NULL AND (p.state='open' OR p.closed_at IS NOT NULL)
    UNION ALL
    SELECT m.task_id, 'pending_wake', m.created_at, CASE WHEN m.state <> 'queued' THEN m.updated_at END
    FROM queued_message m JOIN tasks t ON t.id=m.task_id
    WHERE m.tombstoned_at IS NULL
    UNION ALL
    SELECT w.task_id, 'pending_wake', w.created_at, NULL::pg_catalog.timestamptz
    FROM task_wake w JOIN tasks t ON t.id=w.task_id WHERE w.disposition IS NULL
), wait_ranges AS (
    SELECT task_id,
           range_agg(tstzrange(since, until, '[)')) FILTER (WHERE reason='human_decision') AS human_decision,
           range_agg(tstzrange(since, until, '[)')) FILTER (WHERE reason='scheduled_observation') AS scheduled_observation,
           range_agg(tstzrange(since, until, '[)')) FILTER (WHERE reason='awaiting_acceptance') AS awaiting_acceptance,
           range_agg(tstzrange(since, until, '[)')) FILTER (WHERE reason='blocked_problem') AS blocked_problem,
           range_agg(tstzrange(since, until, '[)')) FILTER (WHERE reason='pending_wake') AS pending_wake
    FROM waits
    WHERE since < sqlc.arg(win_to)::pg_catalog.timestamptz
      AND (until IS NULL OR until > greatest(since, sqlc.arg(win_from)::pg_catalog.timestamptz))
    GROUP BY task_id
), observations AS (
    SELECT h.hour_at, t.id, t.wait_reason, t.updated_at,
           coalesce(hist.state, CASE WHEN t.state_at <= h.hour_at THEN
               CASE WHEN t.pause_reason = 'held' AND t.updated_at <= h.hour_at THEN 'held' ELSE t.state::text END
           END, 'unknown') AS state,
           coalesce(r.during && tstzrange(h.hour_at, h.hour_at + interval '1 hour', '[)'),false) AS moving,
           w.human_decision @> h.hour_at AS human_decision,
           w.scheduled_observation @> h.hour_at AS scheduled_observation,
           w.awaiting_acceptance @> h.hour_at AS awaiting_acceptance,
           w.blocked_problem @> h.hour_at AS blocked_problem,
           w.pending_wake @> h.hour_at AS pending_wake
    FROM hours h JOIN tasks t ON t.created_at <= h.hour_at
    LEFT JOIN states hist ON hist.task_id = t.id AND hist.at <= h.hour_at
        AND (hist.until > h.hour_at OR hist.until IS NULL)
    LEFT JOIN runs r ON r.task_id=t.id
    LEFT JOIN wait_ranges w ON w.task_id=t.id
), classified AS (
    SELECT o.hour_at, o.state = 'unknown' AS inferred, coalesce(prep.wait_reason, '')::text AS prep_reason,
        CASE
          WHEN o.human_decision THEN 'human_decision'
          WHEN o.scheduled_observation AND NOT o.moving THEN 'scheduled_observation'
          WHEN o.moving THEN 'moving'
          WHEN o.state IN ('held','paused') THEN o.state
          WHEN o.awaiting_acceptance OR
               (o.state = 'waiting' AND o.wait_reason = 'awaiting result' AND o.updated_at <= o.hour_at) THEN 'awaiting_acceptance'
          WHEN o.blocked_problem THEN 'blocked_problem'
          WHEN prep.seq IS NOT NULL THEN 'preparing'
          WHEN o.pending_wake THEN 'pending_wake'
          WHEN o.state = 'unknown' THEN 'unknown_state'
          ELSE 'no_run_or_wake'
        END AS reason
    FROM observations o
    LEFT JOIN LATERAL (
        SELECT r.seq, r.wait_reason FROM preparing r
        WHERE r.task_id = o.id AND r.updated_at <= o.hour_at
        ORDER BY r.seq DESC LIMIT 1
    ) prep ON true
    WHERE o.state NOT IN ('completed', 'failed', 'cancelled')
)
SELECT h.hour_at::pg_catalog.timestamptz AS hour_at, coalesce(c.reason, '')::text AS reason,
       (CASE WHEN c.reason = 'preparing' THEN c.prep_reason ELSE '' END)::text AS wait_reason,
       count(c.reason)::bigint AS tasks, count(*) FILTER (WHERE c.inferred)::bigint AS inferred
FROM hours h LEFT JOIN classified c ON c.hour_at=h.hour_at
GROUP BY 1,2,3 ORDER BY 1,2,3;

-- name: LiveIndexSpend :many
-- Only the price projection's known USD contributes; any missing part is counted independently.
WITH priced AS (
    SELECT date_bin('1 hour', e.started_at, 'epoch'::pg_catalog.timestamptz) AS hour_at,
           coalesce(e.profile_id,'')::text AS profile,
           (coalesce(e.bot_id,s.bot_id) IS NOT NULL)::bool AS bot,
           t.turn_count,
           CASE WHEN sp.cost_currency = 'USD' AND NOT sp.stale AND sp.payload IS NULL THEN sp.cost_value END AS usd,
           (sp.execution_id IS NULL OR sp.stale OR sp.payload IS NOT NULL OR sp.cost_currency IS DISTINCT FROM 'USD'
             OR sp.cost_value IS NULL OR sp.cost_unpriced > 0)::bool AS incomplete
    FROM execution e
    LEFT JOIN execution_totals t ON t.execution_id = e.id
    LEFT JOIN execution_spend sp ON sp.execution_id = e.id
    LEFT JOIN session s ON s.id = e.session_id
    WHERE e.kind = 'agent_run' AND e.tombstoned_at IS NULL
      AND e.started_at >= sqlc.arg(win_from)::pg_catalog.timestamptz
      AND e.started_at < sqlc.arg(win_to)::pg_catalog.timestamptz
      AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id)::text)
)
SELECT hour_at::pg_catalog.timestamptz AS hour_at, profile, bot,
    coalesce(sum(usd),0)::float8 AS known_usd, count(usd)::bigint AS priced_runs,
    count(*) FILTER (WHERE incomplete)::bigint AS unpriced_runs,
    coalesce(sum(turn_count),0)::bigint AS turns, count(*) FILTER (WHERE turn_count IS NULL)::bigint AS runs_missing_turns
FROM priced GROUP BY 1,2,3 ORDER BY 1,2,3;

-- name: LiveIndexResults :many
-- The sent receipt covers immediate turns, and the queue covers both promoted and steered requests.
WITH requests AS (
    SELECT m.session_id, m.execution_id, m.request_id, m.source, m.sent_by, m.payload
    FROM message m WHERE m.tombstoned_at IS NULL
    UNION ALL
    SELECT m.session_id, m.execution_id, m.request_id, m.source, m.sent_by, m.payload
    FROM queued_message m WHERE m.tombstoned_at IS NULL AND m.state IN ('started','steered')
), results AS (
    SELECT coalesce(t.accepted_at,t.state_at) AS at, false AS bot FROM task t
    WHERE t.state = 'completed' AND t.tombstoned_at IS NULL
      AND (sqlc.narg(project_id)::text IS NULL OR t.project_id = sqlc.narg(project_id)::text)
      AND coalesce(t.accepted_at,t.state_at) >= sqlc.arg(win_from)::pg_catalog.timestamptz
      AND coalesce(t.accepted_at,t.state_at) < sqlc.arg(win_to)::pg_catalog.timestamptz
    UNION ALL
    SELECT min(e.ended_at) AS at, true AS bot
    FROM requests m JOIN session s ON s.id = m.session_id JOIN execution e ON e.id = m.execution_id
    WHERE s.bot_id IS NOT NULL AND s.task_id IS NULL AND e.task_id IS NULL
      AND e.tombstoned_at IS NULL AND s.tombstoned_at IS NULL AND m.request_id <> ''
      AND coalesce(m.source, 'direct') IN ('direct','telegram','bot_run') AND position('@' IN m.sent_by) > 0
      AND NOT (m.payload ? 'triggerId')
      AND m.request_id !~ '^(reply|fold|fork|start|ci-recovery|wake|project-transition|trigger):'
      AND e.kind = 'agent_run' AND e.state = 'succeeded' AND e.observation = 'confirmed'
      AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id)::text)
      AND e.ended_at >= sqlc.arg(win_from)::pg_catalog.timestamptz
      AND e.ended_at < sqlc.arg(win_to)::pg_catalog.timestamptz
    GROUP BY m.session_id, m.request_id
)
SELECT date_bin('1 hour', at, 'epoch'::pg_catalog.timestamptz)::pg_catalog.timestamptz AS hour_at,
       count(*) FILTER (WHERE NOT bot)::bigint AS completed_tasks,
       count(*) FILTER (WHERE bot)::bigint AS served_bot_requests
FROM results GROUP BY 1 ORDER BY 1;
