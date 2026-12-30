-- name: TaskLatestVisualPublication :one
-- Use the most recent exact managed push for this task, including rebases.
-- Probe receipts by the indexed source key before checking exact audit JSON under RLS.
WITH sources AS MATERIALIZED (
 SELECT e.id FROM execution e
 WHERE e.task_id = @task_id AND e.project_id = 'fleet' AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
 UNION ALL
 SELECT e.id FROM session s JOIN execution e ON e.session_id = s.id
 WHERE s.task_id = @task_id AND s.project_id = 'fleet' AND s.tombstoned_at IS NULL
  AND e.task_id IS NULL AND e.project_id = 'fleet' AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
)
SELECT sources.id AS execution, (a.value->>'number')::text AS number,
 (a.value->>'branch')::text AS branch, (a.value->>'headSha')::text AS head
FROM sources
CROSS JOIN LATERAL (
 SELECT a.seq, a.value FROM audit_log a
 WHERE a.publishing_receipt_source_key = md5(sources.id) AND a.project_id = 'fleet'
  AND a.target LIKE 'publishing:%' AND a.target = 'publishing:taskqorg/fleet'
  AND a.field IN ('publish_draft', 'republish_draft')
 -- Preserve the parameterized index probe before filtering exact receipt JSON.
 OFFSET 0
) a
WHERE a.value->>'sourceExecutionId' = sources.id
 AND a.value->>'commandId' <> '' AND coalesce(a.value->>'error', '') = ''
 AND a.value->>'provider' = 'github' AND a.value->>'host' = 'github.com'
 AND a.value->>'kind' = 'pull_request' AND a.value->>'baseBranch' = 'main'
 AND a.value->>'state' = 'OPEN' AND a.value->>'number' <> '' AND a.value->>'branch' <> '' AND a.value->>'headSha' <> ''
ORDER BY a.seq DESC LIMIT 1;

-- name: TaskReopenedVisualWriter :one
-- The replacement session was admitted by the primary writer of the reopened
-- result. startBaseBranch is written by fresh-writer admission.
SELECT origin.id AS origin_id, fresh.id AS session_id, prior.id AS previous_session_id,
 (reopened.value->'delivery'->>'branch')::text AS previous_branch
FROM execution turn
JOIN session fresh ON fresh.id=turn.session_id AND fresh.task_id=turn.task_id AND fresh.project_id=turn.project_id
JOIN execution origin ON origin.id=fresh.created_by_execution_id AND origin.id=turn.parent_execution_id
 AND origin.task_id=turn.task_id AND origin.project_id=turn.project_id AND origin.session_id=fresh.created_by_session_id
JOIN session prior ON prior.id=origin.session_id AND prior.task_id=turn.task_id AND prior.project_id=turn.project_id
JOIN LATERAL (
 SELECT a.at,a.value,a.actor,a.on_behalf_of FROM audit_log a
 WHERE a.target='task:'||turn.task_id AND a.project_id=turn.project_id AND a.field='result_reopened'
 ORDER BY a.seq DESC LIMIT 1
) reopened ON true
JOIN execution old ON old.id=reopened.value->>'executionId' AND old.session_id=prior.id
 AND old.task_id=turn.task_id AND old.project_id=turn.project_id
WHERE turn.id=sqlc.arg(execution_id)::text AND turn.task_id=sqlc.arg(task_id)::text AND turn.project_id='fleet'
 AND turn.kind='agent_run' AND turn.delegation IS NULL AND turn.tombstoned_at IS NULL
 AND fresh.tombstoned_at IS NULL AND prior.tombstoned_at IS NULL AND fresh.id<>prior.id
 AND fresh.payload->>'role'='worker' AND fresh.payload->>'access'='write' AND fresh.payload->'branch'='true'::jsonb
 AND fresh.payload->>'reviewHead' IS NULL AND fresh.payload->>'reviewTaskId' IS NULL
 AND fresh.payload->>'startBaseBranch'<>'' AND prior.payload->>'role'='worker'
 AND origin.kind='agent_run' AND task_primary_attempt(origin) AND origin.tombstoned_at IS NULL
 AND origin.state='succeeded' AND origin.observation='confirmed'
 AND origin.started_at>=reopened.at AND fresh.created_at>=origin.started_at AND turn.started_at>=origin.ended_at
 AND old.tombstoned_at IS NULL
 AND reopened.on_behalf_of IS NULL AND reopened.actor LIKE '%@%'
 AND reopened.value->'delivery'->>'stage'='installed'
 AND reopened.value->'delivery'->>'repo'='taskqorg/fleet'
 AND reopened.value->'delivery'->>'branch'<>'';

-- name: TaskReopenedVisualWriterTurns :many
SELECT id, state, observation, started_at, ended_at,
 coalesce(data->'report'->>'outcome','')::text AS outcome,
 coalesce(data->'report'->>'liveCheck','')::text AS live_check,
 (parent_execution_id IS NOT DISTINCT FROM sqlc.arg(origin_id)::text AND delegation IS NULL)::boolean AS same_origin,
 coalesce(profile_id,data->'agentConfig'->>'id','')::text AS profile_id
FROM execution x
WHERE x.task_id=sqlc.arg(task_id)::text AND x.project_id='fleet' AND x.session_id=sqlc.arg(session_id)::text
 AND x.kind='agent_run' AND x.tombstoned_at IS NULL AND NOT execution_never_started(x)
ORDER BY x.seq;
