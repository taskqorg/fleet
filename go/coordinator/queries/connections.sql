-- API connections, connection keys and run tokens (connections.go, key_states.go; migration 78). key_states.go alone
-- moves a key's state after the key is added.

-- name: ConnectionKeyStateOf :one
SELECT state FROM connection_key WHERE id=$1 FOR UPDATE;

-- name: ConnectionKeyMove :exec
UPDATE connection_key SET state= @state, updated_at=now() WHERE id= @id;

-- name: DeleteAPIConnection :exec
-- A deleted connection with its keys (foreign key) and its history (audit rows); an audit row records the delete.
WITH c AS (DELETE FROM api_connection WHERE id= @id::text)
DELETE FROM audit_log WHERE target= @id::text;

-- name: RevokeExecutionTokens :execrows
-- The open tokens of an execution.
UPDATE run_token SET revoked_at=to_timestamp(sqlc.arg(at)::float8/1000), payload=payload - 'value', updated_at=now() WHERE execution_id= @execution_id::text AND revoked_at IS NULL;

-- name: RevokeStepTokensBefore :exec
-- At start no api step call of an earlier process is in flight.
UPDATE run_token SET revoked_at=to_timestamp(sqlc.arg(at)::float8/1000), updated_at=now()
 WHERE step AND revoked_at IS NULL AND coalesce(created_at, 'epoch') < to_timestamp(sqlc.arg(started)::float8/1000);

-- name: DanglingRunTokens :many
-- The ordinary execution token marks a run as eligible for cleanup. Its sibling tokens stay
-- eligible even if that token was already revoked during a partial cleanup.
SELECT t.id FROM run_token t
WHERE t.revoked_at IS NULL AND t.execution_id IS NOT NULL
 AND EXISTS (SELECT 1 FROM run_token own WHERE own.execution_id=t.execution_id AND own.step IS NULL AND own.personal IS NULL)
 AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.id=t.execution_id AND e.kind IN ('agent_run','host_job')
  AND e.state IN ('preparing','running','waiting'))
ORDER BY t.seq;

-- name: LockDanglingRunTokenExecution :exec
-- Serialize dangling-token cleanup with concurrent execution state transitions (e.g. a late receipt restoring waiting)
-- before rechecking eligibility, without acquiring GLOBAL.
SELECT e.id FROM execution e JOIN run_token t ON t.execution_id = e.id
WHERE t.id = $1 FOR SHARE OF e;

-- name: RevokeDanglingRunToken :execrows
UPDATE run_token t SET revoked_at=now(), payload=t.payload - 'value', updated_at=now()
WHERE t.id=$1 AND t.revoked_at IS NULL
 AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.id=t.execution_id AND e.kind IN ('agent_run','host_job')
  AND e.state IN ('preparing','running','waiting'));

-- name: ConnHasActiveKey :one
-- Whether connection name has an active key.
SELECT EXISTS (SELECT 1 FROM connection_key WHERE connection_id= @name::text AND state='active');

-- name: ConnTakesCalls :one
-- Whether connection name takes calls: its intake is all and it has an active key.
SELECT EXISTS (SELECT 1 FROM api_connection c WHERE c.id='connection:' || @name::text AND c.payload->>'intake'='all'
 AND EXISTS (SELECT 1 FROM connection_key k WHERE k.connection_id= @name::text AND k.state='active'));


-- name: ConnKeyRequestByRequest :one
-- A project's key request by its request id, as the project's questions show it (projects.go projectQuestionJSON).
SELECT text, (jsonb_build_object('id',id,'projectId',project_id,'requestId',request_id,'text',text,'state',CASE WHEN state='open' THEN 'waiting' ELSE state::text END,
 'createdAt',(extract(epoch FROM asked_at)*1000)::bigint,'actor',asked_by) || CASE WHEN state='answered' THEN jsonb_build_object('answer',answer,'answeredAt',(extract(epoch FROM answered_at)*1000)::bigint,'answeredBy',answered_by) ELSE '{}' END)::jsonb AS question
 FROM question WHERE kind='secret' AND project_id= @project_id::text AND request_id= @request_id::text LIMIT 1;

-- name: ConnExecutionSession :one
SELECT session_id FROM execution WHERE id=$1;

