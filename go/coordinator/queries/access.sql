-- Project resource access (docs/designs/fleet-project-access.md): servers, grants and the provisioner's work.

-- name: AccessServerGet :one
SELECT id, address, via, host_key, enrolled_at, payload FROM access_server WHERE id = $1 AND deleted_at IS NULL;

-- name: AccessServerList :many
SELECT id, address, via, host_key, enrolled_at, payload FROM access_server WHERE deleted_at IS NULL ORDER BY id;

-- name: AccessServerInsert :exec
INSERT INTO access_server (id, address, via, host_key) VALUES (@id, @address, @via, @host_key);

-- name: AccessServerMove :exec
-- A moved server is not enrolled and has no check: the payload is replaced.
UPDATE access_server SET address = @address, via = @via, host_key = @host_key, enrolled_at = NULL, payload = @payload,
 updated_at = clock_timestamp() WHERE id = @id;

-- name: AccessMoveCard :many
-- The open card asking to move a server.
SELECT id, data FROM question WHERE state = 'open' AND data @> jsonb_build_object('serverMove', jsonb_build_object('server', @server::text));

-- name: AccessServerChecked :exec
-- Keep the last observed version for legacy bootstrap eligibility when the latest check has no version.
UPDATE access_server SET payload = jsonb_set(payload, '{checked}', @checked::jsonb)
 || jsonb_strip_nulls(jsonb_build_object('lastObservedVersion',
      coalesce(nullif(@observed_version::text, ''), payload #>> '{checked,version}', payload ->> 'lastObservedVersion'))),
 enrolled_at = CASE WHEN @ok::boolean THEN coalesce(enrolled_at, clock_timestamp()) ELSE enrolled_at END,
 updated_at = clock_timestamp()
WHERE id = @id;

-- name: AccessGrantInsert :exec
INSERT INTO access_grant (id, project_id, server_id, kind, level, state, request_id, asked_by, question_id, payload, expires_at)
VALUES (@id, @project_id, NULLIF(@server_id::text, ''), @kind, @level, 'asked', @request_id, @asked_by, @question_id, @payload, sqlc.narg(expires_at));

-- name: AccessGrantByRequest :one
SELECT id, project_id, coalesce(server_id, '')::text AS server_id, kind, level, state, request_id, asked_by, question_id, credential, expires_at, payload, created_at, updated_at
FROM access_grant WHERE project_id = @project_id AND request_id = @request_id AND deleted_at IS NULL;

-- name: AccessGrantGet :one
SELECT id, project_id, coalesce(server_id, '')::text AS server_id, kind, level, state, request_id, asked_by, question_id, credential, expires_at, payload, created_at, updated_at
FROM access_grant WHERE id = $1 AND deleted_at IS NULL;

-- name: AccessGrantsByQuestion :many
-- The lines of one approval card.
SELECT id FROM access_grant WHERE question_id = $1 AND deleted_at IS NULL ORDER BY created_at, id;

-- name: AccessGrantOfSite :one
-- The live grant of a project's declared browser target (payload.siteKey: the approved settings); at most one is ready.
SELECT id, (payload->>'siteKey')::text AS site_key FROM access_grant
WHERE project_id = @project_id AND kind = 'site' AND state = 'ready' AND deleted_at IS NULL
 AND payload ? 'siteKey' AND payload->'scope'->>'target' = @target::text
ORDER BY created_at DESC LIMIT 1;

-- name: AccessGrantList :many
-- Grants visible to the caller (row-level security), of one project or of all.
SELECT id, project_id, coalesce(server_id, '')::text AS server_id, kind, level, state, request_id, asked_by, question_id, credential, expires_at, payload, created_at, updated_at
FROM access_grant WHERE deleted_at IS NULL AND (@project_id::text = '' OR project_id = @project_id::text)
ORDER BY project_id, created_at;

-- name: AccessGrantLiveForUser :many
-- The other live grants of one project on one server: they share the OS user, so a revoke keeps it while any is live.
-- A server grant uses the gateway's own login instead.
SELECT id, kind, level, payload FROM access_grant
WHERE project_id = @project_id AND server_id = @server_id AND id <> @id AND deleted_at IS NULL AND kind <> 'server'
 AND state IN ('provisioning', 'ready', 'failed');

-- name: AccessGrantLockState :one
SELECT state, project_id, kind, question_id FROM access_grant WHERE id = $1 FOR UPDATE;

-- name: AccessGrantPendingForExecution :one
SELECT EXISTS (
 SELECT 1 FROM access_grant g JOIN question q ON q.id = g.question_id
 WHERE q.execution_id = sqlc.arg(execution_id)::text AND g.project_id = sqlc.arg(project_id)::text
 AND g.deleted_at IS NULL AND g.state IN ('asked', 'provisioning')
)::boolean;

-- name: AccessGrantMove :exec
UPDATE access_grant SET state = @state, updated_at = clock_timestamp() WHERE id = @id;

-- name: AccessGrantSetQuestion :exec
UPDATE access_grant SET question_id = @question_id, payload = @payload, updated_at = clock_timestamp() WHERE id = @id;

-- name: AccessGrantSetCredential :exec
UPDATE access_grant SET credential = @credential, updated_at = clock_timestamp() WHERE id = @id;

-- name: AccessGrantNote :exec
-- One field of payload: the last probe or the last error.
UPDATE access_grant SET payload = jsonb_set(payload, ARRAY[@field::text], @value::jsonb), updated_at = clock_timestamp() WHERE id = @id;

-- name: AccessWorkPut :exec
-- Queue an operation for a grant; a newer operation replaces a pending one (kitSchedule makes it due at once). A probe
-- only reads, so it never takes the place of one.
INSERT INTO access_work (grant_id, op) VALUES (@grant_id, @op)
ON CONFLICT (grant_id) DO UPDATE SET op = excluded.op WHERE excluded.op <> 'probe';

-- name: AccessWorkDue :many
SELECT grant_id, op, attempts FROM access_work WHERE next_attempt_at <= @now ORDER BY next_attempt_at LIMIT @lim;

-- name: AccessWorkGet :one
SELECT grant_id, op, attempts FROM access_work WHERE grant_id = $1;

-- name: AccessWorkDelete :exec
DELETE FROM access_work WHERE grant_id = @grant_id AND op = @op;

-- name: AccessGrantByConnection :one
-- The ready grant a project access connection serves (payload.connection names it).
SELECT id, project_id, coalesce(server_id, '')::text AS server_id, kind, level, state, request_id, asked_by, question_id, credential, expires_at, payload, created_at, updated_at
FROM access_grant WHERE payload->>'connection' = @connection::text AND state = 'ready' AND deleted_at IS NULL
ORDER BY updated_at DESC, created_at, id LIMIT 1;

-- name: AccessGrantOfConnection :one
-- The grant a project access connection names, the ready one first, else its latest (an input by reference names one).
SELECT id, project_id, kind, state FROM access_grant WHERE payload->>'connection' = @connection::text AND deleted_at IS NULL
ORDER BY (state = 'ready') DESC, updated_at DESC LIMIT 1;

-- name: AccessGrantsNamingConnection :many
-- Put the current ready route first using the AccessGrantByConnection order, ahead of other live reservations.
SELECT id, state FROM access_grant WHERE payload->>'connection' = @connection::text AND deleted_at IS NULL
 AND state IN ('provisioning', 'ready', 'failed', 'revoking')
ORDER BY (state = 'ready') DESC, CASE WHEN state = 'ready' THEN updated_at END DESC NULLS LAST, created_at, id;

-- name: AccessGrantsForConnectionRepair :many
-- Ready grants of the kinds that own a connection (not youtrack or site) need it open. Other live holders may need their duplicate reservations cleared.
SELECT id, project_id, coalesce(server_id, '')::text AS server_id, kind, level, state, request_id, asked_by, question_id, credential, expires_at, payload, created_at, updated_at
FROM access_grant WHERE deleted_at IS NULL
 AND kind IN ('mysql', 'postgres', 'files', 'server') AND (state = 'ready' OR (state IN ('provisioning', 'failed', 'revoking') AND coalesce(payload->>'connection', '') <> ''))
ORDER BY (state = 'ready') DESC, created_at, id;

-- name: AccessGrantCallTouch :exec
-- A person's last outside-agent call on a grant (the access table's last call).
INSERT INTO access_grant_call (grant_id, person, project_id, at, outcome, call_id)
VALUES (@grant_id, @person, @project_id, @at, @outcome, @call_id)
ON CONFLICT (grant_id, person) DO UPDATE SET at = excluded.at, outcome = excluded.outcome, call_id = excluded.call_id
WHERE access_grant_call.at <= excluded.at;

-- name: AccessGrantCalls :many
SELECT grant_id, person, at, outcome FROM access_grant_call WHERE (@project_id::text = '' OR project_id = @project_id::text);

-- name: AccessGrantCallSettle :exec
-- The final outcome of the call call_id when it is still the last call; any other call keeps its own.
UPDATE access_grant_call SET outcome = @outcome WHERE grant_id = @grant_id AND person = @person AND call_id = @call_id AND call_id <> '';
