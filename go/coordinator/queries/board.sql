-- Swarm work board: durable work_plan and board_message queries (board.go).

-- name: BoardTaskProject :one
SELECT project_id FROM task WHERE id = $1;

-- name: BoardSessionProject :one
SELECT project_id FROM session WHERE id = $1;

-- name: BoardPipelineRunProject :one
SELECT project_id FROM execution WHERE id = $1 AND kind = 'pipeline_run';

-- name: BoardWorkPlanScopeProject :one
SELECT project_id FROM work_plan WHERE scope_kind = $1 AND scope_id = $2;

-- name: BoardAnyMessageProject :one
SELECT project_id FROM board_message WHERE scope_kind = $1 AND scope_id = $2 ORDER BY seq ASC LIMIT 1;

-- name: BoardArtifactProject :one
SELECT project_id FROM artifact WHERE id = $1;

-- name: BoardSessionExists :one
SELECT EXISTS(SELECT 1 FROM session WHERE id = $1);

-- name: BoardExecutionInfo :one
SELECT id, session_id, project_id FROM execution WHERE id = $1;

-- name: BoardPipelineRunPrimarySession :one
WITH RECURSIVE tree(id, session_id, seq, depth) AS (
  SELECT id, session_id, seq, 0
  FROM execution
  WHERE id = @run_id::text
  UNION ALL
  SELECT e.id, e.session_id, e.seq, t.depth + 1
  FROM execution e
  JOIN tree t ON e.parent_execution_id = t.id
  WHERE t.depth < 4
)
SELECT session_id
FROM tree
WHERE depth > 0
  AND session_id IS NOT NULL
  AND session_id <> ''
ORDER BY
  (EXISTS (SELECT 1 FROM work_plan wp WHERE wp.scope_kind = 'session' AND wp.scope_id = tree.session_id)) DESC,
  (EXISTS (SELECT 1 FROM board_message bm WHERE bm.scope_kind = 'session' AND bm.scope_id = tree.session_id)) DESC,
  depth ASC,
  seq ASC,
  id ASC
LIMIT 1;

-- name: BoardScopeIsTerminal :one
SELECT CASE
  WHEN @scope_kind::text = 'task' THEN
    EXISTS(SELECT 1 FROM task WHERE id = @scope_id::text AND state::text IN ('succeeded', 'completed', 'failed', 'cancelled', 'stopped'))
  WHEN @scope_kind::text = 'pipeline_run' THEN
    EXISTS(SELECT 1 FROM execution WHERE id = @scope_id::text AND state::text IN ('succeeded', 'completed', 'failed', 'cancelled', 'stopped'))
  ELSE false
END;

