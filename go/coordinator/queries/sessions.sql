-- Sessions and their agent tool receipts (sessions.go, agent_receipts.go, agents.go).

-- name: ReceiptOf :one
-- An agent tool request identity the executor journaled, committed with its mutation (agent_receipts.go).
SELECT execution_id, directing_email, operation, payload_sha, result, authority FROM agent_tool_receipt WHERE id=$1;

-- name: ReceiptInsert :exec
INSERT INTO agent_tool_receipt(id, execution_id, directing_email, operation, payload_sha, result, authority)
VALUES (@id, @execution_id, @directing_email, @operation, @payload_sha, @result, @authority);

-- name: AgentsCompatibilityRuns :many
-- The latest execution in 30 days of each (harness, version, model, effort) combination run from agent definition @id
-- (agents.go agentCompatibility); @defs is [{"kind":"agent","id":@id}]. effort and revision are their JSON values (NULL: absent).
SELECT DISTINCT ON (coalesce(e.harness,'codex'),coalesce(e.harness_version,''),coalesce(e.model,''),coalesce(e.data->>'effort',''))
  coalesce(e.harness,'codex')::text AS harness, e.harness_version, coalesce(e.model,'')::text AS model, (e.data->'effort')::jsonb AS effort,
  e.state::text AS state, e.problem, e.id, coalesce(e.ended_at,e.started_at,e.updated_at)::text AS at, (d->'revision')::jsonb AS revision
FROM execution e CROSS JOIN LATERAL jsonb_array_elements(e.definitions) d
WHERE e.definitions @> @defs::jsonb AND d->>'kind'='agent' AND d->>'id'= @id::text AND coalesce(e.started_at,e.updated_at) >= now() - interval '30 days'
ORDER BY coalesce(e.harness,'codex'),coalesce(e.harness_version,''),coalesce(e.model,''),coalesce(e.data->>'effort',''),e.seq DESC;

-- name: SessionCodeAndState :one
SELECT d.code, (SELECT state FROM fleet_conversation_state(d.id))::text AS state FROM session d WHERE d.id = @id;

-- name: TaskSessionIDs :many
-- The sessions a task's executions ran in (deliveredTeardown).
SELECT e.session_id::text FROM execution e WHERE e.task_id = sqlc.narg(task_id) AND e.session_id IS NOT NULL
UNION SELECT s.id::text FROM session s WHERE s.task_id = sqlc.narg(task_id) OR s.subject = 'task:' || sqlc.narg(task_id)::text
-- One branch per parent column, so that each uses its index: joined on coalesce(), every session's payload was read.
UNION SELECT s.id::text FROM execution parent JOIN session s ON s.created_by_execution_id = parent.id
  WHERE parent.task_id = sqlc.narg(task_id) AND (s.payload->>'preset' = 'review' OR s.payload->>'role' = 'reviewer')
UNION SELECT s.id::text FROM execution parent JOIN session s ON s.parent_execution_id = parent.id
  WHERE parent.task_id = sqlc.narg(task_id) AND s.created_by_execution_id IS NULL
    AND (s.payload->>'preset' = 'review' OR s.payload->>'role' = 'reviewer');

-- name: SessionDelegations :many
-- The delegations a session takes part in, as parent or child (sessionGet).
SELECT delegation FROM execution WHERE delegation IS NOT NULL
  AND (delegation->>'parentSessionId' = @session_id::text OR delegation->>'childSessionId' = @session_id::text) ORDER BY seq;

-- name: ExecutionDelegations :many
-- The delegations an execution takes part in, as parent, child or continuation.
SELECT delegation FROM execution WHERE delegation IS NOT NULL
  AND (delegation->>'parentExecutionId' = @execution_id::text OR delegation->>'childExecutionId' = @execution_id::text
   OR delegation->>'continuationExecutionId' = @execution_id::text) ORDER BY seq;

-- name: SessionByID :one
SELECT * FROM session WHERE id=$1;

-- name: ClosedConversationSweepEnd :one
SELECT coalesce(max(seq), 0)::bigint FROM session;

-- name: OpenConversationPage :many
SELECT id, seq FROM session
WHERE seq > @after_seq AND seq <= @through_seq
  AND archived_at IS NULL AND tombstoned_at IS NULL
ORDER BY seq LIMIT @page_size;

-- name: SessionByIDLocked :one
SELECT * FROM session WHERE id=$1 FOR UPDATE;

-- name: SessionsByStartRequest :many
SELECT * FROM session
WHERE start_request = @start_request::text
   OR (has_start_aliases AND payload->'startAliases' @> jsonb_build_array(@start_request::text))
