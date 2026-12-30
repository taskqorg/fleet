-- name: TriggerRevisionGet :one
SELECT settings, provenance FROM trigger_revision WHERE trigger_id = $1 AND revision = $2;

-- name: TriggerRevisionInsert :exec
INSERT INTO trigger_revision(trigger_id, revision, settings, provenance) VALUES ($1, $2, $3, $4)
ON CONFLICT (trigger_id, revision) DO NOTHING;

-- Triggers (triggers.go; migration 106; docs/designs/fleet-triggers.md): timed and change wakes of a session or a bot.

-- name: TriggerGetFields :one
SELECT id, session_id, bot_id, project_id, revision, name, preset_id, text, when_kind, every_ms, daily_time,
       daily_zone, if_changed, enabled, effective_since, change_cursor, next_at, last_slot, fires,
       last_fire_at, quiet_checks, quiet_since, last_error, limits_signaled, created_at,
       observed_schedule_day, scheduled_fires, delivery_watch, shadow, enabled_by, op, op_input
FROM trigger WHERE id = $1;

-- name: TriggerListFields :many
-- The triggers of one target with the last wake each one caused (bot targets only): the run of its newest message in the
-- bot's conversations, or its newest skipped wake (trigger_log), whichever is later.
SELECT t.id, t.session_id, t.bot_id, t.project_id, t.revision, t.name, t.preset_id, t.text, t.when_kind,
       t.every_ms, t.daily_time, t.daily_zone, t.if_changed, t.enabled, t.effective_since, t.change_cursor,
       t.next_at, t.last_slot, t.fires, t.last_fire_at, t.quiet_checks, t.quiet_since, t.last_error,
       t.limits_signaled, t.created_at, t.observed_schedule_day, t.scheduled_fires, t.delivery_watch,
       t.shadow, t.enabled_by, t.op, t.op_input,
       coalesce(r.state, '')::text AS last_state,
       coalesce(r.observation, '')::text AS last_observation,
       coalesce(r.reason, '')::text AS last_reason,
       coalesce(r.at, 'epoch'::timestamptz)::timestamptz AS last_run_at
FROM trigger t
LEFT JOIN LATERAL (
  SELECT x.state, x.observation, x.reason, x.at FROM (
    (SELECT (CASE WHEN e.state = 'preparing' THEN 'queued' ELSE e.state::text END) AS state, e.observation::text AS observation,
            coalesce(e.problem, '') AS reason, coalesce(e.started_at, e.updated_at) AS at
     FROM (
       -- Order the indexed candidates before checking session, instance, and execution visibility.
       SELECT m.session_id, m.execution_id, m.payload, m.updated_at, m.seq
       FROM message m WHERE m.trigger_id = t.id AND m.execution_id IS NOT NULL
       ORDER BY m.seq DESC OFFSET 0
     ) m
     JOIN LATERAL (
       SELECT e.state, e.observation, e.problem, e.started_at, e.updated_at
       FROM execution e WHERE e.id = m.execution_id OFFSET 0
     ) e ON true
     WHERE (SELECT s.bot_id FROM session s WHERE s.id = m.session_id) = t.bot_id
       AND (m.payload->'botWake'->>'instance' = (extract(epoch FROM t.created_at)*1000000)::bigint::text
         OR (m.payload->'botWake'->>'instance' IS NULL AND coalesce(
           (SELECT min(q.created_at) FROM queued_message q WHERE q.execution_id = m.execution_id
            AND q.session_id = m.session_id AND q.payload->>'triggerId' = t.id), m.updated_at) >= t.created_at))
     ORDER BY m.seq DESC LIMIT 1)
    UNION ALL
    (SELECT coalesce(l.state, CASE l.reason WHEN 'failed' THEN 'failed' WHEN 'skipped' THEN 'skipped'
               WHEN 'paused' THEN 'skipped' ELSE 'unknown' END),
            CASE WHEN l.state IS NOT NULL OR l.reason IN ('failed', 'skipped', 'paused')
              THEN 'confirmed' ELSE 'unconfirmed' END, l.reason, l.at
     FROM trigger_log l WHERE l.trigger_id = t.id AND l.bot_id = t.bot_id AND l.project_id = t.project_id
       AND l.at >= t.created_at AND l.reason <> 'shadow'
     ORDER BY l.at DESC LIMIT 1)
  ) x ORDER BY x.at DESC LIMIT 1
) r ON t.bot_id IS NOT NULL
WHERE (sqlc.narg(session_id)::text IS NOT NULL AND t.session_id = sqlc.narg(session_id))
   OR (sqlc.narg(bot_id)::text IS NOT NULL AND t.bot_id = sqlc.narg(bot_id))
