-- Rules pass, Postgres half (rules.go, docs/designs/fleet-telemetry.md §6): the state its rules read.

-- name: RulesStoresDown :many
-- Observed stores that are full or unreachable (store-fill, absence-store).
-- lasting: not observed reachable for absent_secs.
SELECT s.id, s.host_id, s.state, s.capacity_bytes, s.free_space_warning_bytes,
 CASE WHEN s.state = 'unreachable' THEN (
  SELECT count(*)::bigint
  FROM artifact_copy c
  JOIN artifact a ON a.id = c.artifact_id
  WHERE c.store_id = s.id AND c.state = 'verified'
   AND a.state = 'stored' AND a.tombstoned_at IS NULL
   AND NOT EXISTS (
    SELECT 1 FROM artifact_copy c2
    WHERE c2.artifact_id = c.artifact_id AND c2.store_id <> c.store_id AND c2.state = 'verified'
   )
 ) ELSE 0::bigint END AS sole_copies,
 (f.observed_at < now() - make_interval(secs => sqlc.arg(absent_secs)::float8))::bool AS lasting
FROM store s JOIN store_freshness f ON f.store_id=s.id
WHERE f.observed_at IS NOT NULL AND s.state IN ('full','unreachable');

-- name: RulesStuckExecutions :many
-- Confirmed running executions started over stuck_secs ago, with idle time since their last activity, wait resumption or dispatch handoff.
-- A selected step and its run already have an actionable dispatch finding while the reserved child is waiting for placement.
SELECT e.id,e.kind,e.parent_execution_id,e.project_id,e.host_id,extract(epoch FROM now()-greatest(
 coalesce(greatest(
  (SELECT max(d.updated_at) FROM event d
   WHERE d.execution_id=e.id AND CASE
    WHEN e.kind='agent_run' THEN fleet_run_activity(d.type, d.delta, d.payload)
    ELSE NOT d.delta AND d.type <> 'resource.observation'
   END),
  CASE WHEN e.kind='agent_run' THEN (
   SELECT max(coalesce(cd.updated_at, cd.event_at)) FROM closed_delta_identity cd
   WHERE cd.execution_id=e.id AND coalesce(cd.updated_at, cd.event_at) IS NOT NULL
    AND cd.event_type NOT IN ('protocol.write', 'limit_reading', 'steer.result', 'resource.observation')
  ) END
 ), e.started_at),
 CASE WHEN e.kind IN ('pipeline_run','pipeline_step') THEN (
  SELECT to_timestamp(max(p.dispatch_handed_off_at_ms) / 1000.0) FROM pipeline_step p
  WHERE p.run_id=CASE WHEN e.kind='pipeline_run' THEN e.id ELSE e.parent_execution_id END
   AND p.ref_mode='fresh' AND (e.kind='pipeline_run' OR p.ref_execution_id=e.id)
 ) END, heavy.resumed_at))::float8 AS idle
FROM execution e
LEFT JOIN LATERAL (
 SELECT bool_or(w.resumed_at IS NULL) AS parked, max(w.resumed_at) AS resumed_at
 FROM heavy_command_wait w JOIN host_observation h ON h.id=w.host_id
 WHERE e.state='running' AND w.execution_id=e.id AND w.host_id=e.host_id
   AND h.last_seen_at > now() - interval '5 minutes'
   AND h.payload->'activeExecutions' ? e.id
) heavy ON true
WHERE e.state='running' AND e.observation='confirmed' AND NOT coalesce((e.data->>'stopRequested')::boolean,false)
 AND e.started_at < now() - make_interval(secs => sqlc.arg(stuck_secs)::float8)
 AND heavy.parked IS NOT TRUE
 AND (e.kind NOT IN ('pipeline_run','pipeline_step') OR NOT EXISTS (
  SELECT 1 FROM pipeline_step p
  JOIN execution step ON step.id=p.ref_execution_id AND step.state='running'
  JOIN execution native ON native.id=p.native_execution_id AND native.parent_execution_id=step.id
  WHERE p.run_id=CASE WHEN e.kind='pipeline_run' THEN e.id ELSE e.parent_execution_id END
   AND (e.kind='pipeline_run' OR step.id=e.id)
   AND p.ref_mode='fresh' AND p.dispatch_phase='reserved' AND native.kind='agent_run'
   AND native.state='preparing' AND native.host_id IS NULL AND native.wait_reason IS NOT NULL AND coalesce(native.data->>'waitDetail','')<>''
 ));