ORDER BY seq;

-- name: SessionSetFocus :exec
UPDATE session
SET payload = jsonb_set(payload, '{focus}', @focus::jsonb, true), updated_at = now()
WHERE id = @id::text;

-- name: SessionPublishingSuperseded :one
SELECT EXISTS (
 SELECT 1 FROM session AS prior
 JOIN session AS fresh ON fresh.task_id = sqlc.arg(task_id)::text
  AND fresh.project_id = prior.project_id AND fresh.seq > prior.seq
 WHERE prior.id = sqlc.arg(session_id)::text
  AND prior.project_id = sqlc.arg(project_id)::text
  AND fresh.payload->>'startBaseBranch' <> ''
)::boolean;

-- name: SessionPut :exec
INSERT INTO session(id, project_id, task_id, host_id, actor, directed_by, director_access_revoked_at,
 parent_execution_id, created_by_execution_id, created_by_session_id, source_session_id, pipeline_run_id,
 bot_id, created_at, archived_at, title, title_by, title_call, title_attempt_at, title_attempts, title_unknown_call, payload)
VALUES (@id, sqlc.narg(project_id), sqlc.narg(task_id), sqlc.narg(host_id), sqlc.narg(actor), sqlc.narg(directed_by),
 sqlc.narg(director_access_revoked_at), sqlc.narg(parent_execution_id), sqlc.narg(created_by_execution_id),
 sqlc.narg(created_by_session_id), sqlc.narg(source_session_id), sqlc.narg(pipeline_run_id),
 sqlc.narg(bot_id), sqlc.narg(created_at), sqlc.narg(archived_at), sqlc.narg(title), sqlc.narg(title_by), sqlc.narg(title_call),
 sqlc.narg(title_attempt_at), @title_attempts, sqlc.narg(title_unknown_call), @payload)
ON CONFLICT(id) DO UPDATE SET
 payload=(excluded.payload - 'cleanupMerge') ||
   CASE WHEN session.project_id IS NOT DISTINCT FROM excluded.project_id AND session.payload ? 'cleanupMerge'
     THEN jsonb_build_object('cleanupMerge', session.payload->'cleanupMerge') ELSE '{}'::jsonb END,
 updated_at=now(),
 project_id=excluded.project_id,
 task_id=excluded.task_id,
 host_id=excluded.host_id,
 actor=excluded.actor,
 directed_by=coalesce(session.directed_by, excluded.directed_by),
 director_access_revoked_at=excluded.director_access_revoked_at,
 parent_execution_id=excluded.parent_execution_id,
 created_by_execution_id=excluded.created_by_execution_id,
 created_by_session_id=excluded.created_by_session_id,
 source_session_id=excluded.source_session_id,
 pipeline_run_id=excluded.pipeline_run_id,
 bot_id=coalesce(excluded.bot_id, session.bot_id),
 created_at=excluded.created_at,
 archived_at=excluded.archived_at,
 title=CASE WHEN session.project_id IS NOT DISTINCT FROM excluded.project_id THEN session.title ELSE NULL END,
 title_by=CASE WHEN session.project_id IS NOT DISTINCT FROM excluded.project_id THEN session.title_by ELSE NULL END,
 title_call=CASE WHEN session.project_id IS NOT DISTINCT FROM excluded.project_id THEN session.title_call ELSE NULL END,
 title_attempt_at=CASE WHEN session.project_id IS NOT DISTINCT FROM excluded.project_id THEN session.title_attempt_at ELSE NULL END,
 title_attempts=CASE WHEN session.project_id IS NOT DISTINCT FROM excluded.project_id THEN session.title_attempts ELSE 0 END,
 title_unknown_call=CASE WHEN session.project_id IS NOT DISTINCT FROM excluded.project_id THEN session.title_unknown_call ELSE NULL END;

-- name: Messages :many
SELECT * FROM message
WHERE session_id = @session_id
 AND (sqlc.narg(request_id)::text IS NULL OR request_id = sqlc.narg(request_id))
ORDER BY seq;

-- name: MessagePut :exec
INSERT INTO message(id, session_id, execution_id, project_id, request_id, text, sent_by, source, payload)
VALUES (@id, @session_id, sqlc.narg(execution_id), sqlc.narg(project_id), sqlc.narg(request_id), sqlc.narg(text), sqlc.narg(sent_by), sqlc.narg(source), @payload)
ON CONFLICT(id) DO UPDATE SET payload=excluded.payload, updated_at=now(),
 session_id=excluded.session_id, execution_id=excluded.execution_id, project_id=excluded.project_id,
 request_id=excluded.request_id, text=excluded.text, sent_by=excluded.sent_by, source=excluded.source;

