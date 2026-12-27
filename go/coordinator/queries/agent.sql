-- Agent session tools (agent.go): the reads of handoff, transition, ask/reply, worker_done, execution_status,
-- task attach and focus that are not record reads.

-- name: AgentTranscriptArtifacts :many
-- The artifacts of a session's executions, in creation order (a handoff's results).
SELECT a.execution_id, a.id, a.name, a.content_hash FROM artifact a
WHERE a.execution_id IN (SELECT e.id FROM execution e WHERE e.session_id = @session_id::text)
AND a.state = 'stored' AND a.tombstoned_at IS NULL
ORDER BY a.seq;

-- name: AgentExecutionLink :one
-- An execution's task and project columns.
SELECT task_id, project_id FROM execution WHERE id = @id;

-- name: AgentReadinessData :many
-- The data of an execution's readiness events, in order.
SELECT (payload->'data')::jsonb AS data FROM event WHERE NOT delta AND execution_id = @execution_id::text AND type='readiness' ORDER BY seq;

-- name: ProjectForgeReadiness :many
-- Unreadable checks cannot replace an observed permission decision for another
-- branch or an earlier definitive decision on the same publishing route.
-- Fence the project filter before probing the much larger event history.
WITH eligible AS MATERIALIZED (
 SELECT c.execution_id, c.host_id, c.seq,
  (CASE WHEN e.data->>'createdAt' ~ '^[0-9]{1,15}$' THEN (e.data->>'createdAt')::bigint ELSE 0 END)::bigint AS requested_at_ms
 FROM command c
 JOIN execution e ON e.id = c.execution_id
 WHERE e.project_id = @project_id::text AND c.host_id IS NOT NULL AND
  ((c.kind = 'readiness' AND c.status IN ('completed', 'failed') AND c.payload->'payload'->>'routeTest' IS NULL) OR
   (c.kind = 'start' AND c.status = 'failed'))
  AND ((c.kind = 'readiness' AND e.kind = 'host_job') OR (c.kind = 'start' AND e.kind = 'agent_run'))
)
SELECT DISTINCT ON (c.host_id, item->>'target') c.host_id, item::jsonb AS data, c.requested_at_ms
FROM eligible c
JOIN event v ON v.execution_id = c.execution_id AND NOT v.delta AND v.type = 'readiness'
 AND v.payload->'data'->>'hostId' = c.host_id
CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(v.payload->'data'->'checks') = 'array'
 THEN v.payload->'data'->'checks' ELSE '[]'::jsonb END) item
WHERE item->>'check' = 'forge-merge' AND item->>'status' IN ('ok', 'failed', 'unknown')
ORDER BY c.host_id, item->>'target', (item->>'status' <> 'unknown') DESC, c.seq DESC, v.seq DESC;

-- name: ProjectMergeProbe :one
SELECT status::text AS status FROM command
WHERE project_id = @project_id::text AND host_id = @host_id::text AND kind = 'readiness'
 AND payload->'payload'->>'forgeMergeProbe' = @target::text
ORDER BY seq DESC LIMIT 1;

-- name: AgentSessionHandoffs :many
-- A session's handoffs in order (session_get); the caller leaves out their text.
SELECT id, project_id, state, payload FROM handoff WHERE session_id = @session_id ORDER BY seq;

-- name: AgentTaskProject :one
SELECT id, project_id FROM task WHERE id = @id;

-- name: AgentTaskHeld :one
SELECT EXISTS(SELECT 1 FROM task WHERE id = @id AND pause_reason='held');

-- name: AgentSessionOtherTask :one
-- An execution of the session already bound to a task other than @task_id.
SELECT EXISTS(SELECT 1 FROM execution WHERE session_id = @session_id::text AND task_id IS NOT NULL AND task_id <> @task_id::text);

-- name: AgentSessionActive :one
-- Work in flight for a session: an open execution of it, of a delegation it made or of a pipeline run it started, or a
-- queued or steering message.
SELECT EXISTS (
 SELECT 1 FROM execution e WHERE e.state IN ('preparing','running','waiting')
 AND NOT (e.data ? 'receiptHistoryOnly')
 AND (e.session_id = @session_id::text OR EXISTS (SELECT 1 FROM execution p WHERE p.session_id = @session_id::text AND (
  (e.delegation IS NOT NULL AND e.parent_execution_id=p.id) OR
  (p.kind='pipeline_run' AND e.data->>'pipelineRunId'=p.id)
 )))
) OR EXISTS (
 SELECT 1 FROM queued_message WHERE session_id = @session_id::text AND state IN ('queued','steering')
) AS active;

-- name: AgentProjectLive :one
SELECT EXISTS(SELECT 1 FROM definition WHERE kind='project' AND id = @id AND retired_at IS NULL);

-- name: AgentSessionPayload :one
-- A session's payload: the record fields without a column (session_resume).
SELECT payload FROM session WHERE id = @id;

-- name: ExecutionSessions :many
-- The session of each of these executions, in one read (foldedText groups the waiting child wakes by it).
SELECT id, coalesce(session_id, '')::text AS session_id FROM execution WHERE id = ANY (@ids::text[]);

