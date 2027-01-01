-- name: TaskStallSignals :many
WITH signals AS (
  SELECT t.id AS task_id, t.project_id, t.code, t.title,
    coalesce(lease.execution_id,e.id,CASE WHEN age.kind <> '' THEN age.id END,'')::text AS execution_id, coalesce(q.id,'')::text AS question_id,
    coalesce(lease.kind,e.recovery_kind,CASE WHEN age.kind <> '' THEN 'stalled' END,'')::text AS recovery_kind,
    coalesce(e.blocker,'')::text AS blocker,
    coalesce(dp.root_reason,'')::text AS root_reason,
    coalesce(dp.reason_code,'')::text AS reason_code,
    coalesce(dp.gap_refusal_reason,'')::text AS gap_refusal_reason,
    CASE WHEN q.id IS NOT NULL THEN 'question'
         WHEN lease.kind IS NOT NULL THEN lease.kind
         WHEN e.id IS NOT NULL THEN 'blocked'
         WHEN age.kind <> '' THEN age.kind
         WHEN dp.kind <> '' THEN dp.kind
         ELSE '' END::text AS stall_kind,
    CASE WHEN q.id IS NOT NULL THEN 'Waiting for an overdue human answer'
         WHEN lease.kind IS NOT NULL THEN lease.reason
         WHEN e.id IS NOT NULL THEN coalesce(nullif(e.summary,''), 'The worker could not continue')
         WHEN age.kind <> '' THEN age.reason
         WHEN dp.kind <> '' THEN dp.reason
         ELSE '' END::text AS reason,
    coalesce(q.asked_at + make_interval(secs => sqlc.arg(question_secs)::float8), lease.since, e.reported_at,
      CASE WHEN age.kind <> '' THEN age.since END, CASE WHEN dp.kind <> '' THEN dp.since END)::timestamptz AS since
  FROM task t
  LEFT JOIN LATERAL (
    -- A task waiting for delivery proof past the window names the proof it waits for and since when. When the
    -- reducer could not start the proof's work (its open delivery recovery Problem, e.g. the run budget), the wait is
    -- a stall at once and names that blocker (T-FLT-1121).
    SELECT 'delivery_proof'::text AS kind,
      CASE WHEN d.wait_reason IN ('awaiting result','awaiting recovery') THEN 'The delivered task cannot be closed'
        WHEN d.wait_reason LIKE 'awaiting live-check proof%' THEN 'Waiting for a passing live check'
        ELSE 'Waiting for merge or installation confirmation' END || ' since ' || to_char(coalesce(blocker.stall_since, d.state_at) AT TIME ZONE 'UTC','YYYY-MM-DD HH24:MI') || ' UTC'
        || coalesce(': ' || nullif(blocker.reason,''), '') AS reason,
      blocker.reason AS root_reason, blocker.reason_code, blocker.gap_refusal_reason,
      coalesce(blocker.stall_since, d.state_at) AS since,
      d.wait_reason IN ('awaiting result','awaiting recovery') AS refused
    FROM task d
    LEFT JOIN LATERAL (
      SELECT nullif(coalesce(bp.data->>'rootReason',
        regexp_replace(bp.data->>'reason',
          '^((The delivered task cannot be closed|Waiting for (live-check|delivery) proof) since [0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2} UTC(: |$))+', '')), '') AS reason,
        bp.data->>'reasonCode' AS reason_code, bp.data->>'gapRefusalReason' AS gap_refusal_reason,
        bp.stall_since
      FROM problem bp
      WHERE bp.cause IN ('problem:task-recovery:'||d.id||':delivery', 'problem:task-recovery:'||d.id||':delivery_proof')
        AND bp.state='open' AND bp.tombstoned_at IS NULL
      ORDER BY (bp.cause='problem:task-recovery:'||d.id||':delivery') DESC, bp.seq DESC LIMIT 1
    ) blocker ON true
    WHERE d.id=t.id AND d.state='waiting' AND (
      d.wait_reason IN ('awaiting delivery proof (project delivery observer)',
        'awaiting live-check proof (authorized verification execution)')
      AND (d.state_at <= sqlc.arg(now_at)::timestamptz - make_interval(secs => sqlc.arg(delivery_proof_secs)::float8)
        OR blocker.reason IS NOT NULL)
      -- A delivered task whose open delivery Problem keeps it from closing. Its refusal outranks the last run's report
      -- and an acceptance offer that Fleet cannot take.
      OR d.wait_reason IN ('awaiting result','awaiting recovery') AND blocker.reason IS NOT NULL
      AND EXISTS (SELECT 1 FROM task_delivery_result p WHERE p.task_id=d.id AND p.proof->>'delivered'='true'))
  ) dp ON true
  -- Failure and age signals use the same latest primary run. Pick it once
  -- before reading command or event history.
  LEFT JOIN LATERAL (
    SELECT ex.id, ex.state, ex.observation, ex.host_id, ex.started_at, ex.ended_at, ex.updated_at, ex.data
    FROM execution ex
    WHERE ex.task_id=t.id AND ex.kind='agent_run' AND ex.tombstoned_at IS NULL
      AND task_primary_attempt(ex)
      -- Legacy detached reviews may have no parent. Require recorded review purpose and checkout.
      AND NOT EXISTS (
        SELECT 1 FROM session s WHERE s.id=ex.session_id
          AND s.payload @> '{"access":"read","branch":false}'
          AND (s.payload->>'role'='reviewer' OR s.payload->>'preset'='review'
            OR coalesce(s.payload->>'reviewChoice','')<>'')
      )
    ORDER BY ex.seq DESC LIMIT 1
  ) ex ON true
  LEFT JOIN LATERAL (
    SELECT ex.id::text AS id, CASE WHEN ex.data->>'missingCapability' IS NOT NULL THEN 'blocked: missing capability '||(ex.data->>'missingCapability') WHEN ex.data#>>'{runHealth,work,nothingDelivered}'='true' THEN 'Nothing delivered' ELSE coalesce(nullif(ex.data->'report'->>'summary',''),
        CASE WHEN ex.state='failed' AND ex.started_at IS NULL THEN 'The worker failed to start'
             WHEN ex.state='failed' THEN 'The last worker execution failed'
             ELSE 'The worker reported that the task is incomplete' END) END AS summary,
      CASE WHEN ex.data->>'missingCapability' IS NOT NULL THEN 'missing_capability' WHEN ex.data#>>'{runHealth,work,nothingDelivered}'='true' THEN 'nothing_delivered'
           WHEN ex.state='failed' AND ex.started_at IS NULL THEN 'start'
           WHEN ex.state='failed' THEN 'failed'
           ELSE 'incomplete' END::text AS blocker,
      CASE WHEN ex.data->'report'->>'outcome'='failed' THEN 'worker_incomplete' ELSE 'run_failed' END::text AS recovery_kind,
      CASE WHEN jsonb_typeof(ex.data->'report'->'at')='number'
        THEN to_timestamp((ex.data->'report'->>'at')::double precision / 1000)
        ELSE coalesce(ex.ended_at,ex.updated_at) END AS reported_at,
      ex.observation = 'confirmed' AND
        (ex.state = 'failed' OR
          (ex.state IN ('succeeded','cancelled') AND ex.data->'report'->>'outcome' = 'failed'))
        AND NOT EXISTS (
          SELECT 1 FROM task_delivery_verification v
          JOIN task_delivery_result p ON p.task_id=v.task_id AND p.verification_key=v.verification_key
          WHERE v.execution_id=ex.id AND p.proof->>'delivered'='true'
        ) AS blocked
  ) e ON e.blocked AND dp.refused IS NOT TRUE
  LEFT JOIN LATERAL (
    SELECT qq.id, qq.asked_at FROM question qq
    WHERE qq.task_id=t.id AND qq.state='open' AND qq.tombstoned_at IS NULL
      -- Owner classes, and any other question that makes the task wait (an agent's plain question is class information,
      -- which no inbox shows): the ladder must reach someone who can answer it.
      AND (qq.class IN ('owner_action', 'owner_decision')
        OR qq.kind <> 'acceptance' AND qq.class <> 'coordinator' AND question_blocks_work(qq.holds_work, qq.id, qq.task_id, qq.data))
      AND coalesce(qq.addressed_to,'') NOT LIKE 'bot:%'
      AND NOT (qq.data ? 'stallEscalation')
      AND (qq.kind <> 'acceptance' OR dp.refused IS NOT TRUE)
      AND (qq.data->'deliveryTarget'->>'reason') IS DISTINCT FROM 'project-forge-permission-denied'
      AND task_recovery_question_cause(qq.kind::text, qq.asked_by, qq.data) IS NULL
      AND qq.asked_at <= sqlc.arg(now_at)::timestamptz - make_interval(secs => sqlc.arg(question_secs)::float8)
    ORDER BY qq.asked_at, qq.seq LIMIT 1
  ) q ON true
  LEFT JOIN LATERAL (
    -- Only the lifecycle reducer opens the episode, after attempting settlement.
    SELECT 'recovery_exhausted'::text AS kind, p.data->>'executionId' AS execution_id,
      p.data->>'reason' AS reason, p.stall_since AS since
    FROM task_recovery r JOIN problem p ON p.cause='problem:task-recovery:'||r.task_id||':recovery_exhausted'
    WHERE r.task_id=t.id AND task_recovery_deadline(r)=p.stall_since AND r.deadline<=sqlc.arg(now_at)::timestamptz
      AND p.state='open' AND t.state='waiting' AND t.wait_reason IN ('awaiting result','awaiting recovery',
      'awaiting delivery proof (project delivery observer)','awaiting live-check proof (authorized verification execution)')
      AND NOT EXISTS (SELECT 1 FROM question qq WHERE qq.task_id=t.id AND qq.state='open'
        AND qq.tombstoned_at IS NULL AND qq.id IS DISTINCT FROM p.question_id AND qq.kind <> 'rating'
        AND (qq.class <> 'information' OR qq.addressed_to LIKE 'bot:%'))
      AND NOT EXISTS (SELECT 1 FROM task_dependency d LEFT JOIN task b ON b.id=d.depends_on_task_id
        WHERE d.task_id=t.id AND d.kind='blocks' AND NOT task_result_ready(b.id))
      AND NOT EXISTS (SELECT 1 FROM execution x WHERE x.kind NOT IN ('child_agent','tool_run') AND x.tombstoned_at IS NULL
        AND x.state IN ('preparing','running','waiting') AND (x.task_id=t.id OR (x.task_id IS NULL AND EXISTS (
          SELECT 1 FROM session s WHERE s.id=x.session_id AND s.task_id=t.id))))
      AND NOT EXISTS (SELECT 1 FROM queued_message m JOIN session s ON s.id=m.session_id
        WHERE coalesce(nullif(m.task_id,''),s.task_id)=t.id AND m.tombstoned_at IS NULL AND m.state IN ('queued','steering'))
  ) lease ON true
  -- Legacy commands predate this coordinator's placement recording. Their
  -- mutable command timestamp cannot restart the clock after this boot.
  LEFT JOIN LATERAL (SELECT coalesce(
    CASE WHEN ex.data->>'handoffPlacedAt' ~ '^[0-9]{1,15}$'
      THEN to_timestamp((ex.data->>'handoffPlacedAt')::float8 / 1000) END,
    LEAST(c.updated_at, sqlc.arg(started)::timestamptz)) AS at, c.handed_out FROM command c
    WHERE ex.state IN ('preparing','cancelled') AND c.execution_id=ex.id
      AND c.kind='start' AND c.host_id IS NOT NULL ORDER BY c.seq DESC LIMIT 1) placed ON true
  LEFT JOIN LATERAL (SELECT ev.updated_at AS at FROM event ev
    WHERE ex.state IN ('preparing','cancelled','running') AND ev.execution_id=ex.id
    ORDER BY ev.seq DESC LIMIT 1) last_ev ON true
  LEFT JOIN LATERAL (
    SELECT bool_or(w.resumed_at IS NULL) AS parked, max(w.resumed_at) AS resumed_at
    FROM heavy_command_wait w JOIN host_observation h ON h.id=w.host_id
    WHERE ex.state='running' AND w.execution_id=ex.id AND w.host_id=ex.host_id
      AND h.last_seen_at > sqlc.arg(now_at)::timestamptz - interval '5 minutes'
      AND h.payload->'activeExecutions' ? ex.id
  ) heavy ON true
  LEFT JOIN LATERAL (
    -- Execution age (state deadlines, S3): the latest primary agent run, live or cancelled at its handoff limit.
    -- A placed run with no event past the handoff limit, or one cancelled there, is a handoff stall; a running
    -- run with no event past the silent limit is a silent stall. A live run no longer hides its task.
    SELECT ex.id::text AS id,
      CASE WHEN ex.state='preparing' AND ex.host_id IS NOT NULL AND placed.at IS NOT NULL AND last_ev.at IS NULL
             AND ex.data->>'pausedBeforeHandoff' IS DISTINCT FROM 'true'
             AND GREATEST(placed.at, sqlc.arg(started)::timestamptz) <= sqlc.arg(now_at)::timestamptz - make_interval(secs => sqlc.arg(handoff_secs)::float8) THEN 'handoff'
           WHEN ex.state='cancelled' AND ex.observation='confirmed' AND ex.data->>'automaticStop'='handoff-limit'
             AND last_ev.at IS NULL THEN 'handoff'
           WHEN ex.state='running'
             AND heavy.parked IS NOT TRUE
             AND GREATEST(coalesce(last_ev.at, ex.started_at, ex.updated_at), heavy.resumed_at, sqlc.arg(started)::timestamptz) <= sqlc.arg(now_at)::timestamptz - make_interval(secs => sqlc.arg(silent_secs)::float8) THEN 'silent'
           ELSE '' END::text AS kind,
      CASE WHEN ex.state='running' THEN 'The run sent no progress for an hour'
           WHEN nullif(ex.data->>'waitDetail','') IS NOT NULL THEN ex.data->>'waitDetail'
           WHEN placed.handed_out = false THEN 'Start command was never handed out on ' || ex.host_id
               || '. Fleet has no recorded hand-out blocker.'
           WHEN ex.state='cancelled' THEN 'The run never started on its host and was cancelled at its handoff limit'
           ELSE 'The run was placed on a host and sent no event within its handoff limit' END::text AS reason,
      CASE WHEN ex.state='running' THEN GREATEST(coalesce(last_ev.at, ex.started_at, ex.updated_at), heavy.resumed_at)
           WHEN ex.state='cancelled' THEN placed.at
           ELSE placed.at END::timestamptz AS since
  ) age ON true
  WHERE t.state IN ('queued','waiting','in_progress') AND t.tombstoned_at IS NULL
    AND t.held_by IS NULL
    AND NOT task_scheduled(t.state, t.not_before, sqlc.arg(now_at)::timestamptz)
    AND (sqlc.narg(task_id)::text IS NULL OR t.id=sqlc.narg(task_id)::text)
)
SELECT * FROM signals WHERE stall_kind <> '' ORDER BY task_id;