-- name: SessionOpenBySubject :one
-- The open conversation of one agent (a profile and role, not a bot) about a subject: at most one exists
-- (fleet-conversations.md#entities; a bot's is BotConversationBySubject).
SELECT id FROM session
WHERE subject = @subject::text AND bot_id IS NULL AND archived_at IS NULL AND tombstoned_at IS NULL
 AND (NOT @fleet_review::boolean OR project_id = @project_id::text)
 AND ((NOT @auto_review::boolean AND payload->'agentConfig'->>'id' IS NOT DISTINCT FROM sqlc.narg(profile_id)::text)
   OR (@fleet_review::boolean AND (
      (payload->>'reviewChoice'='auto' AND payload->'reviewPending'='true'::jsonb)
      OR (@auto_review::boolean AND payload->'agentConfig'->>'id' IN ('claude-reviewer','codex-reviewer')))))
 AND coalesce(payload->>'role','') = @role::text
ORDER BY seq DESC
LIMIT 1;


-- name: SessionWaitingDuplicate :one
-- The review conversation the same caller started with the same brief (director, profile, role, access, branch, site
-- target, review choice, account and host included) for exactly the same task. Only the run carrying the original
-- start message may be reused while it still waits to place (queued: no host, no stop).
SELECT s.id, e.id AS execution_id, coalesce(e.data->>'waitDetail','')::text AS wait_detail
FROM session s
JOIN message m ON m.session_id = s.id AND m.tombstoned_at IS NULL
 AND m.request_id = 'start:' || substr(s.start_request, length(s.project_id) + 2)
JOIN execution e ON e.id = m.execution_id AND e.session_id = s.id
JOIN session c ON c.id = s.created_by_session_id
WHERE s.project_id = @project_id::text AND s.archived_at IS NULL AND s.tombstoned_at IS NULL AND s.bot_id IS NULL
 AND coalesce(s.directed_by,'') = @directed_by::text
 AND s.created_by_session_id = @caller_session_id::text
 AND @brief_hash::text <> '' AND s.payload->>'reviewBriefHash' = @brief_hash::text
 AND s.payload->'agentConfig'->>'id' IS NOT DISTINCT FROM sqlc.narg(profile_id)::text
 AND coalesce(s.payload->>'role','') = @role::text
 AND coalesce(s.payload->>'access','') = @access::text
 AND coalesce(s.payload->>'branch','false') = @branch::text
 AND coalesce(s.payload->>'siteTargetId','') = @site_target_id::text
 AND coalesce(s.payload->>'reviewChoice','') = @review_choice::text
 AND coalesce(s.payload->>'account','') = @account::text AND coalesce(s.host_id,'') = @host_id::text
 AND CASE WHEN @task_id::text <> '' THEN s.task_id = @task_id::text
     ELSE s.task_id IS NULL AND @caller_task_id::text <> '' AND c.task_id = @caller_task_id::text END
 AND e.kind = 'agent_run' AND e.state = 'preparing' AND e.host_id IS NULL AND e.tombstoned_at IS NULL
 AND e.data->>'stopRequested' IS DISTINCT FROM 'true'
ORDER BY e.seq DESC
LIMIT 1;

-- name: SessionAddStartAlias :exec
-- A start reused for a waiting review: its request identity answers the same conversation on a retry.
UPDATE session SET payload = jsonb_set(payload, '{startAliases}',
  coalesce(payload->'startAliases', '[]'::jsonb) || jsonb_build_array(@start_request::text)), updated_at = now()
WHERE id = @id;

-- name: SessionReleasePending :one
-- A turn waits for the working-area release and its observed result.
SELECT EXISTS(SELECT 1 FROM command
 WHERE session_id = @session_id AND kind = 'teardown'
 AND ((status IN ('pending','accepted','started') AND payload #>> '{payload,releaseWorkspace}' = 'true')
   OR (status IN ('pending','accepted','started','unknown') AND payload #>> '{payload,dehydrate}' = 'true')))::bool;

-- name: BotSubjectSessionIDs :many
SELECT id FROM session WHERE subject = ANY(@subjects::text[]) AND bot_id IS NOT NULL AND tombstoned_at IS NULL;

-- name: PrivateSessionHandoutGranted :one
-- Hold the private grant through first command delivery. Roster revocation updates this row.
SELECT (project_id IS NULL AND director_access_revoked_at IS NULL)::boolean AS granted
FROM session WHERE id = @session_id::text AND tombstoned_at IS NULL
FOR SHARE NOWAIT;
