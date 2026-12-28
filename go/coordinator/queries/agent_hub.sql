-- Agent access hub (slice 1): OAuth 2.1 clients, codes, tokens, agent connections and hub call attribution.

-- name: OAuthClientInsert :exec
INSERT INTO oauth_client (client_id, client_name, redirect_uris)
VALUES (@client_id, @client_name, @redirect_uris::text[]);

-- name: OAuthClientGet :one
SELECT client_id, client_name, redirect_uris, created_at
FROM oauth_client
WHERE client_id = @client_id;

-- name: OAuthAuthCodeInsert :exec
INSERT INTO oauth_auth_code (code_sha256, client_id, person_email, redirect_uri, code_challenge, label, resource, expires_at)
VALUES (@code_sha256, @client_id, @person_email, @redirect_uri, @code_challenge, @label, @resource, @expires_at);

-- name: OAuthAuthCodeConsume :one
UPDATE oauth_auth_code
SET used_at = now()
WHERE code_sha256 = @code_sha256
  AND used_at IS NULL
  AND expires_at > now()
RETURNING code_sha256, client_id, person_email, redirect_uri, code_challenge, label, resource, expires_at, created_at;

-- name: AgentConnectionInsert :exec
INSERT INTO agent_connection (id, person_email, label, client_id, client_claim, run_token_id)
VALUES (@id, @person_email, @label, @client_id, @client_claim, @run_token_id);

-- name: AgentConnectionGet :one
SELECT id, person_email, label, client_id, client_claim, run_token_id, created_at, last_used_at, revoked_at
FROM agent_connection
WHERE id = @id;

-- name: AgentConnectionsList :many
SELECT id, person_email, label, client_id, client_claim, run_token_id, created_at, last_used_at, revoked_at
FROM agent_connection
WHERE (sqlc.narg(person_email)::text IS NULL OR person_email = sqlc.narg(person_email)::text)
  AND (@include_revoked::boolean OR revoked_at IS NULL)
ORDER BY created_at DESC;

-- name: AgentConnectionTouch :exec
UPDATE agent_connection
SET last_used_at = now()
WHERE id = @id AND revoked_at IS NULL;

-- name: AgentConnectionSetClaim :exec
UPDATE agent_connection
SET client_claim = @client_claim, last_used_at = now()
WHERE id = @id AND revoked_at IS NULL;

-- name: AgentConnectionRevoke :one
UPDATE agent_connection
SET revoked_at = coalesce(revoked_at, now())
WHERE id = @id AND revoked_at IS NULL
RETURNING id, person_email, run_token_id;

-- name: AgentConnectionsRevokePerson :many
UPDATE agent_connection
SET revoked_at = coalesce(revoked_at, now())
WHERE person_email = @person_email AND revoked_at IS NULL
RETURNING id, run_token_id;

-- name: OAuthTokenInsert :exec
INSERT INTO oauth_token (id, sha256, kind, agent_connection_id, client_id, person_email, expires_at)
VALUES (@id, @sha256, @kind, @agent_connection_id, @client_id, @person_email, @expires_at);

-- name: OAuthTokenByHash :one
SELECT t.id, t.sha256, t.kind, t.agent_connection_id, t.client_id, t.person_email, t.expires_at, t.revoked_at, t.replaced_by, t.created_at,
       c.label AS conn_label, c.client_claim AS conn_client_claim, c.run_token_id AS conn_run_token_id, c.revoked_at AS conn_revoked_at
FROM oauth_token t
JOIN agent_connection c ON c.id = t.agent_connection_id
WHERE t.sha256 = @sha256 AND t.kind = @kind;

-- name: OAuthTokenRotate :exec
UPDATE oauth_token
SET revoked_at = now(), replaced_by = @replaced_by
WHERE id = @id AND revoked_at IS NULL;