-- name: OpenWorkStalls :many
SELECT p.*, coalesce(p.data->>'taskId','')::text AS task_id,
  coalesce(p.data->>'stallKind','')::text AS stall_kind,
  coalesce(e.state::text,'')::text AS pass_state, coalesce(e.observation::text,'')::text AS pass_observation,
  (coalesce(e.data->'wakeProblems', e.data->'settledProblems')->>p.id IS NOT DISTINCT FROM 'interrupted')::bool AS pass_repeated
FROM problem p LEFT JOIN execution e ON e.id=p.stall_pass_id
WHERE p.state='open' AND (p.stall_since IS NOT NULL
  OR p.cause='problem:task-recovery:'||(p.data->>'taskId')||':recovery_deadline')
ORDER BY p.seq;

-- name: TaskWorkStallProblem :one
SELECT * FROM problem WHERE target_kind='task' AND target_id=$1::text AND state='open' AND stall_since IS NOT NULL
ORDER BY seq LIMIT 1 FOR UPDATE;

-- name: TaskStallBlockedTaskCodes :many
-- Problem evidence is readable throughout the prerequisite's project.
SELECT t.code::text FROM task_dependency d JOIN task t ON t.id=d.task_id
JOIN task prerequisite ON prerequisite.id=d.depends_on_task_id
WHERE d.depends_on_task_id=$1 AND d.kind='blocks' AND t.project_id IS NOT DISTINCT FROM prerequisite.project_id
  AND t.state IN ('queued','waiting','in_progress','paused') AND t.tombstoned_at IS NULL AND t.code IS NOT NULL
