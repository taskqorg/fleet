-- Host commands (commands.go, docs/designs/fleet-standard.md S5): commandTransition alone moves a command's status.

-- name: CommandByID :one
SELECT * FROM command WHERE id=$1;

-- name: Commands :many
SELECT * FROM command
WHERE (sqlc.narg(execution_id)::text IS NULL OR execution_id = sqlc.narg(execution_id))
 AND (sqlc.narg(session_id)::text IS NULL OR session_id = sqlc.narg(session_id))
 AND (sqlc.narg(kind)::text IS NULL OR kind = sqlc.narg(kind))
 AND (sqlc.narg(status)::text IS NULL OR status::text = sqlc.narg(status))
ORDER BY seq;

-- name: CommandUpsert :exec
-- A new command starts with its status; a put of an existing one changes everything but its status and stop detail.
INSERT INTO command(id, execution_id, session_id, host_id, project_id, kind, status, stop_detail, handed_out, traceparent, payload, payload_refs)
VALUES (@id, @execution_id, @session_id, @host_id, @project_id, @kind, @status, @stop_detail, @handed_out, @traceparent, @payload, sqlc.narg(payload_refs)::jsonb)
ON CONFLICT (id) DO UPDATE SET execution_id=excluded.execution_id, session_id=excluded.session_id, host_id=excluded.host_id,
 project_id=excluded.project_id, kind=excluded.kind, handed_out=excluded.handed_out, traceparent=excluded.traceparent,
 payload=excluded.payload, payload_refs=excluded.payload_refs, updated_at=now();

-- name: CommandStatusOf :one
SELECT status FROM command WHERE id=$1 FOR UPDATE;

-- name: CommandMove :exec
UPDATE command SET status = @status, stop_detail=coalesce(sqlc.narg(stop_detail), stop_detail), updated_at=now() WHERE id = @id;

-- name: CommandsStopOpen :many
-- Stop the open commands of an execution, a host or one command (each filter optional; at least one is given): those
-- in one of the given statuses, with optional kinds. Returns the stopped ids.
UPDATE command SET status='stopped', stop_detail=coalesce(sqlc.narg(stop_detail), stop_detail), updated_at=now()
WHERE status = ANY (CAST(sqlc.arg(statuses)::text[] AS command_status[]))
 AND (sqlc.narg(execution_id)::text IS NULL OR execution_id=sqlc.narg(execution_id))
 AND (sqlc.narg(host_id)::text IS NULL OR host_id=sqlc.narg(host_id))
 AND (sqlc.narg(id)::text IS NULL OR id=sqlc.narg(id))
 AND (sqlc.narg(kinds)::text[] IS NULL OR kind = ANY (sqlc.narg(kinds)::text[]))
RETURNING id;

-- name: CommandHandOut :exec
-- The coordinator's delivery fence: the command reached a poll reply.
UPDATE command SET handed_out=true, updated_at=now() WHERE id=$1 AND handed_out=false;

-- name: CommandsPendingCount :one
SELECT count(*)::int AS n, coalesce(bool_or(e.data ? 'pipelineRunId' AND c.kind = ANY (@kinds::text[])), false)::boolean AS pipeline
FROM command c LEFT JOIN execution e ON e.id=c.execution_id WHERE c.host_id = @host_id AND c.status='pending';

-- name: CommandsOfExecution :many
-- An execution's commands in creation order (transport_inspect).
SELECT id, kind, status FROM command WHERE execution_id=$1 ORDER BY seq;

-- name: CommandsStranded :many
-- Open commands of a terminal execution: a start whose exact process has closed, and a stop of a run without a host.
SELECT c.id::text AS id, c.kind::text AS kind
FROM command c JOIN execution e ON e.id = c.execution_id AND e.host_id = c.host_id
WHERE c.kind = 'start' AND c.status IN ('accepted', 'started') AND c.tombstoned_at IS NULL
  AND e.state IN ('succeeded', 'failed', 'cancelled') AND e.tombstoned_at IS NULL
  AND (sqlc.narg('command_id')::text IS NULL OR c.id = sqlc.narg('command_id')::text)
  AND EXISTS (
    SELECT 1 FROM event ev WHERE ev.execution_id = e.id AND ev.type = 'process.closed'
      AND NOT ev.delta AND ev.tombstoned_at IS NULL
      AND ev.id = 'event:' || e.id || ':' || c.id || '-' || ev.event_seq::text
  )
UNION ALL
SELECT c.id::text AS id, c.kind::text AS kind
FROM command c JOIN execution e ON e.id = c.execution_id AND e.host_id IS NULL
WHERE c.kind = 'stop' AND c.status = 'pending' AND c.host_id IS NULL AND c.tombstoned_at IS NULL
  AND e.state IN ('succeeded', 'failed', 'cancelled') AND e.tombstoned_at IS NULL
  AND (sqlc.narg('command_id')::text IS NULL OR c.id = sqlc.narg('command_id')::text)
ORDER BY id;

-- name: NativeSpawnFirstFailure :one
-- Observations compare with the first durably settled failure of this launch generation.
SELECT coalesce((
  SELECT id FROM execution
  WHERE coalesce(project_id, '') = @project_id::text
    AND data->>'launchTriggerId' = @trigger_id::text
    AND session_id = @session_id::text AND host_id = @host_id::text
    AND data->'nativeSpawnObservation'->>'generation' = @generation::text
    AND data->'nativeSpawnObservation'->>'decision' = 'first_failure'
  LIMIT 1
), '')::text;

-- name: LegacyMergeAdmissionCommandIDs :many
-- Old admissions can only be identified by recomputing the hash with a retained command ID.
SELECT id FROM command
WHERE project_id = @project_id::text AND kind = 'publishing'
  AND payload->'payload'->>'action' = 'request_merge'
  AND md5(payload->'payload'->>'requestId') = md5(@request_id::text)
  AND payload->'payload'->>'requestId' = @request_id::text
  AND id <> @current_id::text
UNION ALL
SELECT id FROM command
WHERE session_id = ANY(@session_ids::text[]) AND kind IN ('start', 'input')
  AND id <> @current_id::text;

-- name: PublishingRequestResult :one
-- The result of a publishing request that completed before, read from its command and the host's record of it (the
-- command's own status can come later). A request is the same only from the same run: agents use one id ('t-1-publish-1') again in a later run, for another change.
SELECT (c.payload->'payload')::jsonb AS request, (a.value->'result')::jsonb AS result FROM command c
JOIN audit_log a ON a.project_id = c.project_id AND a.publishing_target = lower('publishing:' || (c.payload->'payload'->>'repo'))
 AND a.publishing_command_key = md5(c.id) AND a.field IN (@action::text, @action::text || '_superseded')
WHERE c.project_id = @project_id::text AND c.kind = 'publishing'
 AND c.payload->'payload'->>'action' = @action::text AND c.payload->'payload'->>'requestId' = @request_id::text
 AND coalesce(c.payload->'payload'->>'sourceExecutionId', '') = @source_execution_id::text
 AND coalesce(a.value->>'error', '') = '' AND a.value ? 'result'
ORDER BY a.at DESC LIMIT 1;