ORDER BY lower(t.name), t.id;

-- name: TriggerDueFields :many
-- Enabled timed triggers whose target is live; the pass decides from the time and zone which are due.
SELECT t.id, t.session_id, t.bot_id, t.project_id, t.revision, t.name, t.preset_id, t.text, t.when_kind,
       t.every_ms, t.daily_time, t.daily_zone, t.if_changed, t.enabled, t.effective_since, t.change_cursor,
       t.next_at, t.last_slot, t.fires, t.last_fire_at, t.quiet_checks, t.quiet_since, t.last_error,
       t.limits_signaled, t.created_at, t.observed_schedule_day, t.scheduled_fires, t.delivery_watch,
       t.shadow, t.enabled_by, t.op, t.op_input
FROM trigger t
LEFT JOIN session s ON s.id = t.session_id
LEFT JOIN bot b ON b.id = t.bot_id
WHERE t.enabled AND t.when_kind <> 'manual'
  AND (t.session_id IS NULL OR s.tombstoned_at IS NULL)
  AND (t.bot_id IS NULL OR b.tombstoned_at IS NULL)
ORDER BY t.id;

-- name: TriggerCreate :execrows
INSERT INTO trigger(id, session_id, bot_id, project_id, revision, name, preset_id, text, when_kind, every_ms, daily_time,
                    daily_zone, if_changed, enabled, effective_since, change_cursor, next_at, delivery_watch, shadow, enabled_by,
                    op, op_input)
VALUES (@id, sqlc.narg(session_id), sqlc.narg(bot_id), sqlc.narg(project_id), 1, @name, @preset_id, @text, @when_kind,
        sqlc.narg(every_ms), @daily_time, @daily_zone, @if_changed::text[], @enabled, @effective_since, @change_cursor,
        sqlc.narg(next_at), @delivery_watch, @shadow, @enabled_by, @op, sqlc.narg(op_input))
ON CONFLICT (id) DO NOTHING;

-- name: TriggerUpdate :execrows
UPDATE trigger
SET revision = revision + 1, name = @name, preset_id = @preset_id, text = @text, when_kind = @when_kind,
    every_ms = sqlc.narg(every_ms), daily_time = @daily_time, daily_zone = @daily_zone, if_changed = @if_changed::text[],
    enabled = @enabled, enabled_by = @enabled_by, scheduled_fires = CASE WHEN effective_since = @effective_since THEN scheduled_fires ELSE '{}' END,
    effective_since = @effective_since, change_cursor = @change_cursor, next_at = sqlc.narg(next_at),
    delivery_watch = @delivery_watch, shadow = @shadow,
    observed_schedule_day = CASE WHEN effective_since = @effective_since THEN observed_schedule_day END,
    last_slot = CASE WHEN when_kind = @when_kind THEN last_slot ELSE '' END -- a slot of another kind would block the new one
WHERE id = @id AND revision = @revision;

-- name: TriggerDelete :execrows
DELETE FROM trigger WHERE id = @id AND revision = @revision;

-- name: TriggerDeleteIDs :exec
DELETE FROM trigger WHERE id = ANY(@ids::text[]);

-- name: TriggerState :execrows
-- A pass updates state only while its effective schedule is still installed.
UPDATE trigger
SET change_cursor = @change_cursor, next_at = sqlc.narg(next_at), last_slot = @last_slot, fires = @fires,
    last_fire_at = sqlc.narg(last_fire_at), quiet_checks = @quiet_checks, quiet_since = sqlc.narg(quiet_since),
    last_error = sqlc.narg(last_error), limits_signaled = @limits_signaled::text[],
    observed_schedule_day = coalesce(sqlc.narg(observed_schedule_day), observed_schedule_day)