ORDER BY t.code;

-- name: TaskStallPausedPrerequisite :one
SELECT EXISTS (
  SELECT 1 FROM task_dependency d JOIN task prerequisite ON prerequisite.id=d.depends_on_task_id
  WHERE d.task_id=$1 AND d.kind='blocks' AND prerequisite.state='paused' AND prerequisite.tombstoned_at IS NULL
)::boolean;

-- name: TaskStallBotRoutedQuestion :one
-- An open technical question addressed to a bot carries the task's routing.
SELECT EXISTS (
  SELECT 1 FROM question
  WHERE task_id=$1 AND state='open' AND tombstoned_at IS NULL
    AND addressed_to LIKE 'bot:%' AND asked_by IS DISTINCT FROM 'fleet'
)::boolean;

-- name: TaskStallPendingConnectionGrants :many
-- Scoped access grants still asked for this task: the naming function says which connection each would provision.
SELECT g.id
FROM question qn JOIN access_grant g ON g.question_id=qn.id
WHERE qn.task_id=$1 AND qn.state='open' AND qn.tombstoned_at IS NULL
  AND g.state='asked' AND g.deleted_at IS NULL AND g.project_id=qn.project_id;

-- name: TaskStallObservationSchedulesFields :many
-- A scheduled observation names its task and installed change. These
-- instructions can retain a wait and confer no work authority.
SELECT tr.id, tr.session_id, tr.bot_id, tr.project_id, tr.revision, tr.name, tr.preset_id, tr.text,
       tr.when_kind, tr.every_ms, tr.daily_time, tr.daily_zone, tr.if_changed, tr.enabled, tr.effective_since,
       tr.change_cursor, tr.next_at, tr.last_slot, tr.fires, tr.last_fire_at, tr.quiet_checks, tr.quiet_since,
       tr.last_error, tr.limits_signaled, tr.created_at, tr.observed_schedule_day, tr.scheduled_fires,
       tr.delivery_watch, tr.shadow, tr.enabled_by, tr.op, tr.op_input