-- name: BoardSessionParentTerminal :one
WITH RECURSIVE
  chain(id, task_id, pipeline_run_id, parent_execution_id, created_by_execution_id, next_session_id, depth) AS (
    SELECT id, task_id, pipeline_run_id, parent_execution_id, created_by_execution_id,
           COALESCE(NULLIF(created_by_session_id, ''), NULLIF(source_session_id, '')), 0
    FROM session
    WHERE id = @session_id::text
    UNION ALL
    SELECT s.id, s.task_id, s.pipeline_run_id, s.parent_execution_id, s.created_by_execution_id,
           COALESCE(NULLIF(s.created_by_session_id, ''), NULLIF(s.source_session_id, '')), c.depth + 1
    FROM session s
    JOIN chain c ON s.id = c.next_session_id
    WHERE c.depth < 10
  ),
  exec_chain(id, kind, state, parent_execution_id, pipeline_run_id, pipeline_step_id, terminal_parent_id, depth) AS (
    -- Two index lookups (execution_pkey, execution_session), not one OR filter: the OR read every execution
    -- (2026-11-24 on PDS18: 20k pages, 150 ms warm; cancelled at the hosts' 35 s deadline inside terminal receipts under GLOBAL).
    SELECT b.id, b.kind, b.state, b.parent_execution_id, b.pipeline_run_id, b.pipeline_step_id,
           COALESCE(NULLIF(b.parent_execution_id, ''), b.pipeline_step_id), 0
    FROM (
      SELECT e.id, e.kind, e.state, e.parent_execution_id, NULLIF(e.data->>'pipelineRunId', '') AS pipeline_run_id, NULLIF(e.data->>'pipelineStepId', '') AS pipeline_step_id
      FROM execution e
      WHERE e.id IN (
        SELECT c.parent_execution_id FROM chain c WHERE c.parent_execution_id IS NOT NULL
        UNION
        SELECT c.created_by_execution_id FROM chain c WHERE c.created_by_execution_id IS NOT NULL
      )
      UNION
      SELECT e.id, e.kind, e.state, e.parent_execution_id, NULLIF(e.data->>'pipelineRunId', ''), NULLIF(e.data->>'pipelineStepId', '')
      FROM execution e
      -- Its agent turns only: a pipeline that the session started itself (a web search) ends without ending the session.
      WHERE e.session_id IN (SELECT c.id FROM chain c) AND e.kind = 'agent_run'
    ) b
    -- Convergent links can reach the same execution many times. Keep depth in the row so the walk and
    -- final parent lookup still see every reachable execution at each allowed depth.
    UNION
    SELECT p.id, p.kind, p.state, p.parent_execution_id, NULLIF(p.data->>'pipelineRunId', ''), NULLIF(p.data->>'pipelineStepId', ''),
           COALESCE(NULLIF(p.parent_execution_id, ''), NULLIF(p.data->>'pipelineStepId', '')), ec.depth + 1
    FROM execution p
    JOIN exec_chain ec ON (p.id = ec.parent_execution_id OR p.id = ec.pipeline_run_id OR p.id = ec.pipeline_step_id)
     AND p.id <> ec.id -- an agent run names itself as its parent: that row adds nothing
    WHERE ec.depth < 6
  )
SELECT (
  EXISTS (
    SELECT 1
    FROM chain c
    WHERE (
      c.task_id IS NOT NULL AND EXISTS (
        SELECT 1 FROM task t
        WHERE t.id = c.task_id
          AND t.state::text IN ('succeeded', 'completed', 'failed', 'cancelled', 'stopped')
      )
    ) OR (
      c.pipeline_run_id IS NOT NULL AND EXISTS (
        SELECT 1 FROM execution r
        WHERE r.id = c.pipeline_run_id
          AND r.state::text IN ('succeeded', 'completed', 'failed', 'cancelled', 'stopped')
      )
    )
  ) OR EXISTS (
    SELECT 1
    FROM exec_chain ec
    WHERE ec.kind IN ('pipeline_run', 'pipeline_step')
      AND ec.state::text IN ('succeeded', 'completed', 'failed', 'cancelled', 'stopped')
  ) OR EXISTS (
    SELECT 1
    FROM exec_chain ec
    -- Resolve the parent ID in the CTE so this RLS lookup can use a plain primary key comparison.
    JOIN execution p ON p.id = ec.terminal_parent_id
    WHERE ec.kind IN ('agent_run', 'host_job')
      AND p.kind = 'pipeline_step'
      AND ec.state::text IN ('succeeded', 'completed', 'failed', 'cancelled', 'stopped')
  )
)::boolean;

-- name: BoardCancelQueuedBoardWakesForPipelineRun :execrows
WITH RECURSIVE
  exec_tree(id, session_id, depth) AS (
    SELECT id, session_id, 0
    FROM execution
    WHERE id = @run_id::text
    UNION ALL
    SELECT e.id, e.session_id, et.depth + 1
    FROM execution e
    JOIN exec_tree et ON e.parent_execution_id = et.id
    WHERE et.depth < 6
  ),
  -- Only seeds that can reach a pending wake can affect the update. Walk the
  -- same two session links backwards with the same depth bound as sess_tree.
  wake_ancestors(id, depth) AS (
    SELECT DISTINCT session_id, 0
    FROM queued_message
    WHERE state IN ('queued', 'steering') AND tombstoned_at IS NULL
      AND (request_id LIKE 'board-wake:%' OR request_id LIKE 'wake:%')
    UNION
    SELECT parent.id, wa.depth + 1
    FROM wake_ancestors wa
    JOIN session s ON s.id = wa.id
    CROSS JOIN LATERAL (VALUES (s.created_by_session_id), (s.source_session_id)) parent(id)
    WHERE wa.depth < 10 AND parent.id IS NOT NULL
  ),
  seed_sessions(id) AS (
    SELECT id FROM session WHERE pipeline_run_id = @run_id::text
    UNION
    SELECT session_id FROM exec_tree WHERE depth > 0 AND session_id IS NOT NULL AND session_id <> ''
    UNION
    SELECT id FROM session WHERE parent_execution_id IN (SELECT id FROM exec_tree)
       OR created_by_execution_id IN (SELECT id FROM exec_tree)
    UNION
    SELECT wake_session.id
    FROM (SELECT DISTINCT id FROM wake_ancestors WHERE id IS NOT NULL AND id <> '') wake_session
    JOIN LATERAL (
      SELECT 1
      FROM execution e
      WHERE e.session_id = wake_session.id
        AND e.data->>'pipelineRunId' = @run_id::text
      LIMIT 1
    ) linked ON true
  ),
  sess_tree(id, depth) AS (
    SELECT id, 0 FROM seed_sessions
    UNION
    SELECT s.id, st.depth + 1
    FROM session s
    JOIN sess_tree st ON s.created_by_session_id = st.id OR s.source_session_id = st.id
    WHERE st.depth < 10
  )
UPDATE queued_message
SET state = 'cancelled', updated_at = now()
-- Keep these guards on the target so PostgreSQL rechecks a concurrently updated row.
WHERE state IN ('queued', 'steering')
  AND tombstoned_at IS NULL
  AND (request_id LIKE 'board-wake:%' OR request_id LIKE 'wake:%')
  AND (
    session_id IN (SELECT id FROM sess_tree)
    OR request_id LIKE 'board-wake:pipeline_run:' || @run_id::text || ':%'
  );

-- name: WorkPlanGet :one
SELECT * FROM work_plan
WHERE scope_kind = @scope_kind::text AND scope_id = @scope_id::text;

-- name: WorkPlanUpsert :one
INSERT INTO work_plan (id, project_id, scope_kind, scope_id, version, title, goal, strategy, payload)
VALUES (@id, @project_id, @scope_kind, @scope_id, 1, @title, @goal, @strategy, @payload)
ON CONFLICT (scope_kind, scope_id) DO UPDATE SET
 title = excluded.title,
 goal = excluded.goal,
 strategy = excluded.strategy,
 payload = excluded.payload,
 version = work_plan.version + 1,
 updated_at = now()
WHERE work_plan.project_id = excluded.project_id
  AND work_plan.tombstoned_at IS NULL
RETURNING *;

-- name: BoardNextSeq :one
SELECT (COALESCE(MAX(seq), 0) + 1)::bigint AS next_seq
FROM board_message
WHERE scope_kind = @scope_kind::text AND scope_id = @scope_id::text;

-- name: BoardHeadSeq :one
SELECT COALESCE(MAX(seq), 0)::bigint AS head_seq
FROM board_message
WHERE scope_kind = @scope_kind::text AND scope_id = @scope_id::text;

-- name: BoardMessageInsert :one
INSERT INTO board_message (
 id, project_id, scope_kind, scope_id, seq, thread_id,
 author_member, author_role, author_session_id, author_execution_id,
 kind, mentions, text, artifact_id, payload
)
VALUES (
 @id, @project_id, @scope_kind, @scope_id, @seq, @thread_id,
 @author_member, @author_role, sqlc.narg(author_session_id), sqlc.narg(author_execution_id),
 @kind, @mentions::text[], @text, sqlc.narg(artifact_id), @payload::jsonb
)
RETURNING *;

-- name: BoardMessagesRead :many
SELECT * FROM board_message
WHERE scope_kind = @scope_kind::text
  AND scope_id = @scope_id::text
  AND seq > @since::bigint
  AND (sqlc.narg(thread_id)::text IS NULL OR thread_id = sqlc.narg(thread_id)::text)
  AND (sqlc.narg(kind)::text IS NULL OR kind = sqlc.narg(kind)::text)
  AND (sqlc.narg(mention)::text IS NULL OR sqlc.narg(mention)::text = ANY(mentions))
  AND (sqlc.narg(author_member)::text IS NULL OR author_member = sqlc.narg(author_member)::text)
ORDER BY seq ASC
LIMIT @lim::int;

-- name: BoardScopeSummaryCounts :one
SELECT
 COUNT(*)::bigint AS messages_total,
 COALESCE(MAX(seq), 0)::bigint AS head_seq,
 COUNT(*) FILTER (WHERE kind = 'blocker')::bigint AS blockers_count,
 COUNT(*) FILTER (WHERE kind = 'screenshot')::bigint AS screenshots_count
FROM board_message
WHERE scope_kind = @scope_kind::text AND scope_id = @scope_id::text;

-- name: BoardMemberPosts :many
SELECT
 author_member,
 MAX(seq)::bigint AS last_post_seq,
 COALESCE((ARRAY_AGG(author_role ORDER BY seq DESC))[1], 'worker')::text AS author_role,
 COALESCE((ARRAY_AGG(thread_id ORDER BY seq DESC))[1], '')::text AS thread_id,
 COALESCE((ARRAY_AGG(author_session_id ORDER BY seq DESC) FILTER (WHERE author_session_id IS NOT NULL))[1], '')::text AS author_session_id,
 COALESCE((ARRAY_AGG(author_execution_id ORDER BY seq DESC) FILTER (WHERE author_execution_id IS NOT NULL))[1], '')::text AS author_execution_id,
 MIN(seq)::bigint AS first_seq
FROM board_message
WHERE scope_kind = @scope_kind::text AND scope_id = @scope_id::text
GROUP BY author_member
ORDER BY MIN(seq) ASC;

-- name: BoardRosterSessions :many
SELECT id, code, host_id, payload, archived_at
FROM session
WHERE id = ANY(@session_ids::text[]);

-- name: BoardRosterSessionExecutions :many
-- Keep each session lookup separate so generic plans can use the roster index
-- without scanning the global runner index.
SELECT
 e.id,
 e.session_id,
 e.state::text AS state,
 e.harness,
 COALESCE(NULLIF(t.model, ''), e.model) AS model,
 e.host_id,
 e.started_at,
 e.ended_at,
 e.seq,
 t.wall_ms,
 t.tokens_input,
 t.tokens_output,
 (sp.execution_id IS NOT NULL)::boolean AS has_spend,
 sp.cost_currency,
 sp.cost_basis,
 sp.cost_value,
 COALESCE(sp.cost_unpriced, 0)::bigint AS cost_unpriced,
 sp.payload AS spend_payload
FROM (SELECT DISTINCT session_id FROM unnest(@session_ids::text[]) AS member(session_id)) roster
CROSS JOIN LATERAL (
 SELECT id, session_id, state, harness, model, host_id, started_at, ended_at, seq
 FROM execution
 WHERE session_id = roster.session_id
   AND kind IN ('agent_run', 'host_job', 'child_agent')
 OFFSET 0
) e
LEFT JOIN execution_totals t ON t.execution_id = e.id
LEFT JOIN execution_spend sp ON sp.execution_id = e.id
ORDER BY e.session_id, e.seq DESC;

-- name: BoardRosterExecutionsByIDs :many
SELECT
 e.id,
 e.session_id,
 e.state::text AS state,
 e.harness,
 COALESCE(NULLIF(t.model, ''), e.model) AS model,
 e.host_id,
 e.started_at,
 e.ended_at,
 e.seq,
 t.wall_ms,
 t.tokens_input,
 t.tokens_output,
 (sp.execution_id IS NOT NULL)::boolean AS has_spend,
 sp.cost_currency,
 sp.cost_basis,
 sp.cost_value,
 COALESCE(sp.cost_unpriced, 0)::bigint AS cost_unpriced,
 sp.payload AS spend_payload
FROM execution e
LEFT JOIN execution_totals t ON t.execution_id = e.id
LEFT JOIN execution_spend sp ON sp.execution_id = e.id
WHERE e.id = ANY(@execution_ids::text[])
ORDER BY e.seq DESC;