-- name: RulesPassCards :many
-- When each absence-pass Problem was open in the last 7 days, from its history: the row keeps only the last occurrence.
-- The window keeps the history a lookup by index per Problem; as a plain join it read the whole audit log for each one.
-- The key is finished in the materialized step: built beside the comparison, row security takes the index away (S2a).
WITH card AS MATERIALIZED (
 SELECT p.cause, 'problem:P-' || p.seq AS target FROM problem p WHERE p.rule = 'absence-pass'
)
SELECT substr(p.cause, length('problem:absence:') + 1)::text AS pass,
 (extract(epoch FROM h.opened) * 1000000)::bigint AS opened_us, (extract(epoch FROM h.closed) * 1000000)::bigint AS closed_us
FROM card p CROSS JOIN LATERAL (
 SELECT a.field, a.at AS opened, coalesce(lead(a.at) OVER (ORDER BY a.seq), now()) AS closed
 FROM audit_log a WHERE a.target = p.target AND a.field IN ('open', 'close')
) h
WHERE h.field = 'open' AND h.closed > now() - interval '7 days' ORDER BY h.opened;

-- name: RulesResourceFailing :many
-- Resource work whose attempts reached the failing level (work_kit.go): an execution's work, a project build, a metadata repair.
SELECT ('execution '||execution_id)::text AS item FROM (SELECT DISTINCT execution_id FROM resource_work WHERE last_error IS NOT NULL AND attempts>=sqlc.arg(attempts)::int) w
UNION ALL SELECT ('build of project '||project_id)::text FROM resource_build WHERE NOT ready AND attempts>=sqlc.arg(attempts)::int
UNION ALL SELECT ('metadata repair '||repair_id::text)::text FROM resource_metadata_repair WHERE attempts>=sqlc.arg(attempts)::int ORDER BY 1;

-- name: RulesActivityGroups :many
WITH grouped AS (
 SELECT kind, group_key, title, count(*) AS n
 FROM activity
 WHERE (sqlc.narg(project_id)::text IS NULL OR project_id = sqlc.narg(project_id)::text)
   AND at > sqlc.arg(observed_at)::timestamptz - interval '3 hours' AND at <= sqlc.arg(observed_at)::timestamptz
 GROUP BY kind, group_key, title
)
SELECT kind, group_key, title, n, sum(n) OVER ()::bigint AS total,
       (n > 50 AND n * 4 > sum(n) OVER ())::bool AS flood
FROM grouped
ORDER BY n DESC, kind COLLATE "C", group_key COLLATE "C", title COLLATE "C"
LIMIT 3;

-- name: RulesFlowReceiptRates :many
-- Measure the first settlement, retaining losses confirmed by a later receipt.
-- candidate bounds the runs by plain columns first, so data (about 25 kB a run) is read only for the window's runs, not
-- for every run ever. It leaves out no run that settled in the window: the settlement is ended_at, or the abandonedAt
-- that a later update of the row wrote, and updated_at is not before that update.
WITH candidate AS MATERIALIZED (
 SELECT e.id, e.host_id, e.observation, e.problem, e.ended_at,
  -- data is large and compressed: each operator on it unpacks all of it again, so one read takes the four fields.
  coalesce((SELECT jsonb_object_agg(f.key, f.value) FROM jsonb_each(e.data) f
   WHERE f.key IN ('abandonedAt', 'receiptRestoredAt', 'abandonedWithoutReceipt', 'error')), '{}') AS data
 FROM execution e
 WHERE e.kind = 'agent_run' AND e.started_at IS NOT NULL AND e.tombstoned_at IS NULL
  AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id)::text)
  AND (e.ended_at >= sqlc.arg(win_from)::timestamptz OR e.updated_at >= sqlc.arg(win_from)::timestamptz)
), settled AS (
 SELECT c.id, c.host_id, c.observation, c.problem, c.data,
  coalesce((c.data->>'abandonedAt')::timestamptz, c.ended_at) AS settled_at
 FROM candidate c
)
SELECT to_char(e.settled_at AT TIME ZONE 'UTC', 'YYYY-MM-DD')::text AS day, e.host_id,
 count(*) AS ended,
 count(*) FILTER (WHERE NOT (e.data ? 'receiptRestoredAt') AND e.observation = 'confirmed' AND EXISTS (
  SELECT 1 FROM command c
  WHERE c.execution_id = e.id AND c.host_id = e.host_id AND c.tombstoned_at IS NULL
  AND ((c.kind = 'start' AND c.status IN ('completed', 'failed'))
    OR (c.kind IN ('start', 'stop') AND c.status = 'stopped' AND c.handed_out AND c.stop_detail IS NULL))
 )) AS confirmed,
 count(*) FILTER (WHERE e.data ? 'receiptRestoredAt') AS restored,
 count(*) FILTER (WHERE e.data ? 'abandonedWithoutReceipt' OR (e.problem = 'unknown:abandoned' AND
  starts_with(e.data->>'error', 'abandoned: reconciled (process_closed_no_receipt):'))) AS relabelled