FROM trigger tr JOIN session s ON s.id=tr.session_id
WHERE tr.project_id=sqlc.arg(project_id)::text AND s.project_id=tr.project_id
  AND s.tombstoned_at IS NULL AND s.archived_at IS NULL AND s.director_access_revoked_at IS NULL
  AND tr.enabled AND NOT tr.shadow AND tr.name<>'' AND tr.when_kind IN ('daily','every')
  AND (s.task_id=sqlc.arg(task_id)::text OR
    (s.task_id IS NULL AND s.bot_id IS NOT NULL AND s.subject='problems' AND tr.when_kind='daily'))
  AND tr.text ~* sqlc.arg(observation_pattern)::text
ORDER BY tr.id;

-- name: TaskStallExternalDecisions :many
SELECT * FROM question
WHERE task_id=sqlc.arg(task_id)::text AND project_id=sqlc.arg(project_id)::text AND tombstoned_at IS NULL
  AND kind='operator_decision' AND state IN ('open','answered')
  AND data->'deliveryAuthority'->>'authority' IN ('external_authority','project_policy','project_grant')
ORDER BY seq DESC;

-- name: TaskStallHasPublicationPrerequisite :one
-- Keep this probe consistent with TaskStallExternalDecisions.
-- A hit needs the full prerequisite checks. Only a miss can skip the publication.
SELECT EXISTS (
 SELECT 1 FROM question
 WHERE task_id=sqlc.arg(task_id)::text AND project_id=sqlc.arg(project_id)::text AND tombstoned_at IS NULL
  AND kind='operator_decision' AND state IN ('open','answered')
  AND data->'deliveryAuthority'->>'authority' IN ('external_authority','project_policy','project_grant')
)::boolean;