WHERE id = @id AND effective_since = @observed_effective_since;

-- name: TriggerSetOp :exec
-- Beside TriggerCreate and TriggerUpdate, in the same transaction: the operation the entry calls and its input.
UPDATE trigger SET op = @op::text, op_input = sqlc.narg(op_input) WHERE id = @id::text;

-- name: TriggerSetError :exec
UPDATE trigger SET last_error = @error::text WHERE id = @id::text;

-- name: TriggerShareCursor :exec
-- After a fire the target has seen every change its change triggers watch up to the cursor: they all start from there.
UPDATE trigger AS target
SET change_cursor = @change_cursor
FROM (SELECT unnest(@ids::text[]) AS id, unnest(@revisions::int[]) AS revision) AS checked
WHERE target.id = checked.id AND target.revision = checked.revision AND target.enabled AND NOT target.shadow
  AND cardinality(target.if_changed) > 0 AND target.change_cursor <> @change_cursor
  AND NOT EXISTS (
    SELECT 1 FROM change current
    JOIN change observed ON observed.seq = @change_cursor
    WHERE current.seq = target.change_cursor AND (current.xid, current.seq) > (observed.xid, observed.seq)
  );

-- name: SessionTriggerChangesReceived :many
-- A pending or cancelled queue item has no conversation message and has not covered the change.
SELECT r.change_seq FROM session_trigger_change_receipt r
WHERE r.session_id = $1 AND r.change_seq = ANY(sqlc.arg(change_seqs)::bigint[])
  AND EXISTS (
    SELECT 1 FROM message m
    WHERE m.session_id = r.session_id AND m.request_id = r.request_id
      AND m.source = 'trigger' AND m.tombstoned_at IS NULL
  );

-- name: SessionTriggerChangesRecord :exec
INSERT INTO session_trigger_change_receipt(session_id, change_seq, request_id)
SELECT @session_id, unnest(sqlc.arg(change_seqs)::bigint[]), @request_id
ON CONFLICT (change_seq, session_id) DO UPDATE SET request_id = excluded.request_id;

-- name: TriggerWakeQueued :one
-- A trigger message still queued for the session: when it starts, the session reads its focus anyway, and the next
-- fire after it lists every change since.
SELECT EXISTS (SELECT 1 FROM queued_message WHERE session_id = $1 AND state = 'queued' AND payload ? 'triggerId');

-- name: TriggerLegacyWakeExists :one
-- A pass interrupted by a release may already have admitted this slot with its old request key.
SELECT EXISTS (
  SELECT 1 FROM message m JOIN session s ON s.id = m.session_id
  WHERE m.request_id = @request_id AND coalesce(
    (SELECT min(q.created_at) FROM queued_message q WHERE q.execution_id = m.execution_id
     AND q.session_id = m.session_id AND q.request_id = m.request_id), m.updated_at) >= @created_at
    AND (s.id = sqlc.narg(session_id) OR s.bot_id = sqlc.narg(bot_id))
  UNION ALL
  SELECT 1 FROM queued_message m JOIN session s ON s.id = m.session_id
  WHERE m.request_id = @request_id AND m.created_at >= @created_at AND m.state = 'queued'
    AND (s.id = sqlc.narg(session_id) OR s.bot_id = sqlc.narg(bot_id))
);

-- name: TriggerLogSkip :exec
-- A bot wake of this trigger that did not run (the bot paused): the trigger's log, not a run.
-- The request key includes the trigger instance. Match old-format retries only within the same instance.
-- A scheduled slot keeps its own row. A change wake of a paused bot recurs every pass while its cause stays, so it
-- gets one row per trigger and cause for each pause (T-FLT-771).
INSERT INTO trigger_log(trigger_id, request_id, project_id, reason, cause, state, trigger_name, trigger_revision, bot_id)
SELECT @trigger_id, @request_id, sqlc.narg(project_id), @reason, sqlc.narg(cause), 'skipped',
       sqlc.narg(trigger_name), sqlc.narg(trigger_revision), sqlc.narg(bot_id)