FROM settled e
WHERE e.settled_at >= sqlc.arg(win_from)::timestamptz AND e.settled_at < sqlc.arg(win_to)::timestamptz
GROUP BY 1, 2
ORDER BY 1, 2;

-- name: RulesCompletedTasks :many
SELECT id FROM task
WHERE state = 'completed' AND tombstoned_at IS NULL
  AND (sqlc.narg(project_id)::text IS NULL OR project_id = sqlc.narg(project_id)::text)
  AND coalesce(accepted_at, state_at) > sqlc.arg(observed_at)::timestamptz - interval '6 hours'
  AND coalesce(accepted_at, state_at) <= sqlc.arg(observed_at)::timestamptz;

-- name: RulesStaleYoutrack :many
-- Require a finished primary task. Use the latest linked completion or cancellation when the issue has follow-ups.
WITH stale AS (
SELECT b.project_id,
       coalesce((SELECT min(nullif(p.issue_key, '')) FROM fplan_tracker p
                 WHERE p.binding_id = b.id AND p.issue_id = l.issue_id AND p.project_id = b.project_id), t.code) AS label,
       row_number() OVER (PARTITION BY b.project_id ORDER BY b.id, l.issue_id) AS rank
FROM youtrack_binding b
JOIN trigger tr ON tr.id = b.id AND tr.bot_id = b.bot_id AND tr.enabled AND tr.preset_id = 'youtrack-project'
JOIN bot ON bot.id = b.bot_id AND NOT bot.paused AND bot.tombstoned_at IS NULL
JOIN definition p ON p.kind = 'project' AND p.id = b.project_id AND p.retired_at IS NULL AND p.deleted_at IS NULL
JOIN youtrack_task l ON l.binding_id = b.id AND l.tombstoned_at IS NULL
JOIN task primary_task ON primary_task.id = l.task_id AND primary_task.project_id = b.project_id
  AND primary_task.tombstoned_at IS NULL AND primary_task.state IN ('completed', 'cancelled')
LEFT JOIN LATERAL (
  SELECT f.task_id FROM youtrack_follow_up f
  JOIN task more ON more.id = f.task_id AND more.project_id = b.project_id AND more.tombstoned_at IS NULL
  WHERE f.binding_id = b.id AND f.issue_id = l.issue_id AND f.tombstoned_at IS NULL
    AND more.state IN ('completed', 'cancelled')
  ORDER BY f.linked_at DESC, f.task_id DESC
  LIMIT 1
) latest ON true
JOIN task t ON t.id = coalesce(latest.task_id, primary_task.id)
WHERE NOT b.disconnected AND b.tombstoned_at IS NULL
  AND (sqlc.narg(project_id)::text IS NULL OR b.project_id = sqlc.narg(project_id)::text)
  AND (cardinality(b.issue_ids) = 0 OR l.issue_id = ANY(b.issue_ids))
  AND NOT (t.state = 'completed' AND (
    coalesce(t.acceptance_evidence->>'gap', '') <> '' OR EXISTS (
      SELECT 1 FROM youtrack_comment_work w
      WHERE w.binding_id = b.id AND w.issue_id = l.issue_id AND w.kind = 'gap' AND w.tombstoned_at IS NULL
        AND coalesce(w.task_id, l.task_id) = t.id
    )
  ))
  AND (CASE WHEN t.state = 'completed' THEN coalesce(t.accepted_at, t.state_at) ELSE t.state_at END)
      < sqlc.arg(observed_at)::timestamptz - interval '24 hours'
  AND NOT EXISTS (
    SELECT 1 FROM youtrack_follow_up f
    WHERE f.binding_id = b.id AND f.issue_id = l.issue_id AND f.tombstoned_at IS NULL
      AND (SELECT more.state FROM task more WHERE more.id = f.task_id AND more.tombstoned_at IS NULL) IN ('queued', 'in_progress', 'waiting', 'paused'))
  AND NOT coalesce(l.issue_resolved, EXISTS (
    SELECT 1 FROM youtrack_comment_work w
    WHERE w.binding_id = b.id AND w.issue_id = l.issue_id AND w.kind = 'accepted'
      AND w.confirmed_at IS NOT NULL AND w.tombstoned_at IS NULL
  ))
)
SELECT project_id, count(*) AS total,
       (array_agg(label ORDER BY rank) FILTER (WHERE rank <= 5))::text[] AS labels
