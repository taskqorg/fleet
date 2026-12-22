-- Home view (home_view): failed sessions, bot ownership, and escalated/unowned problems.

-- name: HomeSessionWork :many
-- In a focused Home, count conversation work that belongs to its current project.
SELECT s.id, q.open_questions, q.waiting_since,
 (SELECT count(*) FROM execution e WHERE e.session_id = s.id AND e.project_id IS NOT DISTINCT FROM s.project_id)::bigint AS executions
FROM session s
CROSS JOIN LATERAL (
 SELECT count(*)::bigint AS open_questions, min(q.asked_at)::timestamptz AS waiting_since
 FROM question q WHERE q.session_id = s.id AND q.project_id IS NOT DISTINCT FROM s.project_id AND q.state = 'open' AND question_subject_live(q.id, q.task_id, q.data)
   AND (NOT @exclude_secret::boolean OR q.kind <> 'secret')
) q
WHERE s.id = ANY(@ids::text[]);

-- name: HomeFailedSessions :many
-- For each failed session in ids, whether a bot owns it (directly, via bot_task, via site-agents, or via parent
-- session) and the newest failed or cancelled conversation run with a problem (tool calls and system runs excluded).
SELECT s.id::text AS session_id,
 coalesce(
  s.bot_id IS NOT NULL
  OR s.directed_by = 'site-agents'
  OR EXISTS (SELECT 1 FROM bot_task bt WHERE bt.task_id = s.task_id AND bt.link_kind IN ('created', 'managed') AND bt.tombstoned_at IS NULL)
  OR EXISTS (
   SELECT 1 FROM session ps
   LEFT JOIN bot_task pbt ON pbt.task_id = ps.task_id AND pbt.link_kind IN ('created', 'managed') AND pbt.tombstoned_at IS NULL
   WHERE ps.id = s.created_by_session_id AND (ps.bot_id IS NOT NULL OR ps.directed_by = 'site-agents' OR pbt.bot_id IS NOT NULL)
  ),
  false
 )::boolean AS bot_owned,
 coalesce(e.problem::text, '')::text AS problem,
 e.host_id,
 coalesce(e.ended_at, e.last_seen_at, e.started_at) AS at
FROM session s
LEFT JOIN LATERAL (
 SELECT ex.problem, ex.host_id, ex.ended_at, ex.last_seen_at, ex.started_at
 FROM execution ex
 WHERE ex.session_id = s.id AND ex.kind <> 'tool_run' AND ex.system_actor IS NULL
  AND ex.state IN ('failed', 'cancelled') AND ex.problem IS NOT NULL
 ORDER BY ex.seq DESC LIMIT 1
) e ON true
WHERE s.id = ANY(@ids::text[]);

-- name: HomeBotOwnedExecutions :many
-- Executions in ids that belong to host jobs, non-session pipeline runs/steps, a bot directly, or a bot-owned task/session.
SELECT e.id::text
FROM execution e
LEFT JOIN session s ON s.id = e.session_id
LEFT JOIN session ps ON ps.id = s.created_by_session_id
WHERE e.id = ANY(@ids::text[])
 AND (
  e.kind IN ('host_job', 'pipeline_step')
  OR (e.kind = 'pipeline_run' AND e.session_id IS NULL AND e.task_id IS NULL)
  OR e.bot_id IS NOT NULL
  OR s.bot_id IS NOT NULL
  OR s.directed_by = 'site-agents'
  OR EXISTS (SELECT 1 FROM bot_task bt WHERE bt.task_id = coalesce(e.task_id, s.task_id) AND bt.link_kind IN ('created', 'managed') AND bt.tombstoned_at IS NULL)
  OR ps.bot_id IS NOT NULL
  OR ps.directed_by = 'site-agents'
  OR EXISTS (SELECT 1 FROM bot_task pbt WHERE pbt.task_id = ps.task_id AND pbt.link_kind IN ('created', 'managed') AND pbt.tombstoned_at IS NULL)
 );

-- name: HomeProblemsSummary :many
-- Open escalated, unowned, or paused/tombstoned-owner problems by owner and phase, for Home's pulse line.
SELECT coalesce(p.owner_bot_id, '')::text AS owner, p.phase,
 coalesce(b.id IS NULL AND p.owner_bot_id IS NOT NULL OR b.paused OR b.tombstoned_at IS NOT NULL, false)::boolean AS owner_paused,
 count(*)::int AS n, max(p.seq)::bigint AS newest