WHERE NOT EXISTS (
  SELECT 1 FROM trigger_log l
  WHERE l.trigger_id = @trigger_id AND l.request_id = @legacy_request_id
    AND l.bot_id = sqlc.narg(bot_id) AND l.project_id = sqlc.narg(project_id)
    AND l.at >= @trigger_created_at::timestamptz
) AND NOT (@reason::text = 'paused' AND sqlc.narg(cause)::text IS DISTINCT FROM 'schedule' AND EXISTS (
  SELECT 1 FROM trigger_log l JOIN bot b ON b.id = l.bot_id
  WHERE l.trigger_id = @trigger_id AND l.bot_id = sqlc.narg(bot_id) AND l.state = 'skipped' AND l.reason = 'paused'
    AND l.cause IS NOT DISTINCT FROM sqlc.narg(cause) AND l.at >= coalesce(b.paused_at, l.at)
))
ON CONFLICT (trigger_id, request_id) DO NOTHING;

-- name: TriggerSubjectScope :one
-- A bot's conversation for one subject (a problem, a question): its bot and subject; a session trigger on it sees
-- only the tasks it works (bot_task with its session), not the whole project (triggerChanges).
SELECT coalesce(bot_id, '')::text AS bot_id, coalesce(subject, '')::text AS subject FROM session WHERE id = $1;

-- name: TriggerSubjectTasks :many
SELECT task_id FROM bot_task WHERE session_id = $1 AND tombstoned_at IS NULL;

-- name: TriggerOverviewFields :many
-- A visible trigger must also have a visible, live target, or call an operation. Do not return the trigger's message text to the client.
SELECT t.id, t.session_id, t.bot_id, t.project_id, t.revision, t.name, t.preset_id, t.text, t.when_kind,
       t.every_ms, t.daily_time, t.daily_zone, t.if_changed, t.enabled, t.effective_since, t.change_cursor,
       t.next_at, t.last_slot, t.fires, t.last_fire_at, t.quiet_checks, t.quiet_since, t.last_error,
       t.limits_signaled, t.created_at, t.observed_schedule_day, t.scheduled_fires, t.delivery_watch,
       t.shadow, t.enabled_by, t.op, t.op_input,
       coalesce(nullif(br.name, ''), nullif(b.code, ''), nullif(s.title, ''), nullif(s.code, ''), 'Conversation')::text AS target_name,
       coalesce(b.paused, false)::boolean AS bot_paused,
       coalesce(p.overdue_seq, 0)::bigint AS overdue_seq,
       coalesce(p.runaway_seq, 0)::bigint AS runaway_seq,
       coalesce(p.overdue_owner, '')::text AS overdue_owner,
       coalesce(p.runaway_owner, '')::text AS runaway_owner
FROM trigger t
LEFT JOIN session s ON s.id = t.session_id AND s.tombstoned_at IS NULL
LEFT JOIN bot b ON b.id = coalesce(t.bot_id, s.bot_id) AND b.tombstoned_at IS NULL
LEFT JOIN bot_revision br ON br.bot_id = b.id AND br.revision = b.revision
LEFT JOIN LATERAL (
  SELECT max(p.seq) FILTER (WHERE p.rule = 'overdue') AS overdue_seq,
         max(p.seq) FILTER (WHERE p.rule = 'runaway') AS runaway_seq,
         max(obr.name) FILTER (WHERE p.rule = 'overdue') AS overdue_owner,
         max(obr.name) FILTER (WHERE p.rule = 'runaway') AS runaway_owner
  FROM problem p
  LEFT JOIN bot ob ON ob.id = p.owner_bot_id AND ob.tombstoned_at IS NULL
  LEFT JOIN bot_revision obr ON obr.bot_id = ob.id AND obr.revision = ob.revision
  WHERE p.state = 'open' AND p.cause IN ('problem:trigger:overdue:' || t.id, 'problem:trigger:runaway:' || t.id)
) p ON true
WHERE s.id IS NOT NULL OR b.id IS NOT NULL OR t.op <> ''
ORDER BY lower(t.name), t.id;