-- name: ConnOpenKeyRequests :many
-- The open key requests of a connection.
SELECT id FROM question WHERE kind='secret' AND state='open' AND options->>'connection'= @connection::text ORDER BY seq;

-- name: ConnKeyRequest :one
-- A key request: its state, answer and the connection it names ('' when it names none).
SELECT state::text AS state, coalesce(answer,'')::text AS answer,
 (CASE WHEN jsonb_typeof(options->'connection')='string' THEN options->>'connection' ELSE '' END)::text AS connection
 FROM question WHERE id=$1 AND kind='secret';

-- name: ConnCallPhases :many
-- Call rows already recorded with their transfer phase ('' for a one-line call; upload-unaccounted: a completed upload
-- whose usage is not accounted yet). awaits_line: the hub's record of a call whose gateway line is still to come.
SELECT id, (CASE WHEN data->>'phase'='completed' AND data->'transfer'->>'direction'='upload' AND NOT data ? 'uploadAccounted'
 THEN 'upload-unaccounted' ELSE coalesce(data->>'phase','') END)::text AS phase,
 coalesce((data->>'tool'='site_call' OR data->>'hubTool'='connection_call') AND NOT data ? 'gatewayLine', false)::boolean AS awaits_line
 FROM execution WHERE id = ANY(@ids::text[])
UNION ALL SELECT id, ''::text, false FROM tool_call_receipt WHERE id=ANY(@ids::text[]);

-- name: ConnCallParent :one
-- The lineage a call row takes from the execution it was made for.
SELECT task_id, session_id, directed_by, pipeline_id, pipeline_revision, step_id, profile_id, profile_revision FROM execution WHERE id=$1;

-- name: ConnPersonExists :one
SELECT EXISTS (SELECT 1 FROM person WHERE email=$1);

-- name: ConnCallProblem :exec
-- A failed call's problem, unless one is recorded.
UPDATE execution SET problem= @problem::text WHERE id= @id::text AND (problem IS NULL OR problem='unknown:unreported');

-- name: ConnJobCall :one
-- The other call that holds a job's key, and whether the job is charged.
SELECT e.id, coalesce(t.connection_cost IS NOT NULL, false)::boolean AS charged
FROM execution e LEFT JOIN execution_totals t ON t.execution_id=e.id
WHERE e.kind='tool_run' AND e.data ? 'usageKey' AND e.data->>'usageKey'= @usage_key::text AND e.id<> @id::text
ORDER BY charged DESC, e.seq LIMIT 1;

-- name: ConnSetUsageKey :exec
UPDATE execution SET data=jsonb_set(data,'{usageKey}',to_jsonb(@usage_key::text)) WHERE id= @id::text;

-- name: ConnJobAdopt :exec
-- The submit of a pipeline step that had no clear answer started this job.
UPDATE execution SET data=jsonb_set(data,'{usageKey}',to_jsonb(@usage_key::text)) WHERE id=(SELECT s.id FROM execution s
 WHERE s.parent_execution_id= @step::text AND s.kind='tool_run' AND s.data->>'tool'= @tool::text AND NOT s.data ? 'usageKey' ORDER BY s.seq DESC LIMIT 1);

-- name: ConnJobsUnread :many
-- The jobs Fleet started since @since that have no charge yet, with the provider of their connection.
SELECT e.id, (e.data->>'connection')::text AS connection, (e.data->>'tool')::text AS tool, (e.data->>'usageKey')::text AS usage_key,
 coalesce(e.project_id,'')::text AS project_id, coalesce(e.directed_by,'')::text AS directed_by, e.started_at::pg_catalog.timestamptz AS started_at,
 coalesce(c.provider,c.payload->>'provider','')::text AS provider
FROM execution e JOIN api_connection c ON c.id='connection:'||(e.data->>'connection') LEFT JOIN execution_totals t ON t.execution_id=e.id
WHERE e.kind='tool_run' AND e.data ? 'usageKey' AND t.connection_cost IS NULL AND e.started_at>= @since::pg_catalog.timestamptz ORDER BY e.seq;