FROM stale
GROUP BY project_id
ORDER BY project_id;


-- name: RulesHostOutboxes :many
SELECT o.id, o.last_seen_at, coalesce(o.payload->>'outbox','')::text AS outbox,
       coalesce(o.payload->>'lastCompleteOutboxAt','')::text AS last_complete_outbox_at,
       d.reported_at, jsonb_build_object('at',d.report->'at','outbox',d.report->'outbox',
           'outboxFailed',d.report->'outboxFailed') AS diagnosis
FROM host_observation o
LEFT JOIN host h ON h.host_id=o.id
LEFT JOIN host_diagnosis d ON d.host_id=o.id
WHERE h.state IS DISTINCT FROM 'removed';

-- name: RulesFlow :one
-- Flow of work (flow-* rules and the digest's Flow line, docs/designs/fleet-telemetry.md §6): agent run time,
-- closed tasks, the waiting share of the tasks closed in 24 hours (overall and by project), open tasks, failed tasks awaiting triage,
-- questions waiting for a person. A share of -1 is unknown.
WITH at AS (SELECT sqlc.arg(observed_at)::timestamptz AS t), runs AS (
 -- Live counts observed time. The digest keeps its existing confirmation window.
 SELECT e.started_at, CASE
   WHEN e.ended_at IS NOT NULL AND (NOT sqlc.arg(observed_only)::boolean OR e.observation='confirmed') THEN e.ended_at
   WHEN NOT sqlc.arg(observed_only)::boolean
     THEN greatest(e.started_at, least(at.t, coalesce(e.last_seen_at, e.started_at) + interval '10 minutes'))
   WHEN e.last_seen_at IS NOT NULL THEN least(e.ended_at, e.last_seen_at)
 END AS ended_at
 FROM execution e, at
 WHERE e.kind = 'agent_run' AND e.tombstoned_at IS NULL AND e.task_id IS NOT NULL AND e.started_at IS NOT NULL
   AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id)::text)
   AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(e.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
   AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(e.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
   -- The lower bound keeps the read on recent rows; a run older than 15 days is not counted.
   AND e.started_at < at.t AND e.started_at > at.t - interval '15 days' AND coalesce(e.ended_at, at.t) > at.t - interval '8 days'
   AND (e.ended_at > e.started_at OR (e.ended_at IS NULL AND e.state IN ('preparing', 'running') AND e.observation = 'confirmed'))
), live AS (
 -- Agent runs preparing or running that their host confirmed in the last 10 minutes; a preparing run has no start yet.
 SELECT e.id FROM execution e, at
 WHERE e.kind = 'agent_run' AND e.tombstoned_at IS NULL AND e.task_id IS NOT NULL AND e.ended_at IS NULL
   AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id)::text)
   AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(e.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
   AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(e.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
   AND e.state IN ('preparing', 'running') AND e.observation = 'confirmed'
   AND coalesce(e.last_seen_at, e.started_at) > at.t - interval '10 minutes' AND coalesce(e.last_seen_at, e.started_at) <= at.t
), tasks AS (
 SELECT t.id, t.project_id, t.state, t.held_by, t.created_at, t.state_at, coalesce(t.accepted_at, t.state_at) AS done_at
 FROM task t, at
 WHERE t.tombstoned_at IS NULL AND (sqlc.narg(project_id)::text IS NULL OR t.project_id = sqlc.narg(project_id)::text)
   AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(t.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
   AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(t.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
   -- Completed tasks are read for 8 days; every task in another state is read.
   AND (t.state <> 'completed' OR t.state_at > at.t - interval '8 days' OR t.accepted_at > at.t - interval '8 days')
), done AS (
 SELECT tasks.id, tasks.project_id, tasks.created_at, tasks.done_at FROM tasks, at
 WHERE tasks.state = 'completed' AND tasks.done_at > at.t - interval '24 hours' AND tasks.done_at <= at.t
), done_wait AS (
 SELECT d.id, d.project_id, extract(epoch FROM d.done_at - d.created_at)::float8 AS wall, coalesce((
  SELECT sum(extract(epoch FROM upper(r.during) - lower(r.during))) FROM (
   SELECT unnest(range_agg(tstzrange(e.started_at, least(x.ended_at, d.done_at), '[)'))) AS during
   FROM execution e
   -- An open run ends as in runs above.
   CROSS JOIN LATERAL (SELECT coalesce(e.ended_at, least(at.t, coalesce(e.last_seen_at, e.started_at) + interval '10 minutes')) AS ended_at) x
   WHERE e.task_id = d.id AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
     AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(e.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
     AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(e.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
     AND (e.ended_at IS NOT NULL OR (e.state IN ('preparing', 'running') AND e.observation = 'confirmed'))
     AND x.ended_at > e.started_at AND e.started_at < d.done_at
  ) r), 0)::float8 AS run
 FROM done d, at WHERE d.done_at > d.created_at
), untriaged AS (
 -- A failed task is history once its failure is acknowledged or retried (docs/contracts/task-lifecycle.md,
 -- Failed-task triage); it counts here while its triage decision is open.
 SELECT tasks.id, min(q.asked_at) AS asked_at FROM tasks JOIN question q ON q.task_id = tasks.id
 WHERE tasks.state = 'failed' AND q.state = 'open' AND q.tombstoned_at IS NULL AND q.data ? 'taskFailureTriage'
 GROUP BY tasks.id
), asked AS (
 -- A question that waits for the end of an observation window counts from that end: nobody can answer it before.
 SELECT greatest(q.asked_at, (q.data#>>'{wait,observeUntil}')::timestamptz) AS asked_at FROM question q
 WHERE q.tombstoned_at IS NULL AND q.state = 'open'
   AND (sqlc.narg(project_id)::text IS NULL OR q.project_id = sqlc.narg(project_id)::text)
   AND (sqlc.narg(project_ids)::text[] IS NULL OR coalesce(q.project_id, '-') = ANY(sqlc.narg(project_ids)::text[]))
   AND (sqlc.narg(exclude_project_ids)::text[] IS NULL OR NOT (coalesce(q.project_id, '-') = ANY(sqlc.narg(exclude_project_ids)::text[])))
   AND (q.kind = 'acceptance'
     OR (q.kind = 'operator_decision' AND coalesce(q.addressed_to,'') NOT LIKE 'bot:%'
         AND task_recovery_question_cause(q.kind::text,q.asked_by,q.data) IS NULL)
     OR (q.kind = 'agent_question' AND position('@' IN q.addressed_to) > 0))
)
SELECT
 coalesce((SELECT sum(greatest(0, extract(epoch FROM least(runs.ended_at, at.t) - greatest(runs.started_at, at.t - interval '3 hours'))))
   FROM runs WHERE runs.ended_at > at.t - interval '3 hours'), 0)::float8 AS run_secs_3h,
 coalesce((SELECT sum(greatest(0, extract(epoch FROM least(runs.ended_at, at.t) - greatest(runs.started_at, at.t - interval '24 hours'))))
   FROM runs WHERE runs.ended_at > at.t - interval '24 hours'), 0)::float8 AS run_secs_day,
 coalesce((SELECT sum(greatest(0, extract(epoch FROM least(runs.ended_at, at.t - interval '24 hours') - greatest(runs.started_at, at.t - interval '8 days'))))
   FROM runs WHERE runs.started_at < at.t - interval '24 hours' AND runs.ended_at > at.t - interval '8 days'), 0)::float8 AS run_secs_week,
 (SELECT count(*) FROM live)::bigint AS live_runs,
 (SELECT count(*) FROM done)::bigint AS closed_day,
 (SELECT count(*) FROM tasks WHERE tasks.state = 'completed' AND tasks.done_at > at.t - interval '8 days'
   AND tasks.done_at <= at.t - interval '24 hours')::bigint AS closed_week,
 coalesce((SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY greatest(0, 1 - w.run / w.wall)) FROM done_wait w), -1)::float8 AS closed_wait_share,
 coalesce((SELECT count(*) FROM (
   SELECT w.project_id FROM done_wait w GROUP BY w.project_id
   HAVING count(*) >= 3 AND percentile_cont(0.5) WITHIN GROUP (ORDER BY greatest(0, 1 - w.run / w.wall)) > 0.75
  ) slow), 0)::bigint AS wait_projects,
 coalesce((SELECT max(share) FROM (
   SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY greatest(0, 1 - w.run / w.wall)) AS share
   FROM done_wait w GROUP BY w.project_id HAVING count(*) >= 3
  ) worst), -1)::float8 AS wait_worst_share,
 (SELECT count(*) FROM tasks WHERE tasks.state IN ('queued', 'in_progress') AND tasks.held_by IS NULL)::bigint AS active,
 (SELECT count(*) FROM tasks WHERE tasks.state = 'waiting')::bigint AS waiting,
 (SELECT count(*) FROM untriaged)::bigint AS failed,
 (SELECT count(*) FROM untriaged WHERE untriaged.asked_at < at.t - interval '24 hours')::bigint AS failed_stale,
 (SELECT count(*) FROM asked)::bigint AS asked,
 (SELECT count(*) FROM asked WHERE asked.asked_at < at.t - interval '4 hours')::bigint AS asked_stale,
 coalesce((SELECT extract(epoch FROM at.t - min(asked.asked_at)) FROM asked), 0)::float8 AS asked_oldest_secs
FROM at;

-- name: RulesOwnerQuestions :many
WITH bounds AS (
 SELECT sqlc.arg(observed_at)::timestamptz AS observed,
        date_trunc('day', sqlc.arg(observed_at)::timestamptz, 'UTC') AS today,
        '2026-12-08 00:00 UTC'::timestamptz AS decision
), questions AS (
 SELECT q.id, q.code, q.project_id, q.asked_at, q.state = 'open' AS is_open,
        coalesce(q.data->>'blocker', '')::text AS blocker,
        coalesce(q.data->>'escalation', '')::text AS escalation,
        q.asked_at >= b.today AS asked_today,
        -- An agent or a person took the question back while its task went on. Fleet's own withdrawals carry no actor, its
        -- own name or the automatic mark; those at the end of the task say nothing about the routing either.
        q.state = 'withdrawn' AND q.answered_at IS NULL AND q.answer IS NULL AND q.updated_at <= b.observed
          AND coalesce(q.data#>>'{withdrawal,actor}', 'fleet') <> 'fleet' AND q.data#>>'{withdrawal,actor}' NOT LIKE 'system:%'
          AND coalesce(q.data#>>'{withdrawal,automatic}', '') <> 'true'
          AND NOT EXISTS (SELECT 1 FROM task t WHERE t.id = q.task_id AND t.state IN ('completed', 'cancelled', 'failed')
            AND t.state_at <= q.updated_at) AS withdrawn,
        q.updated_at >= b.today AS updated_today,
        q.state <> 'open' AND coalesce(q.answered_at, q.updated_at)
          BETWEEN b.decision AND b.observed AS closed_since_decision,
        q.asked_at >= b.decision AS asked_since_decision
 FROM question q CROSS JOIN bounds b
 WHERE q.addressed_to = sqlc.arg(owner_email)::text AND q.tombstoned_at IS NULL
   AND q.asked_at <= b.observed
   AND (sqlc.narg(project_id)::text IS NULL OR q.project_id = sqlc.narg(project_id)::text)
   AND (q.state = 'open' OR q.asked_at >= b.today OR q.updated_at >= b.today
     OR (sqlc.narg(project_id)::text IS NULL AND (q.asked_at >= b.decision OR q.updated_at >= b.decision)))
)
SELECT id, code, project_id, asked_at, is_open, blocker, escalation, asked_today,
       (withdrawn AND updated_today) AS withdrawn_today, withdrawn,
       (sqlc.narg(project_id)::text IS NULL
        AND ((blocker = 'technical' AND (is_open OR asked_since_decision OR closed_since_decision))
             OR (withdrawn AND closed_since_decision))
        AND NOT EXISTS (
          SELECT 1 FROM problem p
          WHERE (p.cause = sqlc.arg(cause_prefix)::text AND coalesce(p.data->'coveredQuestionIds', '[]'::jsonb) ? questions.id)
             OR (p.state = 'closed' AND (
                  p.cause = sqlc.arg(cause_prefix)::text || ':' || questions.id
                  OR (p.cause = sqlc.arg(cause_prefix)::text AND coalesce(p.data->'questionIds', '[]'::jsonb) ? questions.id)
                ))
        )) AS finding
FROM questions;