-- name: TriggerRecordScheduledFire :exec
-- Keep only the monitoring window and fence a split send finishing after a schedule edit.
UPDATE trigger
SET scheduled_fires = array_append(ARRAY(SELECT fired_at FROM unnest(scheduled_fires) AS fired_at WHERE fired_at > @since::timestamptz), @fired_at::timestamptz)
WHERE id = @id AND effective_since = @effective_since AND NOT (@fired_at::timestamptz = ANY(scheduled_fires));

-- name: TriggerMonitorWake :exec
-- Signal coverage changes even when the scheduler had no fire or quiet check to write.
WITH published AS (
  INSERT INTO change (kind, id, project_id, session_id, op)
  SELECT DISTINCT 'trigger', coalesce(project_id, session_id), project_id,
    CASE WHEN project_id IS NULL THEN session_id END, 'U'
  FROM trigger
  WHERE enabled AND when_kind <> 'manual'
  RETURNING id
)
SELECT fleet_enqueue_wake('fleet_change', '') WHERE EXISTS (SELECT 1 FROM published);

-- name: TriggerLogShadow :exec
INSERT INTO trigger_log(trigger_id, request_id, project_id, reason, cause, trigger_revision, bot_id)
VALUES (@trigger_id, @request_id, sqlc.narg(project_id), 'shadow', @cause, @trigger_revision, sqlc.narg(bot_id))
ON CONFLICT (trigger_id, request_id) DO NOTHING;

-- name: NightlyCheck :one
-- The task a nightly check's bot made for the firing (or an older one that was still open then), the steps its runs
-- reached, and whether and why its newest run waits or failed. Without a task the runs are the bot's own turns since the
-- firing. Receipts are read by their generated source key: an index on a value expression is read whole under RLS.
WITH t AS (
  SELECT t.id, t.code, t.accepted_at FROM bot_task b JOIN task t ON t.id = b.task_id AND t.tombstoned_at IS NULL
  WHERE b.bot_id = @bot_id::text AND b.link_kind = 'created'
    AND (t.created_at >= @fired_at::timestamptz OR t.accepted_at >= @fired_at::timestamptz
      OR t.state NOT IN ('completed', 'failed', 'cancelled')
      OR t.state IN ('failed', 'cancelled') AND t.updated_at >= @fired_at::timestamptz)
  ORDER BY t.created_at DESC LIMIT 1
), run AS (
  SELECT e.id, e.seq, e.state, e.started_at, e.problem, e.data->>'waitDetail' AS wait FROM execution e
  WHERE e.kind = 'agent_run' AND e.tombstoned_at IS NULL AND (e.task_id = (SELECT id FROM t) OR e.review_task_id = (SELECT id FROM t)
    OR (NOT EXISTS (SELECT 1 FROM t) AND e.bot_id = @bot_id::text AND e.updated_at >= @fired_at::timestamptz))
), receipt AS (
  SELECT a.field FROM run JOIN audit_log a ON a.publishing_receipt_source_key = md5(run.id)
  WHERE a.value->>'sourceExecutionId' = run.id AND a.target LIKE 'publishing:%'
    AND a.field IN ('publish_draft', 'record_code_review') AND coalesce(a.value->>'error', '') = ''
)
SELECT coalesce((SELECT id FROM t), '')::text AS task_id, coalesce((SELECT code FROM t), '')::text AS code,
  EXISTS (SELECT 1 FROM t WHERE accepted_at IS NOT NULL) AS accepted,
  EXISTS (SELECT 1 FROM run WHERE started_at IS NOT NULL) AS started,
  EXISTS (SELECT 1 FROM receipt WHERE field = 'publish_draft') AS published,
  EXISTS (SELECT 1 FROM receipt WHERE field = 'record_code_review') AS reviewed,
  coalesce((SELECT state = 'preparing' FROM run ORDER BY seq DESC LIMIT 1), false)::boolean AS waiting,
  coalesce((SELECT CASE WHEN state = 'preparing' THEN wait ELSE problem END FROM run ORDER BY seq DESC LIMIT 1), '')::text AS reason;