-- name: WorkStallStage :exec
UPDATE problem SET stall_since= @since::timestamptz, stall_stage= @stage::text,
  stall_deadline=sqlc.narg(deadline)::timestamptz, stall_pass_id=NULL,
  -- The owner stage waits for a person: the bot owner stays. Other stages set exactly what the caller names.
  owner_bot_id=CASE WHEN @stage::text = 'owner' THEN coalesce(sqlc.narg(owner_bot_id)::text, owner_bot_id) ELSE sqlc.narg(owner_bot_id)::text END,
  wake_reason=CASE WHEN sqlc.narg(owner_bot_id)::text IS NULL OR @stage::text IN ('diagnosis','owner') THEN NULL ELSE 'changed' END,
  quiet_wakes=0, question_id=NULL
WHERE id= @id AND state='open';

-- name: WorkStallPass :many
UPDATE problem SET stall_pass_id= @execution_id::text
WHERE id=ANY(@ids::text[]) AND state='open' AND (stall_pass_id IS NULL
  OR EXISTS (SELECT 1 FROM execution e WHERE e.id=stall_pass_id AND e.state IN ('failed','cancelled')))
  AND CASE WHEN @focused::bool THEN stall_stage='diagnosis' ELSE stall_stage IN ('manager','system') END
RETURNING id,project_id,stall_stage;

