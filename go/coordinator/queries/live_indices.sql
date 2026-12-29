-- name: LiveStatementTimeout :exec
-- Bounds every statement of the live indices read for the rest of its transaction (FLT-91).
SELECT set_config('statement_timeout', sqlc.arg(timeout)::text, true);

-- The flow read reconstructs hourly observations from retained facts under the caller's RLS.
-- name: LiveFlowByReason :many
WITH hours AS (
    SELECT generate_series(sqlc.arg(win_from)::pg_catalog.timestamptz,
        sqlc.arg(win_to)::pg_catalog.timestamptz - interval '1 hour', interval '1 hour') AS hour_at
), tasks AS MATERIALIZED (
    SELECT id, created_at, state_at, state, pause_reason, wait_reason, updated_at
    FROM task
    WHERE tombstoned_at IS NULL AND created_at < sqlc.arg(win_to)::pg_catalog.timestamptz
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
      AND (state NOT IN ('completed', 'cancelled', 'failed') OR state_at > sqlc.arg(win_from)::pg_catalog.timestamptz)
), task_changes AS MATERIALIZED (
    -- Read the change feed once. RLS can make the join estimate small enough to rescan it for every task.
    SELECT task_id, task_watch_state, at, seq
    FROM change
    WHERE kind = 'task' AND task_watch_state <> '' AND at < sqlc.arg(win_to)::pg_catalog.timestamptz
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
), state_events AS (
    SELECT a.task_id, CASE WHEN a.verb = 'created'
             THEN coalesce(lead(a.detail->>'from') OVER (PARTITION BY a.task_id ORDER BY a.at, a.seq), t.state::text)
             ELSE a.verb END AS state,
           a.at, a.seq, false AS change_feed
    FROM activity a JOIN tasks t ON t.id = a.task_id
    WHERE a.kind = 'task' AND a.verb IN ('created','queued','in_progress','waiting','paused','completed','failed','cancelled')
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(a.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(a.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
    UNION ALL
    SELECT c.task_id, c.task_watch_state, c.at, c.seq, true
    FROM task_changes c JOIN tasks t ON t.id = c.task_id
), states AS MATERIALIZED (
    SELECT v.task_id, v.state, v.at,
           lead(v.at) OVER (PARTITION BY v.task_id ORDER BY v.at, v.change_feed, v.seq) AS until
    FROM state_events v
), window_runs AS MATERIALIZED (
    -- Resolve run ownership once. Under RLS the task join can otherwise rescan the execution window for each task.
    SELECT coalesce(s.task_id, e.task_id) AS task_id,
           e.started_at, e.ended_at, e.last_seen_at, e.state, e.observation, e.updated_at, e.wait_reason, e.seq
    FROM execution e LEFT JOIN session s ON s.id=e.session_id
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(s.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(s.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
    WHERE e.kind = 'agent_run' AND e.tombstoned_at IS NULL
      AND (e.ended_at > sqlc.arg(win_from)::pg_catalog.timestamptz OR e.ended_at IS NULL)
      AND (e.started_at < sqlc.arg(win_to)::pg_catalog.timestamptz OR e.state = 'preparing')
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(e.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(e.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
), task_runs AS (
    SELECT r.* FROM window_runs r JOIN tasks t ON t.id = r.task_id
), runs AS MATERIALIZED (
    -- Once: inlined, it was summed again for every task under RLS.
    SELECT task_id, range_agg(tstzrange(started_at, observed_end, '[)')) AS during
    FROM task_runs
    CROSS JOIN LATERAL (
        SELECT CASE
            WHEN ended_at IS NOT NULL AND observation = 'confirmed' THEN ended_at
            WHEN last_seen_at IS NOT NULL AND (ended_at IS NOT NULL OR (state = 'running' AND observation = 'confirmed'))
                THEN least(ended_at, last_seen_at)
        END AS observed_end
    ) evidence
    WHERE observed_end > started_at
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
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(q.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(q.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
    UNION ALL
    SELECT s.task_id, 'scheduled_observation', greatest(tr.effective_since, tr.last_fire_at), tr.next_at
    FROM trigger tr JOIN session s ON s.id=tr.session_id
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(s.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(s.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
    JOIN tasks t ON t.id=s.task_id
    WHERE s.tombstoned_at IS NULL AND tr.enabled AND tr.when_kind <> 'manual'
      AND cardinality(tr.if_changed) = 0 AND tr.next_at IS NOT NULL
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(tr.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(tr.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
    UNION ALL
    -- No join to tasks here: it compared every problem with every task, and observations takes only the tasks' waits.
    SELECT coalesce(p.data->>'taskId', q.task_id,
        CASE WHEN p.source='task-recovery' THEN split_part(p.cause,':',3) END), 'blocked_problem', p.opened_at, CASE WHEN p.state <> 'open' THEN p.closed_at END
    FROM problem p LEFT JOIN question q ON q.id=p.question_id
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(q.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(q.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
    WHERE p.tombstoned_at IS NULL AND (p.state='open' OR p.closed_at IS NOT NULL)
      AND p.source <> 'task-run-budget' -- a signal: the task goes on
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(p.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(p.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
    UNION ALL
    SELECT m.task_id, 'pending_wake', m.created_at, CASE WHEN m.state <> 'queued' THEN m.updated_at END
    FROM queued_message m JOIN tasks t ON t.id=m.task_id
    WHERE m.tombstoned_at IS NULL
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(m.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(m.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
    UNION ALL
    SELECT w.task_id, 'pending_wake', w.created_at, NULL::pg_catalog.timestamptz
    FROM task_wake w JOIN tasks t ON t.id=w.task_id WHERE w.disposition IS NULL
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(w.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(w.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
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
           -- Check visible bot sessions as a set. Under RLS a left join can replay the whole session
           -- table for each execution. A missing or hidden session gives no fallback attribution.
           (e.bot_id IS NOT NULL OR (e.session_id IN (
               SELECT s.id FROM session s WHERE s.bot_id IS NOT NULL
                 AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(s.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
                 AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(s.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
           )) IS TRUE)::bool AS bot,
           t.turn_count,
           CASE WHEN sp.cost_currency = 'USD' AND NOT sp.stale AND sp.payload IS NULL THEN sp.cost_value END AS usd,
           coalesce(sp.cost_basis <> 'subscription', false)::bool AS billed,
           (sp.execution_id IS NULL OR sp.stale OR sp.payload IS NOT NULL OR sp.cost_currency IS DISTINCT FROM 'USD'
             OR sp.cost_value IS NULL OR sp.cost_unpriced > 0)::bool AS incomplete
    FROM execution e
    LEFT JOIN execution_totals t ON t.execution_id = e.id
    LEFT JOIN execution_spend sp ON sp.execution_id = e.id AND sp.project_id IS NOT DISTINCT FROM e.project_id
    WHERE e.kind = 'agent_run' AND e.tombstoned_at IS NULL
      AND e.started_at >= sqlc.arg(win_from)::pg_catalog.timestamptz
      AND e.started_at < sqlc.arg(win_to)::pg_catalog.timestamptz
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(e.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(e.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
)
SELECT hour_at::pg_catalog.timestamptz AS hour_at, profile, bot,
    coalesce(sum(usd),0)::float8 AS known_usd, coalesce(sum(usd) FILTER (WHERE billed),0)::float8 AS billed_usd, count(usd)::bigint AS priced_runs,
    count(*) FILTER (WHERE incomplete)::bigint AS unpriced_runs,
    coalesce(sum(turn_count),0)::bigint AS turns, count(*) FILTER (WHERE turn_count IS NULL)::bigint AS runs_missing_turns
FROM priced GROUP BY 1,2,3 ORDER BY 1,2,3;

-- name: LiveIndexResults :many
-- The sent receipt covers immediate turns, and the queue covers both promoted and steered requests.
WITH requests AS (
    SELECT m.session_id, m.execution_id, m.request_id, m.source, m.sent_by, m.payload
    FROM message m WHERE m.tombstoned_at IS NULL
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(m.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(m.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
    UNION ALL
    SELECT m.session_id, m.execution_id, m.request_id, m.source, m.sent_by, m.payload
    FROM queued_message m WHERE m.tombstoned_at IS NULL AND m.state IN ('started','steered')
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(m.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(m.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
), results AS (
    SELECT coalesce(t.accepted_at,t.state_at) AS at, false AS bot, (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(t.project_id, '-') = ANY(sqlc.narg(project_ids)::text[])) AS in_focus
    FROM task t
    WHERE t.state = 'completed' AND t.tombstoned_at IS NULL
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(t.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
      AND (sqlc.narg(agent_projects)::text[] IS NULL OR coalesce(t.project_id, '-') = ANY(sqlc.narg(agent_projects)::text[]))
      AND ((sqlc.narg(project_ids)::text[] IS NULL OR coalesce(t.project_id, '-') = ANY(sqlc.narg(project_ids)::text[])) OR coalesce(t.accepted_at,t.state_at) >= sqlc.arg(outside_from)::pg_catalog.timestamptz)
      AND coalesce(t.accepted_at,t.state_at) >= sqlc.arg(win_from)::pg_catalog.timestamptz
      AND coalesce(t.accepted_at,t.state_at) < sqlc.arg(win_to)::pg_catalog.timestamptz
    UNION ALL
    SELECT min(e.ended_at) AS at, true AS bot, true AS in_focus
    FROM requests m JOIN session s ON s.id = m.session_id JOIN execution e ON e.id = m.execution_id
    WHERE s.bot_id IS NOT NULL AND s.task_id IS NULL AND e.task_id IS NULL
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(s.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(s.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
      AND e.tombstoned_at IS NULL AND s.tombstoned_at IS NULL AND m.request_id <> ''
      AND coalesce(m.source, 'direct') IN ('direct','telegram','bot_run') AND position('@' IN m.sent_by) > 0
      AND NOT (m.payload ? 'triggerId')
      AND m.request_id !~ '^(reply|fold|fork|start|ci-recovery|wake|project-transition|trigger):'
      AND e.kind = 'agent_run' AND e.state = 'succeeded' AND e.observation = 'confirmed'
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(e.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(e.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
      AND e.ended_at >= sqlc.arg(win_from)::pg_catalog.timestamptz
      AND e.ended_at < sqlc.arg(win_to)::pg_catalog.timestamptz
    GROUP BY m.session_id, m.request_id
)
SELECT date_bin('1 hour', at, 'epoch'::pg_catalog.timestamptz)::pg_catalog.timestamptz AS hour_at,
       count(*) FILTER (WHERE NOT bot AND in_focus)::bigint AS completed_tasks,
       count(*) FILTER (WHERE NOT in_focus)::bigint AS outside_tasks,
       count(*) FILTER (WHERE bot)::bigint AS served_bot_requests
FROM results GROUP BY 1 ORDER BY 1;

-- name: LiveCompletedTaskSeries :many
-- The task branch of LiveIndexResults supplies the completion time and eligibility.
WITH bounds AS (
    SELECT 'hour'::text AS kind, hour AS from_at, hour + interval '1 hour' AS to_at
    FROM generate_series(sqlc.arg(win_from)::timestamptz,
        sqlc.arg(win_to)::timestamptz - interval '1 hour', interval '1 hour') AS b(hour)
    UNION ALL
    SELECT 'current', date_bin('1 hour', sqlc.arg(as_of)::timestamptz, 'epoch'::timestamptz), sqlc.arg(as_of)::timestamptz
    WHERE sqlc.narg(after_task_id)::text IS NULL
    UNION ALL
    SELECT 'recent', sqlc.arg(as_of)::timestamptz - interval '15 minutes', sqlc.arg(as_of)::timestamptz
    WHERE sqlc.narg(after_task_id)::text IS NULL
), samples AS MATERIALIZED (
    SELECT b.kind, b.from_at, t.id, coalesce(t.accepted_at, t.state_at) AS completed_at,
        (cardinality(sqlc.arg(focus)::text[]) = 0 OR coalesce(t.project_id, '-') = ANY(sqlc.arg(focus)::text[])) AS in_focus
    FROM bounds b JOIN task t ON coalesce(t.accepted_at, t.state_at) >= b.from_at
        AND coalesce(t.accepted_at, t.state_at) < b.to_at
    WHERE t.state = 'completed' AND t.tombstoned_at IS NULL
      AND NOT coalesce(t.project_id, '-') = ANY(sqlc.arg(ignored)::text[])
      AND (sqlc.narg(agent_projects)::text[] IS NULL OR coalesce(t.project_id, '-') = ANY(sqlc.narg(agent_projects)::text[]))
), rollup AS (
    SELECT kind, from_at, count(*) FILTER (WHERE in_focus) AS samples, count(*) FILTER (WHERE NOT in_focus) AS outside,
        CASE WHEN kind = 'hour' THEN encode(sha256(convert_to(
            (jsonb_agg(jsonb_build_array(id, extract(epoch FROM completed_at)) ORDER BY id COLLATE "C")
                FILTER (WHERE in_focus))::text, 'UTF8')), 'hex') END AS revision
        , CASE WHEN kind = 'hour' THEN encode(sha256(convert_to(
            (jsonb_agg(jsonb_build_array(id, extract(epoch FROM completed_at)) ORDER BY id COLLATE "C")
                FILTER (WHERE NOT in_focus))::text, 'UTF8')), 'hex') END AS outside_revision
    FROM samples GROUP BY kind, from_at
)
SELECT b.kind::text AS kind, b.from_at::timestamptz AS from_at, b.to_at::timestamptz AS to_at,
    coalesce(r.samples, 0)::bigint AS samples, coalesce(r.outside, 0)::bigint AS outside,
    coalesce(r.revision, '')::text AS revision,
    coalesce(r.outside_revision, '')::text AS outside_revision,
    ARRAY(SELECT id FROM samples WHERE in_focus <> sqlc.arg(outside_group)::boolean
        AND (sqlc.narg(anchor_task_id)::text IS NULL OR id = sqlc.narg(anchor_task_id)::text)
        AND id COLLATE "C" > sqlc.narg(after_task_id)::text
        ORDER BY id COLLATE "C" LIMIT sqlc.arg(page_size)::integer)::text[] AS task_ids
FROM bounds b LEFT JOIN rollup r USING (kind, from_at)
ORDER BY b.kind, b.from_at;

-- name: LiveSeriesFocusProjects :many
SELECT id
FROM definition WHERE kind = 'project' AND retired_at IS NULL AND id = ANY(sqlc.arg(project_ids)::text[]);

-- name: LiveLeadTasks :many
WITH eligible_tasks AS MATERIALIZED (
    SELECT t.id, t.code, t.title, t.project_id, t.created_at, coalesce(t.accepted_at, t.state_at) AS done
    FROM task t
    WHERE t.state = 'completed' AND t.tombstoned_at IS NULL
      AND (t.created_at < sqlc.arg(win_to)::pg_catalog.timestamptz OR t.id = ANY(sqlc.narg(explain_task_ids)::text[]))
      AND (sqlc.narg(project_id)::text IS NULL OR t.project_id = sqlc.narg(project_id)::text)
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(t.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(t.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
), release_timing AS NOT MATERIALIZED (
    SELECT r.tag, r.payload->>'target' AS target,
           CASE WHEN pg_input_is_valid(r.payload->>'uiOnSite', 'timestamp with time zone')
                THEN (r.payload->>'uiOnSite')::pg_catalog.timestamptz END AS landed,
           CASE WHEN pg_input_is_valid(r.payload->>'published', 'timestamp with time zone')
                THEN (r.payload->>'published')::pg_catalog.timestamptz END AS published
    FROM delivery_release r
    WHERE r.tombstoned_at IS NULL AND r.payload->>'timingUnknown' IS DISTINCT FROM 'true'
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(r.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(r.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
      AND nullif(r.payload->>'uiOnSite', '') IS NOT NULL
), merge_times AS NOT MATERIALIZED (
    SELECT dr.task_id, dr.proof,
           CASE WHEN pg_input_is_valid(dr.proof->>'number', 'bigint') THEN (dr.proof->>'number')::bigint END AS number,
           CASE WHEN pg_input_is_valid(dr.proof->>'mergedAt', 'timestamp with time zone')
                THEN (dr.proof->>'mergedAt')::pg_catalog.timestamptz END AS merged
    FROM task_delivery_result dr
    WHERE (sqlc.narg(project_id)::text IS NULL OR dr.project_id = sqlc.narg(project_id)::text)
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(dr.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(dr.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
      AND dr.proof->>'stage' IS DISTINCT FROM 'ambiguous'
      AND dr.proof->>'stage' IS DISTINCT FROM 'closed'
      AND (dr.proof->>'stage' = 'merged' OR dr.proof->>'delivered' = 'true' OR nullif(dr.proof->>'mergedAt', '') IS NOT NULL)
), site_releases AS MATERIALIZED (
    -- Pick the first valid release even when it is outside the requested window.
    SELECT DISTINCT ON (t.id) t.id, r.landed, r.published,
           CASE WHEN pg_input_is_valid(p.payload->>'opened', 'timestamp with time zone')
                THEN (p.payload->>'opened')::pg_catalog.timestamptz END AS opened,
           CASE WHEN pg_input_is_valid(p.payload->>'merged', 'timestamp with time zone')
                THEN (p.payload->>'merged')::pg_catalog.timestamptz END AS merged,
           p.number, p.payload, p.last_error, sr.head_sha, lower(sr.pr_url) AS pr_url
    FROM eligible_tasks t JOIN task_site_release sr ON sr.task_id = t.id
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(sr.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(sr.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
    JOIN delivery_pr p ON p.number = sr.pr_number AND p.payload->>'url' = sr.pr_url
        AND p.payload->>'mergeSha' = sr.merge_sha
    JOIN release_timing r ON r.tag = sr.release_tag AND r.target = sr.release_target
    WHERE p.tombstoned_at IS NULL AND isfinite(r.landed) AND r.landed >= t.created_at
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(p.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(p.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
    ORDER BY t.id, r.landed, sr.release_tag, sr.pr_number
), ranked_site_releases AS MATERIALIZED (
    -- Choose one representative per repository PR before the window cuts the cohort.
    SELECT s.*, row_number() OVER (PARTITION BY s.pr_url ORDER BY s.landed, s.id) = 1 AS release_sample
    FROM site_releases s
), completed AS MATERIALIZED (
    -- A task can complete outside the hour of its merge or release. Seed the window
    -- from all three timestamps on the eligible tasks before choosing the canonical milestone.
    SELECT t.* FROM eligible_tasks t
    WHERE (t.done >= sqlc.arg(win_from)::pg_catalog.timestamptz AND t.done < sqlc.arg(win_to)::pg_catalog.timestamptz)
       OR t.id = ANY(sqlc.narg(explain_task_ids)::text[])
       OR EXISTS (
           SELECT 1
           FROM site_releases sr
           WHERE sr.id = t.id
             AND sr.landed >= sqlc.arg(win_from)::pg_catalog.timestamptz AND sr.landed < sqlc.arg(win_to)::pg_catalog.timestamptz
       )
       OR EXISTS (
           SELECT 1 FROM merge_times m WHERE m.task_id = t.id
             AND m.merged >= sqlc.arg(win_from)::pg_catalog.timestamptz AND m.merged < sqlc.arg(win_to)::pg_catalog.timestamptz
       )
), merged_delivery AS MATERIALIZED (
    SELECT t.id, CASE WHEN isfinite(m.merged) AND m.merged >= t.created_at THEN m.merged END AS merged,
           CASE WHEN pg_input_is_valid(o.opened, 'timestamp with time zone')
                THEN o.opened::pg_catalog.timestamptz END AS opened,
           m.number,
           m.proof->>'repo' AS repo, m.proof->>'headSha' AS head_sha,
           lower(split_part(split_part(m.proof->>'url', '/', 3), ':', 1)) AS host
    FROM completed t JOIN merge_times m ON m.task_id = t.id
    -- The number is finished first, so the pull request index serves it under RLS.
    CROSS JOIN LATERAL (SELECT coalesce(nullif(m.proof->>'openedAt', ''),
        nullif(m.proof->>'gitLabOpenedAt', ''), (SELECT nullif(p.payload->>'opened', '') FROM delivery_pr p
            WHERE p.number = (SELECT m.number) AND m.proof->>'repo' = 'taskqorg/fleet'
              AND p.project_id = t.project_id AND p.payload->>'url' = m.proof->>'url'
              AND p.payload->>'mergeSha' = m.proof->>'mergeSha' AND p.tombstoned_at IS NULL)) AS opened) o
), canonical AS (
    SELECT t.id, t.code, t.title, t.project_id, t.created_at, t.done, s.published, coalesce(s.landed, m.merged, t.done) AS landed,
           CASE WHEN s.id IS NOT NULL THEN s.opened ELSE m.opened END AS opened,
           CASE WHEN s.id IS NOT NULL THEN s.merged ELSE m.merged END AS merged,
           coalesce(s.number, m.number) AS number, s.payload, s.last_error, coalesce(s.release_sample, false) AS release_sample,
           coalesce(s.head_sha, m.head_sha) AS head_sha,
           CASE WHEN s.id IS NOT NULL THEN 'taskqorg/fleet' ELSE m.repo END AS repo,
           CASE WHEN s.id IS NOT NULL THEN 'github.com' ELSE m.host END AS host,
           (CASE WHEN s.id IS NOT NULL THEN 'on_site' WHEN m.id IS NOT NULL THEN 'merged' ELSE 'done' END)::text AS milestone
    FROM completed t LEFT JOIN ranked_site_releases s ON s.id = t.id
    LEFT JOIN merged_delivery m ON m.id = t.id
), classified AS (
    SELECT c.*, (CASE
        WHEN c.landed < c.created_at THEN 'before_creation'
        WHEN c.landed < sqlc.arg(win_from)::pg_catalog.timestamptz THEN 'before_window'
        WHEN c.landed >= sqlc.arg(win_to)::pg_catalog.timestamptz THEN 'at_or_after_window_end'
        ELSE ''
    END)::text AS exclusion
    FROM canonical c
), candidates AS MATERIALIZED (
    SELECT * FROM classified WHERE exclusion = ''
), candidate_sessions AS MATERIALIZED (
    SELECT id, task_id
    FROM session
    WHERE task_id IN (SELECT id FROM candidates)
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
), lead_runs AS MATERIALIZED (
    -- Under RLS the interval lookup can choose to scan all agent runs for each task and session.
    -- Read the runs that can contribute once, keeping their direct, session and review task links.
    -- The finished ID arrays let each link use its index instead of reading every agent run.
    SELECT e.id, e.task_id, s.task_id AS session_task_id, e.review_task_id,
           e.started_at, e.ended_at, e.updated_at, e.observation, e.state, e.last_seen_at, e.problem
    FROM execution e
    LEFT JOIN LATERAL (
        -- One probe per run (OFFSET 0): a join to candidate_sessions compares every run with every session.
        SELECT s.task_id FROM session s WHERE s.id = e.session_id
          AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(s.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
          AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(s.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
        OFFSET 0
    ) s ON true
    WHERE e.kind = 'agent_run' AND e.tombstoned_at IS NULL
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(e.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(e.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
      AND (e.task_id = ANY (ARRAY(SELECT id FROM candidates)) OR e.session_id = ANY (ARRAY(SELECT id FROM candidate_sessions))
           OR (sqlc.arg(time_view)::bool AND e.review_task_id = ANY (ARRAY(SELECT id FROM candidates))))
), pr_runs AS MATERIALIZED (
    -- The candidates' delivery runs, read once: under RLS the cast blocks an index, so a per-candidate lookup scanned
    -- every run each time (FLT-91).
    SELECT (r.payload->>'pr')::bigint AS pr, r.payload
    FROM delivery_run r
    WHERE r.tombstoned_at IS NULL AND r.project_id = 'fleet'
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(r.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(r.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
      AND (r.payload->>'pr')::bigint = ANY (ARRAY(SELECT c.number FROM candidates c WHERE c.milestone = 'on_site'))
), ci_attempts AS MATERIALIZED (
    SELECT c.id, min(coalesce(
        -- The audit keeps the first observation even after later updates to the recovery row.
        (SELECT min(log.at) FROM audit_log log
         WHERE log.target = 'publishing-ci:' || r.id AND log.project_id = r.project_id AND log.field = 'observation'
           AND (log.value->>'state' = 'dispatched' OR (log.value->>'attempt')::bigint > r.original_attempt)),
        CASE WHEN r.dispatched OR (r.payload->'observation'->>'attempt')::bigint > r.original_attempt
             THEN r.updated_at END)) AS first_retry_at
    FROM candidates c JOIN publishing_ci_recovery r ON r.project_id = c.project_id
        AND r.number = c.number AND lower(r.repo) = lower(c.repo) AND r.head_sha = c.head_sha
        AND coalesce(nullif(lower(r.payload->'target'->>'host'), ''), 'github.com') = c.host
    WHERE NOT sqlc.arg(time_view)::bool AND c.milestone <> 'done' AND r.created_at <= c.landed AND r.tombstoned_at IS NULL
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(r.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(r.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
    GROUP BY c.id
), task_intervals AS (
    SELECT c.*,
           tstzrange(c.created_at, c.landed, '[)') AS lifetime,
           CASE WHEN isfinite(c.opened) AND c.opened <= c.landed AND (c.milestone = 'on_site' OR c.merged IS NOT NULL)
                THEN tstzmultirange(tstzrange(greatest(c.created_at, c.opened), c.landed, '[)')) END AS delivery,
           coalesce(w.during, '{}'::tstzmultirange) AS human,
           coalesce(a.during, '{}'::tstzmultirange) AS agent,
           coalesce(w.rework OR a.retry, w.rework, a.retry, false) AS rework,
           coalesce(a.success AND NOT a.unconfirmed, false) AS confirmed_attempt,
           coalesce(a.unconfirmed, false) AS unconfirmed_attempt,
           ci.first_retry_at, a.review, a.failed, a.unknown_failure,
           checks.during AS checks, checks.failed AS failed_checks,
           CASE WHEN isfinite(c.merged) AND c.merged < c.published AND c.published <= c.landed
                THEN tstzmultirange(tstzrange(c.merged, c.published, '[)')) END AS release,
           CASE WHEN isfinite(c.published) AND c.published < c.landed
                THEN tstzmultirange(tstzrange(c.published, c.landed, '[)')) END AS proof,
           ((c.milestone <> 'on_site' OR coalesce(isfinite(c.opened) AND c.opened <= c.landed, false))
                AND NOT coalesce(a.missing_time,false))::bool AS timing_known
    FROM candidates c
    LEFT JOIN LATERAL (
        SELECT range_agg(tstzrange(q.asked_at, wait_end, '[)'))
                   FILTER (WHERE human_wait AND (wait_end IS NULL OR wait_end > q.asked_at)) AS during,
               bool_or(q.kind = 'acceptance' AND q.answer = 'rejected' AND q.answered_at < c.landed) AS rework
        FROM (
            SELECT q.*,
                   CASE WHEN q.state <> 'open' THEN coalesce(q.answered_at, q.updated_at) END AS wait_end,
                   ((q.kind IN ('acceptance','operator_decision') AND coalesce(q.addressed_to,'') NOT LIKE 'bot:%'
                     AND task_recovery_question_cause(q.kind::text,q.asked_by,q.data) IS NULL)
                    OR (q.kind = 'agent_question' AND position('@' IN q.addressed_to) > 0))
                   AND NOT (q.data ? 'designUnsealedSelection') AS human_wait
            FROM question q
            WHERE q.task_id = c.id AND q.tombstoned_at IS NULL AND q.asked_at < c.landed
              AND (sqlc.narg(project_id)::text IS NULL OR q.project_id = sqlc.narg(project_id)::text)
              AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(q.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
              AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(q.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
        ) q
    ) w ON true
    LEFT JOIN LATERAL (
        SELECT range_agg(interval) AS during,
               range_agg(interval) FILTER (WHERE sqlc.arg(time_view)::bool AND
                   (e.review_task_id = c.id OR EXISTS (SELECT 1 FROM review_result_work w WHERE w.execution_id = e.id))) AS review,
               range_agg(interval) FILTER (WHERE sqlc.arg(time_view)::bool AND e.state = 'failed') AS failed,
               range_agg(interval) FILTER (WHERE sqlc.arg(time_view)::bool AND e.state = 'failed'
                   AND coalesce(nullif(e.problem, ''), 'unknown:unreported') = 'unknown:unreported') AS unknown_failure,
               bool_or(e.observation = 'confirmed' AND e.state IN ('failed','cancelled')
                   AND coalesce(e.ended_at, e.updated_at) <= c.landed) AS retry,
               bool_or(e.observation = 'confirmed' AND e.state = 'succeeded' AND e.ended_at <= c.landed) AS success,
               bool_or(e.observation IS DISTINCT FROM 'confirmed' OR e.ended_at IS NULL) AS unconfirmed,
               bool_or(e.started_at IS NOT NULL AND (e.observation IS DISTINCT FROM 'confirmed'
                   OR e.ended_at IS NULL OR e.ended_at < e.started_at)
                   OR e.started_at IS NULL AND (e.state IN ('succeeded','running') OR e.last_seen_at IS NOT NULL)) AS missing_time
        FROM lead_runs e
        CROSS JOIN LATERAL (SELECT CASE WHEN e.observation = 'confirmed' AND e.ended_at > e.started_at
            THEN tstzrange(e.started_at, e.ended_at, '[)') END AS interval) observed
        WHERE coalesce(e.started_at, e.ended_at, e.updated_at) < c.landed
          AND (e.task_id = c.id OR e.session_task_id = c.id OR (sqlc.arg(time_view)::bool AND e.review_task_id = c.id))
    ) a ON true
    LEFT JOIN ci_attempts ci ON ci.id = c.id
    LEFT JOIN LATERAL (
        SELECT range_agg(tstzrange(started, ended, '[)')) AS during,
               range_agg(tstzrange(started, ended, '[)')) FILTER (WHERE payload->>'conclusion' = 'failure') AS failed
        FROM pr_runs r CROSS JOIN LATERAL (
            SELECT CASE WHEN pg_input_is_valid(r.payload->>'started', 'timestamp with time zone') THEN (r.payload->>'started')::pg_catalog.timestamptz END AS started,
                   CASE WHEN pg_input_is_valid(r.payload->>'completed', 'timestamp with time zone') THEN (r.payload->>'completed')::pg_catalog.timestamptz END AS ended
        ) run
        WHERE sqlc.arg(time_view)::bool AND c.milestone = 'on_site' AND r.pr = c.number
          AND started >= c.opened AND ended <= c.merged AND ended > started
    ) checks ON true
), partitioned AS (
    SELECT i.*, i.human * tstzmultirange(i.lifetime) AS wait_part,
           (i.agent - i.human) * tstzmultirange(i.lifetime) AS agent_part,
           i.delivery - (i.human + i.agent) AS delivery_part
    FROM task_intervals i
), time_parts AS (
    SELECT i.*,
           (i.review * i.agent_part) AS review_part,
           (i.checks * tstzmultirange(i.lifetime)) - (i.human + i.agent) AS check_part,
           (i.release * tstzmultirange(i.lifetime)) - (i.human + i.agent + coalesce(i.checks, '{}'::tstzmultirange)) AS release_part,
           (i.proof * tstzmultirange(i.lifetime)) - (i.human + i.agent + coalesce(i.checks, '{}'::tstzmultirange)) AS proof_part
    FROM partitioned i
)
SELECT i.id AS task_id,
       date_bin('1 hour', i.landed, 'epoch'::pg_catalog.timestamptz)::pg_catalog.timestamptz AS hour_at,
       (extract(epoch FROM (i.landed - i.created_at))*1000)::float8 AS total_ms,
       coalesce((SELECT sum(extract(epoch FROM (upper(x) - lower(x)))*1000) FROM unnest(i.wait_part) x), 0)::float8 AS human_ms,
       coalesce((SELECT sum(extract(epoch FROM (upper(x) - lower(x)))*1000) FROM unnest(i.agent_part) x), 0)::float8 AS agent_ms,
       coalesce((SELECT sum(extract(epoch FROM (upper(x) - lower(x)))*1000) FROM unnest(i.delivery_part) x), 0)::float8 AS delivery_ms,
       (i.delivery IS NOT NULL)::bool AS delivery_known, i.milestone::text AS milestone,
       i.timing_known::bool AS timing_known, i.release_sample::bool AS release_sample,
       (CASE
          WHEN sqlc.arg(time_view)::bool THEN 'unknown'
          WHEN i.rework OR i.first_retry_at <= i.landed
            OR EXISTS (SELECT 1 FROM task_dependency d WHERE d.task_id=i.id AND d.kind='revision_of'
                           AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(d.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
                           AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(d.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[]))))
            OR (i.milestone = 'on_site' AND (
                (i.payload->>'headSha' = i.head_sha AND i.payload->>'prCiRetried' = 'true')
                OR (i.payload->>'flakes')::int > 0 OR (i.payload->>'queueRuns')::int > 1
                OR (i.payload->>'queueRemovals')::int > 0
                OR EXISTS (SELECT 1 FROM pr_runs r WHERE r.pr = i.number
                           AND (r.payload->>'attempt')::int > 1
                           AND (r.payload->>'started')::pg_catalog.timestamptz <= i.merged)))
          THEN 'retry'
          WHEN i.first_retry_at > i.landed THEN 'unknown'
          WHEN i.milestone <> 'on_site' THEN CASE WHEN i.unconfirmed_attempt THEN 'unknown' ELSE 'first' END
          WHEN i.confirmed_attempt AND i.last_error IS NULL AND i.payload->>'headSha' = i.head_sha AND i.payload ? 'prCiDone'
            AND i.payload->>'prCiRetried' = 'false' AND i.payload ? 'mqCiDone' AND (i.payload->>'queueRuns')::int = 1
            AND NOT EXISTS (SELECT 1 FROM pr_runs r WHERE r.pr = i.number
                AND (r.payload->>'created')::pg_catalog.timestamptz <= i.merged
                AND ((r.payload->>'attempt')::int > 1 AND r.payload->>'started' IS NULL
                    OR coalesce(jsonb_array_length(r.payload->'unplacedAttempts'),0) > 0))
          THEN 'first'
          ELSE 'unknown'
        END)::text AS attempt,
       i.code AS task_code, i.done::pg_catalog.timestamptz AS completed_at, i.landed::pg_catalog.timestamptz AS milestone_at,
       i.exclusion, i.title AS title, time_data.stages::float8[] AS stages, time_data.delays::float8[] AS delays
FROM time_parts i
LEFT JOIN LATERAL (
    SELECT (array_agg(coalesce(elapsed, -1) ORDER BY n) FILTER (WHERE n <= 6))::float8[] AS stages,
           (array_agg(coalesce(elapsed, 0) ORDER BY n) FILTER (WHERE n > 6))::float8[] AS delays
    FROM (VALUES (1, i.wait_part), (2, i.agent_part - coalesce(i.review_part, '{}'::tstzmultirange)),
        (3, i.review_part), (4, i.check_part), (5, i.release_part), (6, i.proof_part),
        (7, i.wait_part), (8, (i.failed - coalesce(i.unknown_failure, '{}'::tstzmultirange)) * i.agent_part),
        (9, i.failed_checks * i.check_part), (10, i.unknown_failure * i.agent_part)) AS parts(n, ranges)
    CROSS JOIN LATERAL (SELECT (SELECT sum(extract(epoch FROM (upper(x) - lower(x)))*1000) FROM unnest(ranges) x) AS elapsed) durations
    WHERE sqlc.arg(time_view)::bool
) time_data ON true
UNION ALL
-- Diagnostic rows share the canonical selection but skip all duration and attempt work.
SELECT c.id, date_bin('1 hour', c.landed, 'epoch'::pg_catalog.timestamptz),
       0, 0, 0, 0, false, c.milestone, false, false, 'unknown', c.code, c.done, c.landed, c.exclusion, c.title, NULL::float8[], NULL::float8[]
FROM classified c WHERE c.exclusion <> '' AND c.id = ANY(sqlc.narg(explain_task_ids)::text[])
ORDER BY 1;

-- name: LiveWasteSpend :many
WITH relevant AS MATERIALIZED (
    SELECT e.id, e.started_at, e.ended_at, e.observation, e.state, e.project_id,
           coalesce(s.task_id,e.task_id) AS task_id,
           (CASE WHEN sp.cost_currency = 'USD' AND NOT sp.stale AND sp.payload IS NULL THEN sp.cost_value END) AS usd,
           coalesce(sp.cost_basis <> 'subscription', false) AS billed,
           (sp.cost_unpriced = 0 AND NOT sp.stale AND sp.payload IS NULL AND sp.cost_currency = 'USD'
             AND sp.cost_value IS NOT NULL) AS priced,
           s.payload AS session_payload
    FROM execution e
    LEFT JOIN session s ON s.id=e.session_id
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(s.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(s.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
    LEFT JOIN execution_spend sp ON sp.execution_id = e.id AND sp.project_id IS NOT DISTINCT FROM e.project_id
    WHERE e.kind = 'agent_run' AND e.tombstoned_at IS NULL
      AND ((e.started_at < sqlc.arg(win_to)::pg_catalog.timestamptz
            AND (e.ended_at > sqlc.arg(win_from)::pg_catalog.timestamptz
              OR e.started_at >= sqlc.arg(win_from)::pg_catalog.timestamptz
              OR (e.ended_at IS NULL AND (e.state = 'running' OR e.observation <> 'confirmed'))))
           OR (e.ended_at < e.started_at AND e.ended_at < sqlc.arg(win_to)::pg_catalog.timestamptz
              AND e.started_at >= sqlc.arg(win_from)::pg_catalog.timestamptz)
           OR (e.started_at IS NULL AND e.ended_at > sqlc.arg(win_from)::pg_catalog.timestamptz
              AND e.ended_at <= sqlc.arg(win_to)::pg_catalog.timestamptz
              AND (e.state = 'succeeded' OR e.last_seen_at IS NOT NULL OR sp.cost_value > 0)))
      AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id)::text)
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(e.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(e.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
      AND (sqlc.narg(task_ids)::text[] IS NULL OR coalesce(s.task_id,e.task_id) = ANY(sqlc.narg(task_ids)::text[]))
-- Classify each relevant run once before the hourly fan-out and aggregation.
), rated AS MATERIALIZED (
    SELECT e.*, site.landed AS site_at, site.timing_complete, coalesce(t.accepted_at, t.state_at) AS done_at,
           t.state = 'completed' AS completed, CASE
        WHEN e.observation IS DISTINCT FROM 'confirmed' THEN 'unattributed'
        WHEN e.state IN ('failed','cancelled')
          OR EXISTS (SELECT 1 FROM publishing_ci_recovery r WHERE r.source_execution_id=e.id
                     AND r.dispatched AND r.tombstoned_at IS NULL
                     AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(r.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
                     AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(r.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[]))))
          OR EXISTS (SELECT 1 FROM question q WHERE q.execution_id=e.id AND q.kind='acceptance'
                     AND (sqlc.narg(project_id)::text IS NULL OR q.project_id = sqlc.narg(project_id)::text)
                     AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(q.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
                     AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(q.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
                     AND q.answer='rejected' AND q.tombstoned_at IS NULL)
          THEN 'failed'
        WHEN e.ended_at <= site.landed THEN 'delivered'
        -- The run that finishes a task ends just after the acceptance it causes, so its start decides.
        WHEN t.state = 'completed' AND least(e.started_at, e.ended_at) <= coalesce(t.accepted_at, t.state_at)
          AND NOT EXISTS (SELECT 1 FROM task_site_release sr WHERE sr.task_id=t.id
                           AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(sr.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
                           AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(sr.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[]))))
          THEN 'delivered'
        WHEN (e.task_id IS NOT NULL AND t.id IS NULL) OR t.state IN ('completed','failed','cancelled') THEN 'unattributed'
        ELSE 'progress'
      END::text AS category
    FROM relevant e
    LEFT JOIN task t ON t.id=e.task_id AND t.tombstoned_at IS NULL
      AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(t.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
      AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(t.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
    LEFT JOIN LATERAL (
        SELECT max(timing.landed) AS landed,
               bool_and(coalesce(isfinite(timing.landed), false)) AS timing_complete
        FROM task_site_release sr LEFT JOIN delivery_release r
          ON r.tag=sr.release_tag AND r.payload->>'target'=sr.release_target
          AND r.tombstoned_at IS NULL AND r.payload->>'timingUnknown' IS DISTINCT FROM 'true'
          AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(r.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
          AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(r.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
        CROSS JOIN LATERAL (
            SELECT CASE WHEN pg_input_is_valid(r.payload->>'uiOnSite', 'timestamp with time zone')
                        THEN (r.payload->>'uiOnSite')::pg_catalog.timestamptz END AS landed
        ) timing
        WHERE sr.task_id=t.id
          AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(sr.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
          AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(sr.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
    ) site ON true
), buckets AS (
    SELECT hour_at, r.category, r.project_id,
           CASE WHEN r.observation = 'confirmed' AND r.ended_at >= r.started_at AND r.ended_at <= hour_at + interval '1 hour' AND r.started_at >= hour_at THEN r.usd END AS known,
           r.category = 'unattributed' AND r.completed AND CASE WHEN r.started_at > r.done_at
             THEN coalesce(r.session_payload->>'access' = 'read' AND r.session_payload->>'branch' = 'false'
               AND r.session_payload->>'siteTargetId' <> '', false)
             ELSE r.timing_complete AND r.ended_at > r.site_at AND least(r.started_at, r.ended_at) <= r.done_at END AS post_site,
           r.billed,
           r.priced IS NOT TRUE AS incomplete_pricing,
           (r.ended_at IS NULL OR r.ended_at > hour_at + interval '1 hour'
              OR r.started_at IS NULL OR r.ended_at < r.started_at OR r.started_at < hour_at) AS incomplete_timing,
           r.observation IS DISTINCT FROM 'confirmed' AS unconfirmed
    FROM rated r
    CROSS JOIN LATERAL generate_series(
        greatest(sqlc.arg(win_from)::pg_catalog.timestamptz, date_bin('1 hour', least(coalesce(r.started_at, r.ended_at - interval '1 microsecond'), r.ended_at),
                 'epoch'::pg_catalog.timestamptz)),
        least(sqlc.arg(win_to)::pg_catalog.timestamptz - interval '1 hour',
              date_bin('1 hour', greatest(r.started_at, coalesce(r.ended_at, sqlc.arg(win_to)::pg_catalog.timestamptz)
                          - interval '1 microsecond'), 'epoch'::pg_catalog.timestamptz)),
        interval '1 hour') hour_at
)
SELECT hour_at::pg_catalog.timestamptz AS hour_at, category,
       coalesce(sum(known),0)::float8 AS usd, coalesce(sum(known) FILTER (WHERE billed),0)::float8 AS billed_usd,
       coalesce(sum(known) FILTER (WHERE post_site),0)::float8 AS post_site_usd,
       count(known)::bigint AS known_runs,
       bool_or(project_id IS DISTINCT FROM 'fleet')::bool AS external_spend,
       count(*) FILTER (WHERE incomplete_pricing OR incomplete_timing OR category = 'unattributed')::bigint AS incomplete_runs,
       count(*) FILTER (WHERE incomplete_pricing)::bigint AS pricing_gap_runs,
       count(*) FILTER (WHERE incomplete_timing OR unconfirmed)::bigint AS timing_gap_runs,
       count(*)::bigint AS run_count
FROM buckets GROUP BY 1,2 ORDER BY 1,2;