-- name: ConnTransferComplete :execrows
-- A transfer's completion over its started row (or an upload's completed row not yet accounted): problem, the patch
-- and its end.
WITH patch AS (SELECT @patch::jsonb AS fields)
UPDATE execution SET problem= sqlc.narg(problem)::text,
 data=data || CASE WHEN coalesce(project_id, '') = '' THEN patch.fields - 'gatewayDecision' ELSE patch.fields END,
 ended_at=started_at+make_interval(secs => sqlc.arg(ms)::bigint/1000.0)
FROM patch WHERE id= @id::text AND
 (data->>'phase'='started' OR (@upload::boolean AND data->>'phase'='completed' AND NOT data ? 'uploadAccounted'));

-- name: ConnTransferTotals :exec
-- A completed transfer's measured wall and active time.
UPDATE execution_totals SET wall_ms= @ms::bigint,wall_ms_basis='measured',active_ms= @ms::bigint,active_ms_basis='measured',computed_at=now()
 WHERE execution_id= @id::text AND EXISTS (SELECT 1 FROM execution e WHERE e.id= @id::text AND e.started_at IS NOT NULL);

-- name: ConnExecutionExists :one
SELECT EXISTS (SELECT 1 FROM execution e WHERE e.id = @id::text UNION ALL SELECT 1 FROM tool_call_receipt r WHERE r.id = @id::text);

-- name: ConnRecorded :one
-- The amount recorded for the calls of a key, or of a whole connection, that started in [since, until) (ms), and whether
-- one of them used the tool @rounds.
SELECT coalesce(sum((t.connection_cost->>'amount')::numeric),0)::float8 AS amount, coalesce(bool_or(e.data->>'tool'= @rounds::text),false)::boolean AS rounded
 FROM execution e JOIN execution_totals t ON t.execution_id=e.id
 WHERE e.kind='tool_run' AND e.data->>'connection'= @connection::text AND (sqlc.narg(fingerprint)::text IS NULL OR e.data->>'keyFingerprint'=sqlc.narg(fingerprint)::text)
 AND (e.data->>'startedAt')::bigint>= @since::bigint AND (e.data->>'startedAt')::bigint< @until::bigint;

-- name: APIConnectionByID :one
SELECT * FROM api_connection WHERE id=$1;

-- name: APIConnectionByIDLocked :one
SELECT * FROM api_connection WHERE id=$1 FOR UPDATE;

-- name: APIConnections :many
SELECT * FROM api_connection ORDER BY seq;

-- name: APIConnectionPut :execrows
-- Keep an existing name bound to its provider, including when an SSH grant or key import races enrollment.
INSERT INTO api_connection(id, name, provider, holder, project_id, payload)
VALUES (@id, @name, sqlc.narg(provider), sqlc.narg(holder), sqlc.narg(project_id), @payload)
ON CONFLICT(id) DO UPDATE SET payload=excluded.payload ||
 jsonb_strip_nulls(jsonb_build_object('healthProbeAfter', api_connection.payload->'healthProbeAfter')), updated_at=now(),
 name=excluded.name, holder=excluded.holder, project_id=excluded.project_id
WHERE api_connection.provider IS NOT DISTINCT FROM excluded.provider;

-- name: ConnectionKeyByID :one
SELECT * FROM connection_key WHERE id=$1;

-- name: ConnectionKeyLock :one
SELECT * FROM connection_key WHERE id=$1 FOR UPDATE;

-- name: ConnectionKeys :many
SELECT * FROM connection_key
WHERE (sqlc.narg(connection_id)::text IS NULL OR connection_id = sqlc.narg(connection_id)) ORDER BY seq;

-- name: ConnectionKeyPut :exec
-- Writes a connection key without touching state (new rows start active; key_states.go alone moves state).
INSERT INTO connection_key(id, connection_id, fingerprint, added_at, project_id, payload)
VALUES (@id, @connection_id, sqlc.narg(fingerprint), sqlc.narg(added_at), sqlc.narg(project_id), @payload)
ON CONFLICT(id) DO UPDATE SET payload=excluded.payload, updated_at=now(),
 connection_id=excluded.connection_id, fingerprint=excluded.fingerprint, added_at=excluded.added_at, project_id=excluded.project_id;

-- name: RunTokenByID :one
SELECT * FROM run_token WHERE id=$1;

-- name: RunTokens :many
SELECT * FROM run_token ORDER BY seq;