-- name: WorkStallRefresh :exec
UPDATE problem SET stall_since= @since::timestamptz, text= @text, data= @data::jsonb
WHERE id= @id AND state='open'
 AND (stall_since, text, data) IS DISTINCT FROM (@since::timestamptz, @text::text, @data::jsonb);

-- name: WorkStallDetach :exec
-- The stall episode ends and the Problem stays open: its own cause is not resolved.
UPDATE problem SET stall_since=NULL, stall_stage=NULL, stall_deadline=NULL, stall_pass_id=NULL
WHERE id = @id AND state='open';

-- name: WorkStallDiagnosisStuck :execrows
UPDATE problem SET phase='stuck', phase_at=now(), stall_deadline=NULL, wake_reason=NULL,
  note=coalesce(nullif(note,''), @fallback_note::text)
WHERE id = @id AND state='open' AND stall_stage='diagnosis' AND question_id IS NULL
  AND (stall_deadline IS NOT NULL OR phase<>'stuck');

-- name: WorkStallsView :many
-- Prefer the current preparing observation so a task has one stall with its start cause.
SELECT id, code, title, stall_since, reason, kind, host_id, wait_detail, quota_wait, placement_code, host_refused, placement_defect, observation, execution_id, preparing_at, next_preparing_at, host_last_seen, host_name FROM (
SELECT DISTINCT ON (id) *,
  coalesce((extract(epoch FROM min(preparing_at) FILTER (WHERE priority=4) OVER ()) * 1000)::bigint,0)::bigint AS next_preparing_at
FROM (
SELECT t.id, t.code, t.title, p.stall_since,
  coalesce(p.data->>'reason',p.text)::text AS reason, coalesce(p.data->>'stallKind','')::text AS kind,
  ''::text AS host_id, ''::text AS wait_detail, NULL::jsonb AS quota_wait, ''::text AS placement_code, false AS host_refused, false AS placement_defect, ''::text AS observation, ''::text AS execution_id, NULL::timestamptz AS preparing_at, 2 AS priority, NULL::timestamptz AS host_last_seen, ''::text AS host_name
FROM problem p JOIN task t ON t.id=p.data->>'taskId'
WHERE p.stall_since IS NOT NULL AND p.state='open' AND p.source='task-recovery'
  AND t.state IN ('queued','waiting','in_progress') AND t.held_by IS NULL AND NOT task_scheduled(t.state, t.not_before, now()) AND t.tombstoned_at IS NULL
  AND (cardinality(@include::text[])=0 OR coalesce(t.project_id,'-')=ANY(@include::text[]))
  AND NOT (coalesce(t.project_id,'-')=ANY(@exclude::text[]))
UNION ALL
SELECT t.id, t.code, t.title, x.since AS stall_since,
  coalesce(nullif(x.wait_reason,''),nullif(x.data->>'waitReason',''),'')::text AS reason,
  CASE WHEN x.host_offline THEN 'host_offline' ELSE x.state::text END AS kind, coalesce(x.host_id,'')::text AS host_id,
  coalesce(x.data->>'waitDetail','')::text AS wait_detail, x.data->'dispatchQuotaWait' AS quota_wait,
  coalesce(CASE WHEN x.data #>> '{dispatchPlacementWait,detail}' = x.data->>'waitDetail'
    THEN x.data #>> '{dispatchPlacementWait,code}' END,'')::text AS placement_code,
  -- Placement ran and named hosts that refused this start (dispatchHostRefusals); a start gated before placement has none.
  coalesce(jsonb_typeof(x.data->'dispatchHostRefusals')='object' AND x.data->'dispatchHostRefusals'<>'{}'::jsonb, false) AS host_refused,
  -- Every route was refused for a defect, or no route exists at all (placementDefectWait): a fault, also without a host.
  coalesce(x.data->>'placementDefect','')='true' AS placement_defect,
  CASE WHEN x.host_offline THEN 'host_offline' ELSE x.state::text END AS observation, x.id AS execution_id,
  CASE WHEN x.state='preparing' AND NOT x.host_offline THEN x.since + make_interval(secs => @dispatch_wait_secs::float8) END::timestamptz AS preparing_at,
  CASE WHEN x.host_offline THEN 1
       WHEN x.state='waiting' THEN 3
       WHEN x.since < now() - make_interval(secs => @dispatch_wait_secs::float8) THEN 1 ELSE 4 END AS priority,
  (SELECT f.last_seen FROM host_offline_facts(x.host_id) f)::timestamptz AS host_last_seen,
  coalesce((SELECT f.name FROM host_offline_facts(x.host_id) f),'')::text AS host_name
FROM task t JOIN LATERAL (
  SELECT ax.id, ax.state, ax.host_id, ax.wait_reason, ax.data,
    execution_offline_reclaimable(ax, @host_offline_secs::float8) AS host_offline,
    coalesce(
    CASE WHEN ax.state='preparing' AND ax.host_id IS NOT NULL AND ax.data->>'handoffPlacedAt' ~ '^[1-9][0-9]{0,14}$'
      THEN to_timestamp((ax.data->>'handoffPlacedAt')::float8 / 1000)
    WHEN ax.state='preparing' AND ax.data->>'createdAt' ~ '^[1-9][0-9]{0,14}$'
      THEN to_timestamp((ax.data->>'createdAt')::float8 / 1000)
    WHEN ax.state='waiting' AND ax.data->>'waitingSince' ~ '^[0-9]{1,15}$'
      THEN to_timestamp((ax.data->>'waitingSince')::float8 / 1000)
    END, CASE WHEN ax.state='preparing' THEN ax.started_at END, ax.updated_at)::timestamptz AS since
  -- Keep direct and legacy session-linked candidates on their per-task
  -- indexes. With an OR, the latest-row lookup scans global run history.
  FROM (
    SELECT direct.* FROM execution direct WHERE direct.task_id=t.id
    UNION ALL
    SELECT linked.* FROM session s JOIN execution linked ON linked.session_id=s.id
    WHERE s.task_id=t.id AND s.tombstoned_at IS NULL AND linked.task_id IS NULL
  ) ax
  WHERE ax.kind='agent_run' AND ax.tombstoned_at IS NULL AND task_primary_attempt(ax)
    AND NOT EXISTS (
      SELECT 1 FROM session s WHERE s.id=ax.session_id
        AND s.payload @> '{"access":"read","branch":false}'
        AND (s.payload->>'role'='reviewer' OR s.payload->>'preset'='review'
          OR coalesce(s.payload->>'reviewChoice','')<>'')
    )
  ORDER BY ax.seq DESC LIMIT 1
) x ON x.state='preparing'
  OR x.host_offline
  OR (x.state='waiting' AND x.since <= now() - make_interval(secs => @waiting_secs::float8))
WHERE t.state IN ('queued','waiting','in_progress') AND t.held_by IS NULL AND NOT task_scheduled(t.state, t.not_before, now()) AND t.tombstoned_at IS NULL
  AND (cardinality(@include::text[])=0 OR coalesce(t.project_id,'-')=ANY(@include::text[]))
  AND NOT (coalesce(t.project_id,'-')=ANY(@exclude::text[]))
) observations
ORDER BY id,priority,stall_since,kind,reason
) stalls
ORDER BY stall_since,id;

-- name: TaskOpenStall :one
SELECT stall_since, coalesce(data->>'reason',text)::text AS reason,
  coalesce(data->>'stallKind','')::text AS kind
FROM problem WHERE data->>'taskId'=$1::text AND state='open' AND stall_since IS NOT NULL
ORDER BY seq LIMIT 1;

-- name: SystemWorkStall :one
-- An open task must have been eligible for the full hour. A hold, a dependency, a question or a scheduled
-- trigger is not eligibility. Task state transitions and confirmed execution completions are forward movement.
SELECT (EXISTS (
  SELECT 1 FROM task t
  WHERE t.state IN ('queued','in_progress') AND t.held_by IS NULL AND t.tombstoned_at IS NULL
    AND NOT task_scheduled(t.state, t.not_before, now())
    AND t.state_at <= sqlc.arg(since)::timestamptz
    AND NOT EXISTS (SELECT 1 FROM task_dependency d LEFT JOIN task dep ON dep.id=d.depends_on_task_id
      WHERE d.task_id=t.id AND d.kind='blocks' AND NOT task_result_ready(dep.id))
    AND NOT EXISTS (SELECT 1 FROM question q WHERE q.task_id=t.id AND q.state='open' AND q.tombstoned_at IS NULL
      AND NOT (q.data ? 'stallEscalation'))
    AND NOT EXISTS (SELECT 1 FROM trigger tr JOIN session s ON s.id=tr.session_id
      WHERE s.task_id=t.id AND tr.enabled AND tr.name<>'' AND tr.next_at > now())
) AND NOT EXISTS (
  SELECT 1 FROM task t WHERE t.tombstoned_at IS NULL AND t.state_at > sqlc.arg(since)::timestamptz
) AND NOT EXISTS (
  SELECT 1 FROM execution e WHERE e.task_id IS NOT NULL AND e.tombstoned_at IS NULL
    AND e.state='succeeded' AND e.observation='confirmed' AND e.ended_at > sqlc.arg(since)::timestamptz
    AND (e.data->'report'->>'outcome') IS DISTINCT FROM 'failed'
))::boolean;

-- name: WorkStallMatchingDecision :one
-- An execution failure survives task state and wait-reason changes for generated cards.
-- Old cards without a source key use their task code or linked Problem and creation time.
SELECT coalesce((
  SELECT q.id FROM question q
  WHERE q.data ? 'stallEscalation' AND q.id <> @exclude_id::text
  AND NOT (q.state = 'withdrawn' AND q.asked_by IS NOT DISTINCT FROM 'fleet'
    AND q.data->'withdrawal'->>'kind' IS NOT DISTINCT FROM 'connection_profile_recovery')
  AND NOT (q.data->'stallActions'->>0 IS NOT DISTINCT FROM 'wait'
    AND (q.state = 'withdrawn' OR (q.state = 'answered' AND q.answer IS NOT DISTINCT FROM q.options->>0)))
  AND (q.data->'stallKey' = @stall_key::jsonb OR q.data->'stallKey' @> sqlc.narg(failure_key)::jsonb OR (
    NOT (q.data ? 'stallKey') AND q.state <> 'open'
    AND (q.data->>'problemId' = @problem_id::text
      OR (@task_code::text <> '' AND q.data->>'stallTaskCode' = @task_code::text))
    AND q.asked_at >= @since::timestamptz
  ))
  ORDER BY (q.state = 'open') DESC, q.seq DESC
  LIMIT 1
), '')::text;

-- name: WorkStallRetryRecorded :one
-- Preview-only: the same target, mode and RLS as WorkStallRetrySeen, without a signature.
SELECT EXISTS (
  SELECT 1 FROM audit_log
  WHERE target = sqlc.arg(target)::text AND field = sqlc.arg(field)::text
)::boolean;

-- name: WorkStallRetrySeen :one
SELECT EXISTS (
  SELECT 1 FROM audit_log
  WHERE target = sqlc.arg(target)::text AND field = sqlc.arg(field)::text
    AND value = sqlc.arg(signature)::jsonb
)::boolean;

-- name: WorkStallRecoveryRows :many
-- Join visible stall decisions to their recorded task and current Problem episode.
SELECT q.id AS decision_id, t.code AS task_code, t.title, q.options, q.data
FROM problem p
JOIN task t ON t.id=p.data->>'taskId'
JOIN question q ON q.id=p.question_id AND q.project_id IS NOT DISTINCT FROM t.project_id
WHERE p.stall_since IS NOT NULL AND p.state='open' AND p.source='task-recovery'
  AND t.state IN ('queued','waiting','in_progress') AND t.held_by IS NULL AND NOT task_scheduled(t.state, t.not_before, now()) AND t.code IS NOT NULL
  AND q.state='open' AND q.kind='operator_decision' AND fleet_visible(q.project_id)
  AND (sqlc.arg(answering_execution)::text='' OR
    (q.asked_by IS DISTINCT FROM 'execution:'||sqlc.arg(answering_execution)::text AND
     (q.data #>> '{stallKey,ExecutionID}') IS DISTINCT FROM sqlc.arg(answering_execution)::text))
  AND q.data->>'problemId'=p.id AND q.data->'stallKey'=p.data->'stallKey'
  AND (cardinality(@include::text[])=0 OR coalesce(t.project_id,'-')=ANY(@include::text[]))
  AND NOT (coalesce(t.project_id,'-')=ANY(@exclude::text[]))
ORDER BY p.stall_since,t.id;

-- name: WorkStallPassFailed :exec
-- The stage's pass failed before anybody looked at the stall: it is pending again, inside the same window.
UPDATE problem SET wake_reason='interrupted' WHERE id= @id AND state='open';