-- name: OAuthTokenReissue :execrows
-- A renewal whose answer was lost: the client presents the same refresh token again soon after its rotation, while the
-- token that replaced it was never used. Both are replaced by one new token, so a connection keeps one live refresh token
-- and a later use of either is a reuse. The rotation keeps its time, so repeats do not extend the overlap.
WITH lost AS (
  SELECT t.id, t.revoked_at, s.id AS unused
  FROM oauth_token t
  JOIN oauth_token s ON s.id = t.replaced_by
  WHERE t.id = @id AND t.revoked_at > now() - make_interval(secs => @overlap_seconds::float8)
    AND s.revoked_at IS NULL AND s.replaced_by IS NULL
)
UPDATE oauth_token o
SET revoked_at = lost.revoked_at, replaced_by = @replaced_by::text
FROM lost
WHERE o.id IN (lost.id, lost.unused);

-- name: OAuthTokensRevokeConnection :exec
UPDATE oauth_token
SET revoked_at = coalesce(revoked_at, now())
WHERE agent_connection_id = @agent_connection_id AND revoked_at IS NULL;

-- name: OAuthTokensRevokePerson :exec
UPDATE oauth_token
SET revoked_at = coalesce(revoked_at, now())
WHERE person_email = @person_email AND revoked_at IS NULL;

-- name: AgentConnectionRecentCalls :many
SELECT id, project_id, directed_by, state, started_at, ended_at, data
FROM execution
WHERE kind = 'tool_run'
  AND data ? 'agentConnectionId'
  AND (sqlc.narg(person_email)::text IS NULL OR directed_by = sqlc.narg(person_email)::text)
ORDER BY started_at DESC NULLS LAST, seq DESC
LIMIT @row_limit;

-- name: AgentConnectionToolRuns :many
-- One connection's Hub calls, newest first: hub_doctor and openFailures (docs/contracts/external-agents.md §6.2).
-- Only a tool_run carries agentConnectionId. The time bound is what row security lets an index serve.
SELECT started_at, data FROM execution
WHERE started_at >= @since::timestamptz AND data->>'agentConnectionId' = @connection_id::text AND directed_by = @person_email::text
ORDER BY started_at DESC NULLS LAST, seq DESC
LIMIT @row_limit;

-- name: AgentHubCalls :many
-- The external agents of System › Access: every Hub call since @since and, however old, each chat's newest call of a tool
-- that did not succeed and has no later success (an unresolved failure does not age out). Newest first. The old ones are
-- found through execution_data: a scan of every Hub call ever took 2.4 s on production.
SELECT started_at, data FROM (
  SELECT started_at, seq, data FROM execution
  WHERE kind = 'tool_run' AND started_at >= @since::timestamptz AND data ? 'agentConnectionId'
    AND (sqlc.narg(person_email)::text IS NULL OR directed_by = sqlc.narg(person_email)::text)
  UNION ALL
  SELECT f.started_at, f.seq, f.data FROM (
    SELECT DISTINCT ON (data->>'agentConnectionId', data->>'mcpSessionId', data->>'connection', data->>'tool') started_at, seq, data
    FROM execution
    WHERE kind = 'tool_run' AND (data @> '{"outcome":"error"}' OR data @> '{"outcome":"unknown"}') AND data ? 'agentConnectionId'
      AND started_at < @since::timestamptz
      AND (sqlc.narg(person_email)::text IS NULL OR directed_by = sqlc.narg(person_email)::text)
    ORDER BY data->>'agentConnectionId', data->>'mcpSessionId', data->>'connection', data->>'tool', started_at DESC NULLS LAST, seq DESC
  ) AS f
  WHERE NOT EXISTS (SELECT 1 FROM execution AS l WHERE l.kind = 'tool_run'
    AND l.data @> jsonb_build_object('agentConnectionId', f.data->'agentConnectionId', 'mcpSessionId', f.data->'mcpSessionId',
      'connection', f.data->'connection', 'tool', f.data->'tool', 'outcome', 'ok')
    AND (l.started_at, l.seq) > (f.started_at, f.seq))
) AS calls
ORDER BY started_at DESC NULLS LAST, seq DESC;