-- name: RunTokensOpen :many
SELECT * FROM run_token WHERE revoked_at IS NULL ORDER BY seq;

-- name: RunTokensPersonal :many
SELECT * FROM run_token WHERE personal IS NOT NULL ORDER BY seq;

-- name: RunTokenPut :exec
INSERT INTO run_token(id, sha256, execution_id, pipeline_run_id, personal, step, directed_by, created_at, revoked_at, director_access_revoked_at, project_id, payload)
VALUES (@id, sqlc.narg(sha256), sqlc.narg(execution_id), sqlc.narg(pipeline_run_id), sqlc.narg(personal), sqlc.narg(step), sqlc.narg(directed_by), sqlc.narg(created_at), sqlc.narg(revoked_at), sqlc.narg(director_access_revoked_at), sqlc.narg(project_id), @payload)
ON CONFLICT(id) DO UPDATE SET payload=excluded.payload, updated_at=now(),
 sha256=excluded.sha256, execution_id=excluded.execution_id, pipeline_run_id=excluded.pipeline_run_id, personal=excluded.personal,
 step=excluded.step, directed_by=excluded.directed_by, created_at=excluded.created_at, revoked_at=excluded.revoked_at,
 director_access_revoked_at=excluded.director_access_revoked_at, project_id=excluded.project_id;

-- name: RunTokenUpdatePayload :exec
UPDATE run_token SET payload = @payload, updated_at = now() WHERE id = @id;

-- name: RunTokenOfStart :one
-- The token row that a start command names; '' when it names none.
SELECT coalesce(payload->'payload'->>'runToken', '')::text FROM command WHERE id = $1 AND kind = 'start';

-- name: RunTokenValueDrop :exec
-- Only a start that waits for its host needs the value.
UPDATE run_token SET payload = payload - 'value', updated_at = now() WHERE id = $1;

-- name: AccessLastCalls :many
-- Walk each connection/start index before looking up the RLS-visible execution.
-- OFFSET 0 keeps the ordered lookups from being reordered into scans of execution.
SELECT c.name::text AS connection,
 coalesce(l.id, '')::text AS last_id, coalesce(l.state, '')::text AS last_state, coalesce(l.problem, '')::text AS last_problem,
 coalesce(l.code, '')::text AS last_code, coalesce(l.caller, '')::text AS last_caller,
 coalesce(l.state IN ('failed', 'cancelled') AND l.code = ANY(@caller_codes::text[]), false)::boolean AS last_caller_failure,
 coalesce(h.started_ms, 0)::bigint AS health_started_at, coalesce(h.state, '')::text AS health_state, coalesce(h.problem, '')::text AS health_problem, coalesce(h.code, '')::text AS health_code,
 CASE WHEN l.state IN ('failed', 'cancelled') AND l.code = ANY(@caller_codes::text[]) THEN (
  SELECT count(*) FROM execution_spend s JOIN execution e ON e.id=s.execution_id
  CROSS JOIN LATERAL (SELECT coalesce(e.data->>'errorCode', split_part(e.problem, ':', -1)) AS code) ec
  WHERE s.connection=c.name AND s.kind='tool_run' AND e.data->'meshyV2Read' IS DISTINCT FROM 'true'::jsonb AND s.state IN ('failed', 'cancelled')
   AND s.started_at >= date_trunc('day', now(), 'UTC')
   AND s.started_at < date_trunc('day', now(), 'UTC') + interval '24 hours'
   AND (CASE WHEN ec.code = 'query-refused' AND e.data->'callFailureClasses' IS DISTINCT FROM to_jsonb(@failure_classes::bigint)
     THEN 'legacy-query-refused' ELSE ec.code END)=l.code
   AND coalesce(e.profile_id, e.system_actor, e.data->>'tokenName', e.directed_by, '')=coalesce(l.caller, '')
 ) ELSE 0 END::bigint AS rejected_today,
 coalesce(l.tool, '')::text AS last_tool, coalesce(l.started_ms, 0)::bigint AS last_started_at,
 coalesce(o.started_ms, 0)::bigint AS ok_started_at