-- name: QueuedMessages :many
SELECT * FROM queued_message
WHERE (sqlc.narg(session_id)::text IS NULL OR session_id = sqlc.narg(session_id))
 AND (sqlc.narg(request_id)::text IS NULL OR request_id = sqlc.narg(request_id))
 AND (sqlc.narg(state)::text IS NULL OR state = sqlc.narg(state))
 AND (sqlc.narg(steer_command_id)::text IS NULL OR steer_command_id = sqlc.narg(steer_command_id))
 AND NOT EXISTS (SELECT 1 FROM task_wake w WHERE w.id=queued_message.request_id
  AND queued_message.source='wake' AND queued_message.state='cancelled'
  AND w.kind='reply' AND (w.disposition='read by asking session' OR w.cursor_id IS NOT NULL))
ORDER BY seq;

-- name: QueuedMessageForWithdrawal :one
SELECT * FROM queued_message WHERE id = @id::text AND session_id = @session_id::text AND tombstoned_at IS NULL;

-- name: QueuedActiveMessages :many
-- The dispatch and steer recovery paths keep the open-index predicate in generic plans too.
SELECT * FROM queued_message
WHERE state IN ('queued','steering') AND state = sqlc.arg(state)::text
 AND (sqlc.narg(session_id)::text IS NULL OR session_id = sqlc.narg(session_id))
-- Fleet messages wait behind owner input. Reply and chat timestamps retain database precision.
ORDER BY (sent_by IS NOT DISTINCT FROM 'Fleet' AND NOT (source IS NOT DISTINCT FROM 'wake' AND coalesce(request_id,'') LIKE 'reply:%')),
 created_at, seq;

-- name: QueuedMessagePut :exec
INSERT INTO queued_message(id, session_id, project_id, task_id, request_id, text, state, execution_id, steer_command_id, sent_by, source, created_at, payload)
VALUES (@id, @session_id, sqlc.narg(project_id), sqlc.narg(task_id), sqlc.narg(request_id), sqlc.narg(text), sqlc.narg(state), sqlc.narg(execution_id), sqlc.narg(steer_command_id), sqlc.narg(sent_by), sqlc.narg(source), sqlc.narg(created_at), @payload)
ON CONFLICT(id) DO UPDATE SET payload=excluded.payload, updated_at=now(),
 session_id=excluded.session_id, project_id=excluded.project_id, task_id=excluded.task_id, request_id=excluded.request_id,
 text=excluded.text, state=excluded.state, execution_id=excluded.execution_id, steer_command_id=excluded.steer_command_id,
 sent_by=excluded.sent_by, source=excluded.source, created_at=excluded.created_at;

-- name: HandoffByID :one
SELECT * FROM handoff WHERE id=$1;

-- name: HandoffsByState :many
SELECT * FROM handoff WHERE state = @state::text ORDER BY seq;

-- name: HandoffPut :exec
INSERT INTO handoff(id, session_id, project_id, state, payload)
VALUES (@id, @session_id, sqlc.narg(project_id), sqlc.narg(state), @payload)
ON CONFLICT(id) DO UPDATE SET payload=excluded.payload, updated_at=now(),
 session_id=excluded.session_id, project_id=excluded.project_id, state=excluded.state;

-- name: SessionForks :many
SELECT * FROM session_fork
WHERE source_session_id = @source_session_id
 AND (sqlc.narg(request_id)::text IS NULL OR request_id = sqlc.narg(request_id))
ORDER BY seq;

-- name: SessionForkPut :exec
INSERT INTO session_fork(id, session_id, source_session_id, project_id, request_id, payload)
VALUES (@id, @session_id, @source_session_id, sqlc.narg(project_id), sqlc.narg(request_id), @payload)
ON CONFLICT(id) DO UPDATE SET payload=excluded.payload, updated_at=now(),
 session_id=excluded.session_id, source_session_id=excluded.source_session_id, project_id=excluded.project_id, request_id=excluded.request_id;

-- name: SessionTransitions :many
SELECT * FROM session_transition WHERE session_id = @session_id ORDER BY seq;

-- name: SessionTransitionPut :exec
INSERT INTO session_transition(id, session_id, project_id, payload)
VALUES (@id, @session_id, sqlc.narg(project_id), @payload)
ON CONFLICT(id) DO UPDATE SET payload=excluded.payload, updated_at=now(),
 session_id=excluded.session_id, project_id=excluded.project_id;

-- name: WorkerDonePut :exec
INSERT INTO worker_done(id, execution_id, project_id, payload)
VALUES (@id, sqlc.narg(execution_id), sqlc.narg(project_id), @payload)
ON CONFLICT(id) DO UPDATE SET payload=excluded.payload, updated_at=now(),
 execution_id=excluded.execution_id, project_id=excluded.project_id;