-- name: HubCallPayloadForMerge :one
SELECT data FROM execution WHERE id = $1 AND kind = 'tool_run' FOR UPDATE;

-- name: HubCallMerge :one
-- The hub's record of a site_call or connection_call whose gateway spool line was ingested first (one execution per call
-- id): the hub's fields (project, person, agent connection, MCP session, run, detail) replace the gateway's on the shared
-- row; the line's usage and key stay. The outcome (state, outcome, status, error) changes only for a known one: a hub
-- that lost the answer (unknown) keeps the gateway's. The row's own outcome is returned.
UPDATE execution SET
 data = CASE WHEN @outcome::jsonb->>'outcome' <> 'unknown'
  THEN (data - 'outcome' - 'status' - 'errorCode' - 'errorClass' - 'callFailureClasses') || @outcome::jsonb ELSE data END || jsonb_strip_nulls(@data::jsonb),
 state = CASE WHEN @outcome::jsonb->>'outcome' <> 'unknown' THEN @state::execution_state ELSE state END,
 problem = CASE WHEN @outcome::jsonb->>'outcome' = 'ok' THEN NULL ELSE problem END,
 project_id = coalesce(sqlc.narg('project_id')::text, project_id),
 directed_by = @directed_by::text, system_actor = NULL, parent_execution_id = sqlc.narg('parent_execution_id')::text
WHERE id = @id::text AND kind = 'tool_run' AND (data->>'tool' = 'site_call' OR data->>'hubTool' = 'connection_call')
RETURNING state::text AS state, coalesce(data->>'outcome', '')::text AS outcome, coalesce(data->>'errorCode', '')::text AS error_code, coalesce(data->>'errorClass', '')::text AS error_class;

-- name: HubCallGatewayLine :execrows
-- The gateway's spool line of a site_call or connection_call the hub recorded first, marked once so its usage and key
-- are accounted once. A known gateway outcome replaces the hub's (the hub may have lost the answer: unknown); an unknown
-- one keeps the hub's. A connection_call keeps every outcome the hub knows: a reply the hub could not hand over failed.
UPDATE execution SET
 data = CASE WHEN @outcome::jsonb->>'outcome' <> 'unknown' AND (data->>'tool' = 'site_call' OR data->>'outcome' = 'unknown')
  THEN (data - 'outcome' - 'status' - 'errorCode' - 'errorClass' - 'callFailureClasses') || @outcome::jsonb ELSE data END
  || (jsonb_strip_nulls(@line::jsonb) - CASE WHEN coalesce(project_id, '') = '' THEN 'gatewayDecision' ELSE '' END) || '{"gatewayLine": true}'::jsonb,
 state = CASE WHEN @outcome::jsonb->>'outcome' <> 'unknown' AND (data->>'tool' = 'site_call' OR data->>'outcome' = 'unknown') THEN @state::execution_state ELSE state END,
 problem = CASE WHEN @outcome::jsonb->>'outcome' = 'ok' AND (data->>'tool' = 'site_call' OR data->>'outcome' = 'unknown') THEN NULL ELSE problem END
WHERE id = @id::text AND kind = 'tool_run' AND (data->>'tool' = 'site_call' OR data->>'hubTool' = 'connection_call') AND NOT data ? 'gatewayLine';

-- name: HubSiteCallSettle :one
-- After a site_call's two records merged: the hub's detail names the merged row's final status, and the row answers the
-- person, end and state its access-table outcome (AccessGrantCallSettle) follows.
UPDATE execution SET data = CASE WHEN data->>'detail' ~ 'status: -?[0-9]+$'
  THEN jsonb_set(data, '{detail}', to_jsonb(regexp_replace(data->>'detail', 'status: -?[0-9]+$', 'status: ' || coalesce(data->>'status', '0'))))
  ELSE data END
WHERE id = @id::text AND kind = 'tool_run' AND data->>'tool' = 'site_call'
RETURNING coalesce(data->>'detail', '')::text AS detail, coalesce(directed_by, '')::text AS person, ended_at, state::text AS state;