FROM unnest(@names::text[]) AS c(name)
LEFT JOIN LATERAL (
 SELECT x.id, x.state, x.problem, x.tool, x.started_ms, x.code, x.caller FROM (
  (SELECT e.id, s.state::text AS state, e.problem, e.data->>'tool' AS tool, (e.data->>'startedAt')::bigint AS started_ms, s.started_at,
   (CASE WHEN ec.code = 'query-refused' AND e.data->'callFailureClasses' IS DISTINCT FROM to_jsonb(@failure_classes::bigint)
     THEN 'legacy-query-refused' ELSE ec.code END) AS code,
   coalesce(e.profile_id, e.system_actor, e.data->>'tokenName', e.directed_by) AS caller
   FROM execution_spend s
   JOIN LATERAL (SELECT e.* FROM execution e WHERE e.id=s.execution_id OFFSET 0) e ON true
   CROSS JOIN LATERAL (SELECT coalesce(e.data->>'errorCode', split_part(e.problem, ':', -1)) AS code) ec
   WHERE s.connection=c.name AND s.kind='tool_run' AND e.data->'meshyV2Read' IS DISTINCT FROM 'true'::jsonb
   ORDER BY s.started_at DESC,s.execution_id COLLATE "C" DESC LIMIT 1)
  UNION ALL
  (SELECT r.id,'succeeded',NULL,r.tool,(extract(epoch FROM r.started_at)*1000)::bigint,r.started_at,NULL,NULL
   FROM tool_call_receipt r WHERE r.connection=c.name
   ORDER BY r.started_at DESC,r.id COLLATE "C" DESC LIMIT 1)
 ) x ORDER BY x.started_at DESC,x.id COLLATE "C" DESC LIMIT 1
) l ON true
LEFT JOIN LATERAL (
 SELECT x.state, x.problem, x.code, x.started_ms FROM (
  (SELECT e.id, s.state::text AS state, e.problem, s.started_at, (e.data->>'startedAt')::bigint AS started_ms,
   (CASE WHEN ec.code = 'query-refused' AND e.data->'callFailureClasses' IS DISTINCT FROM to_jsonb(@failure_classes::bigint)
     THEN 'legacy-query-refused' ELSE ec.code END) AS code
   FROM execution_spend s
   JOIN LATERAL (SELECT e.* FROM execution e WHERE e.id=s.execution_id OFFSET 0) e ON true
   CROSS JOIN LATERAL (SELECT coalesce(e.data->>'errorCode', split_part(e.problem, ':', -1)) AS code) ec
   WHERE s.connection=c.name AND s.kind='tool_run' AND e.data->'meshyV2Read' IS DISTINCT FROM 'true'::jsonb
    AND coalesce(e.data->>'phase','') <> 'started'
    AND (s.state='succeeded' OR (s.state IN ('failed', 'cancelled')
     AND NOT coalesce((CASE WHEN ec.code = 'query-refused' AND e.data->'callFailureClasses' IS DISTINCT FROM to_jsonb(@failure_classes::bigint)
     THEN 'legacy-query-refused' ELSE ec.code END), '') = ANY(@non_health_codes::text[])))
   ORDER BY s.started_at DESC,s.execution_id COLLATE "C" DESC LIMIT 1)
  UNION ALL
  (SELECT r.id,'succeeded',NULL,r.started_at,(extract(epoch FROM r.started_at)*1000)::bigint,NULL
   FROM tool_call_receipt r WHERE r.connection=c.name
   ORDER BY r.started_at DESC,r.id COLLATE "C" DESC LIMIT 1)
 ) x ORDER BY x.started_at DESC,x.id COLLATE "C" DESC LIMIT 1
) h ON @split::boolean
LEFT JOIN LATERAL (
 SELECT x.started_ms FROM (
  (SELECT e.id,(e.data->>'startedAt')::bigint AS started_ms,s.started_at
   FROM execution_spend s
   JOIN LATERAL (SELECT e.* FROM execution e WHERE e.id=s.execution_id OFFSET 0) e ON true
   WHERE s.connection=c.name AND s.kind='tool_run' AND e.data->'meshyV2Read' IS DISTINCT FROM 'true'::jsonb AND s.state='succeeded'
   ORDER BY s.started_at DESC,s.execution_id COLLATE "C" DESC LIMIT 1)
  UNION ALL
  (SELECT r.id,(extract(epoch FROM r.started_at)*1000)::bigint,r.started_at
   FROM tool_call_receipt r WHERE r.connection=c.name
   ORDER BY r.started_at DESC,r.id COLLATE "C" DESC LIMIT 1)
 ) x ORDER BY x.started_at DESC,x.id COLLATE "C" DESC LIMIT 1
) o ON true;