-- name: WorkerDoneAcceptedReport :one
SELECT EXISTS (
 SELECT 1 FROM worker_done
 WHERE execution_id=sqlc.arg(execution_id) AND project_id IS NOT DISTINCT FROM sqlc.narg(project_id)
  AND payload->>'action'='accepted' AND payload->'report'=sqlc.arg(report)::jsonb
)::boolean;

-- name: ExecutionActivityRows :many
-- Activity events of one execution over event_execution (reads event.at and lightweight block metadata, no archived payloads).
SELECT
 ev.seq,
 coalesce(ev.event_seq, 0)::bigint AS event_seq,
 ev.delta,
 coalesce(ev.type, '')::text AS type,
 coalesce(ev.at, ev.updated_at)::timestamptz AS at,
 coalesce(ev.payload->'data'->'update'->>'sessionUpdate', '')::text AS acp_update,
 coalesce(ev.payload->'data'->'update'->>'toolCallId', '')::text AS acp_tool_call_id,
 coalesce(ev.payload->'data'->'item'->>'type', '')::text AS item_type,
 coalesce(
  nullif(ev.payload->'data'->'update'->>'title', ''),
  nullif(ev.payload->'data'->'update'->>'name', ''),
  (
   SELECT c->>'name'
   FROM jsonb_array_elements(
    CASE
     WHEN jsonb_typeof(ev.payload->'data'->'message'->'content') = 'array' THEN ev.payload->'data'->'message'->'content'
     WHEN jsonb_typeof(ev.payload->'data'->'content') = 'array' THEN ev.payload->'data'->'content'
     ELSE '[]'::jsonb
    END
   ) WITH ORDINALITY AS t(c, ord)
   WHERE c->>'type' = 'tool_use' AND coalesce(c->>'name', '') <> ''
   ORDER BY ord DESC
   LIMIT 1
  ),
  ''
 )::text AS in_flight_tool,
 coalesce((
  SELECT jsonb_agg(jsonb_build_object(
   'kind', coalesce(b->>'kind', ''),
   'name', coalesce(b->>'name', ''),
   'state', coalesce(b->>'state', '')
  ))
  FROM jsonb_array_elements(
   CASE WHEN jsonb_typeof(ev.payload->'data'->'fleetNormalized'->'blocks') = 'array'
        THEN ev.payload->'data'->'fleetNormalized'->'blocks'
        ELSE '[]'::jsonb END
  ) AS b
 ), '[]'::jsonb)::jsonb AS blocks
FROM (
 -- A stored payload is mostly compressed, and each read of it unpacks it again. `|| '{}'` unpacks it once per row
 -- for the filter and every column; OFFSET 0 keeps the planner from folding this back into the outer query.
 SELECT seq, event_seq, delta, type, at, updated_at, payload || '{}'::jsonb AS payload
 FROM event
 WHERE execution_id = @execution_id::text
 OFFSET 0
) ev
WHERE fleet_run_activity(ev.type, ev.delta, ev.payload)
ORDER BY ev.seq ASC;

-- name: ExecutionLastClosedDelta :one
-- Latest compacted stream delta chunk for an execution (preserves max timestamp and latest-by-event_seq action after cleanupClosedDeltas).
SELECT
 event_seq,
 event_type::text AS event_type,
 coalesce(action_name, event_type)::text AS action_name,
 event_at::timestamptz AS at,
 (SELECT max(c2.event_at) FROM closed_delta_identity c2
  WHERE c2.execution_id = @execution_id::text
   AND c2.event_at IS NOT NULL
   AND c2.event_type NOT IN ('protocol.write', 'limit_reading', 'steer.result', 'resource.observation'))::timestamptz AS max_at
FROM closed_delta_identity
WHERE execution_id = @execution_id::text
 AND event_at IS NOT NULL
 AND event_type NOT IN ('protocol.write', 'limit_reading', 'steer.result', 'resource.observation')
ORDER BY event_seq DESC, event_at DESC
LIMIT 1;

-- name: ExecutionHostObservation :one
-- Host liveness observation for an execution's assigned host.
SELECT
 h.last_seen_at,
 (jsonb_typeof(h.payload->'activeExecutions') IS NOT DISTINCT FROM 'array')::boolean AS has_active_executions,
 coalesce(h.payload->'activeExecutions' ? @execution_id::text, false)::boolean AS execution_active
FROM host_observation h
WHERE h.id = @host_id::text;

-- name: ExecutionStallProblem :one
-- Open agent-inactivity or stuck Problem for one execution, if any.
SELECT
 p.id,
 p.cause,
 p.rule,
 p.text,
 p.opened_at,
 coalesce((SELECT c.code FROM entity_code c WHERE c.entity_id = p.id AND c.superseded_by IS NULL ORDER BY c.issued_at DESC LIMIT 1), '')::text AS code
FROM problem p
WHERE p.cause IN ('problem:agent-inactivity:' || @execution_id::text, 'problem:executor-attempt-observation:' || @execution_id::text, 'problem:execution:' || @execution_id::text || ':stuck')
 AND p.state = 'open'
ORDER BY p.opened_at DESC
LIMIT 1;