FROM problem p
LEFT JOIN bot b ON b.id = p.owner_bot_id
WHERE p.state = 'open'
 AND (NOT @scoped::boolean OR p.project_id = ANY(@projects::text[]) OR (@include_outside::boolean AND p.project_id IS NULL))
 AND NOT coalesce(p.project_id = ANY(@excluded::text[]), false)
 AND (NOT @exclude_outside::boolean OR p.project_id IS NOT NULL)
 AND (p.owner_bot_id IS NULL OR p.phase = 'escalated' OR b.id IS NULL OR b.paused OR b.tombstoned_at IS NOT NULL)
GROUP BY 1, 2, 3;

-- name: HomeProblemPhases :many
-- Every open problem of the scope by phase with the oldest opening time, for Home's total and phase counts. The
-- problem table's row policy keeps it to the projects the caller may read.
SELECT p.phase, count(*)::bigint AS n, min(p.opened_at)::timestamptz AS oldest
FROM problem p
WHERE p.state = 'open'
 AND (NOT @scoped::boolean OR p.project_id = ANY(@projects::text[]) OR (@include_outside::boolean AND p.project_id IS NULL))
 AND NOT coalesce(p.project_id = ANY(@excluded::text[]), false)
 AND (NOT @exclude_outside::boolean OR p.project_id IS NOT NULL)
GROUP BY 1;

-- name: HomeProblemsList :many
-- Open escalated, unowned, or paused/tombstoned-owner problems for Home's pulse line and blockers.
SELECT p.* FROM problem p
LEFT JOIN bot b ON b.id = p.owner_bot_id
WHERE p.state = 'open'
 AND (NOT @scoped::boolean OR p.project_id = ANY(@projects::text[]) OR (@include_outside::boolean AND p.project_id IS NULL))
 AND NOT coalesce(p.project_id = ANY(@excluded::text[]), false)
 AND (NOT @exclude_outside::boolean OR p.project_id IS NOT NULL)
 AND (p.owner_bot_id IS NULL OR p.phase = 'escalated' OR b.id IS NULL OR b.paused OR b.tombstoned_at IS NOT NULL)
ORDER BY p.seq DESC LIMIT @lim;

-- name: HomeSupersededExecutions :many
-- Failed executions in ids whose session later succeeded or whose task reached a terminal state.
SELECT e.id::text
FROM execution e
WHERE e.id = ANY(@ids::text[])
 AND (
  (e.session_id IS NOT NULL AND EXISTS (
   SELECT 1 FROM execution later
   WHERE later.session_id = e.session_id
    AND later.kind <> 'tool_run'
    AND later.state = 'succeeded'
    AND later.seq > e.seq
  ))
  OR (e.task_id IS NOT NULL AND EXISTS (
   SELECT 1 FROM task t
   WHERE t.id = e.task_id
    AND t.state IN ('completed', 'cancelled')
  ))
 );

-- name: HomeFailedTasks :many
-- The count and newest preview come from the same scoped snapshot.
SELECT t.code::text AS code,t.title,triage.text AS reason,triage.asked_at AS failed_at,
 count(*) OVER ()::bigint AS total
FROM task t JOIN question triage ON triage.task_id=t.id
WHERE t.state='failed' AND t.code IS NOT NULL
 AND triage.state='open' AND triage.tombstoned_at IS NULL AND triage.data ? 'taskFailureTriage'
 AND (NOT sqlc.arg(scoped)::boolean OR t.project_id=ANY(sqlc.arg(projects)::text[])
  OR (sqlc.arg(include_outside)::boolean AND t.project_id IS NULL))
 AND NOT coalesce(t.project_id=ANY(sqlc.arg(excluded)::text[]), false)
 AND (NOT sqlc.arg(exclude_outside)::boolean OR t.project_id IS NOT NULL)
ORDER BY triage.asked_at DESC,triage.seq DESC LIMIT 3;

-- name: HomeSessionTasks :many
SELECT id, task_id FROM session WHERE id=ANY($1::text[]) AND task_id IS NOT NULL;

-- name: HomeDeliveredResults :many
SELECT code, title FROM task
WHERE state = 'waiting' AND wait_reason = 'delivered' AND delivered_result IS NOT NULL
  AND code IS NOT NULL AND tombstoned_at IS NULL
  AND (NOT @scoped::boolean OR project_id = ANY(@projects::text[]) OR (@include_outside::boolean AND project_id IS NULL))
  AND NOT coalesce(project_id = ANY(@excluded::text[]), false)
  AND (NOT @exclude_outside::boolean OR project_id IS NOT NULL)
ORDER BY state_at DESC, seq DESC;