-- name: AccessConnectionChecked :exec
-- A check's call is a tool_run, which publishes no change; this one change on the connection lets open access_status
-- reads show the check's outcome at once.
WITH published AS (
 INSERT INTO change (kind, id, op, holder) VALUES ('api-connection', @id::text, 'U', sqlc.narg(holder)::text)
 RETURNING id
)
SELECT fleet_enqueue_wake('fleet_change', '') WHERE EXISTS (SELECT 1 FROM published);

-- name: ExecutionTokenConnections :many
-- Read the live grant names without exporting the execution's bearer.
SELECT DISTINCT c.name::text
FROM run_token t
CROSS JOIN LATERAL jsonb_array_elements_text(
 COALESCE(t.payload->'connections', '[]'::jsonb) ||
 CASE WHEN t.payload ? 'bugsinkProjects' THEN '["bugsink"]'::jsonb ELSE '[]'::jsonb END
) c(name)
WHERE t.execution_id = @execution_id::text AND t.revoked_at IS NULL
 AND t.director_access_revoked_at IS NULL
ORDER BY c.name;

-- name: ExecutionTokenBugsinkProjects :many
-- Read the captured project scope when authorizing direction of an issued worker turn.
SELECT DISTINCT p.name::text
FROM run_token t
CROSS JOIN LATERAL jsonb_array_elements_text(t.payload->'bugsinkProjects') p(name)
WHERE t.execution_id = @execution_id::text AND t.revoked_at IS NULL
 AND t.director_access_revoked_at IS NULL
ORDER BY p.name;

-- name: ConnectionHealthProbe :one
-- Latest recorded probe after the success that ended the previous outage.
SELECT coalesce(e.data->>'errorCode', '')::text
FROM execution_spend s JOIN execution e ON e.id = s.execution_id
WHERE s.connection = @connection AND s.kind = 'tool_run'
 AND s.started_at >= @since::timestamptz AND e.system_actor = 'connection-health'
ORDER BY s.started_at DESC, s.execution_id COLLATE "C" DESC
LIMIT 1;

-- name: ConnectionHealthClaimProbe :execrows
-- Persist the attempt before sending it, including attempts with no gateway receipt.
UPDATE api_connection SET payload = jsonb_set(payload, '{healthProbeAfter}', to_jsonb(@after_success::bigint))
WHERE id = @id AND tombstoned_at IS NULL AND payload->>'intake' IS DISTINCT FROM 'paused'
 AND coalesce((payload->>'healthProbeAfter')::bigint, -1) < @after_success::bigint;

-- name: ConnToolLineage :one
SELECT parent_execution_id, project_id, started_at FROM execution WHERE id = @id AND kind = 'tool_run';

-- name: RunAttributeGatewayFailure :one
-- Correlate an explicit run failure with its matching failed tool call.
WITH matched AS (
 SELECT e.data->>'connection' AS connection, e.data->>'tokenRef' AS token_ref,
        e.data->>'errorClass' AS class, e.data->>'errorCode' AS code, e.id AS call_id
 FROM execution p JOIN execution e ON e.parent_execution_id = p.id
 WHERE p.id = @id::text AND p.state = 'failed'
   AND e.kind = 'tool_run' AND e.state = 'failed'
   AND (e.problem = p.problem OR p.problem = 'turn.failed: ' || (e.data->>'errorCode'))
   AND e.data->>'errorClass' IS NOT NULL AND coalesce(e.data->>'phase', '') <> 'started'
 ORDER BY e.ended_at DESC NULLS LAST, e.seq DESC LIMIT 1
)
UPDATE execution p SET data = jsonb_set(p.data, '{outcomeAttribution}',
 jsonb_strip_nulls(jsonb_build_object('connection', m.connection, 'tokenRef', m.token_ref,
    'class', m.class, 'code', m.code, 'callId', m.call_id)))
FROM matched m WHERE p.id = @id::text
RETURNING m.class::text;
