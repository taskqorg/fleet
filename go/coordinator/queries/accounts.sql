-- Subscriptions (accounts.go, limits.go; migration 78).

-- name: AccountNameTaken :one
SELECT EXISTS (SELECT 1 FROM managed_account WHERE name=$1);

-- name: AccountInspectionExecution :one
-- The execution of an inspection: retained ones predate host_job and may still be tool_run.
SELECT (e.data || jsonb_build_object('state', e.state, 'observation', e.observation))::jsonb AS record
 FROM execution e JOIN account_inspection i ON i.id=$1 AND e.id=i.execution_id
 WHERE e.kind IN ('host_job','tool_run') AND e.data->>'actor'='program-worker'
 AND e.data->>'accountId'=i.account_id AND e.project_id IS NOT DISTINCT FROM i.project_id;

-- name: LimitReadingsSince :many
-- Read unarchived events in the requested time range using event_limit_reading_unarchived_at, then join their runs.
-- Combine them with hourly rollups, keeping all readings from the last 72 hours and the latest per older UTC hour,
-- account and period. Return the combined history oldest first.
WITH w AS MATERIALIZED (
 SELECT d.execution_id, d.payload->'data'->'readings' AS readings, d.updated_at, d.seq FROM event d
 WHERE NOT d.delta AND d.type = 'limit_reading' AND d.updated_at >= @since::pg_catalog.timestamptz AND d.archive_sha256 IS NULL
), readings AS (
 SELECT x.account_id::text AS account_id, r.value::jsonb AS reading, w.updated_at, w.seq FROM w
 JOIN execution x ON x.id = w.execution_id CROSS JOIN LATERAL jsonb_array_elements(coalesce(w.readings,'[]'::jsonb)) r(value)
 WHERE x.account_id IS NOT NULL
  AND NOT coalesce(x.account_id = ANY(sqlc.narg(verified_accounts)::text[]), false)
 UNION ALL
 SELECT x.account_id::text AS account_id, h.reading, h.updated_at, h.event_seq AS seq
 FROM limit_reading_hour h JOIN execution x ON x.id = h.execution_id
 WHERE x.account_id IS NOT NULL AND h.updated_at >= @since::pg_catalog.timestamptz
  AND NOT coalesce(x.account_id = ANY(sqlc.narg(verified_accounts)::text[]), false)
), ranked AS (
 SELECT account_id, reading, updated_at, seq,
  row_number() OVER (PARTITION BY account_id, reading->>'period', date_trunc('hour', updated_at, 'UTC')
                     ORDER BY updated_at DESC, seq DESC) AS recency
 FROM readings
)
SELECT account_id, reading, updated_at FROM ranked
WHERE updated_at >= now() - interval '72 hours' OR recency = 1
ORDER BY updated_at, seq;

-- name: AccountLimitProbes :many
-- The outstanding, recent, or last eligible attempt for each binding host.
SELECT DISTINCT ON (c.host_id) c.host_id, c.execution_id, c.payload, c.seq,
 ((x.state IN ('preparing','running','waiting') AND c.status IN ('pending','accepted','started'))
 OR coalesce(c.updated_at >= sqlc.narg(since)::timestamptz, false))::boolean AS reuse
 FROM execution x JOIN command c ON c.execution_id=x.id
 WHERE x.account_id=ANY(@account_ids::text[]) AND x.kind IN ('host_job','tool_run')
 AND c.kind='account-inspect' AND c.payload->'payload'->>'mode'='limits'
 AND (sqlc.narg(hosts)::text[] IS NULL OR c.host_id=ANY(sqlc.narg(hosts)::text[]))
 AND (sqlc.narg(since)::timestamptz IS NOT NULL OR
      (x.state IN ('preparing','running','waiting') AND c.status IN ('pending','accepted','started')))
 ORDER BY c.host_id, reuse DESC, c.seq DESC;

-- name: AccountLimitProbesSettled :many
-- The runs of the limits probes that settled since the given time: no longer outstanding as AccountLimitProbes reads it.
SELECT x.id FROM execution x JOIN command c ON c.execution_id=x.id
 WHERE x.kind IN ('host_job','tool_run') AND c.kind='account-inspect' AND c.payload->'payload'->>'mode'='limits'
 AND (x.state NOT IN ('preparing','running','waiting') OR c.status NOT IN ('pending','accepted','started'))
 AND c.updated_at >= sqlc.arg(since)::timestamptz;

-- name: AccountLimitReadingAwaited :one
-- A reading is awaited while any limits probe of these accounts on these hosts can still bring one: it is one
-- AccountLimitProbes would reuse, and not among the probes that had settled before the readings were read.
SELECT EXISTS (SELECT 1 FROM execution x JOIN command c ON c.execution_id=x.id
 WHERE x.account_id=ANY(@account_ids::text[]) AND x.kind IN ('host_job','tool_run')
 AND c.kind='account-inspect' AND c.payload->'payload'->>'mode'='limits' AND c.host_id=ANY(@hosts::text[])
 AND NOT x.id=ANY(coalesce(sqlc.arg(answered)::text[], '{}'))
 AND ((x.state IN ('preparing','running','waiting') AND c.status IN ('pending','accepted','started'))
      OR c.updated_at >= sqlc.arg(since)::timestamptz))::boolean AS awaited;

-- name: AccountAntigravityQuotaDeferral :one
-- A host may only see the active reset of the Antigravity binding registered on that host, for the asked quota periods.
SELECT (count(a.id) > 0)::boolean AS registered,
 coalesce(max(CASE WHEN jsonb_typeof(l.payload->'resetsAt') = 'number'
        THEN least((l.payload->>'resetsAt')::numeric, 9223372036854775807) END), 0)::bigint AS resets_at
FROM managed_account a LEFT JOIN limit_reading_latest l ON l.account_id = a.id
 AND l.period = ANY(@periods::text[]) AND l.payload->>'status' = 'rejected'
WHERE a.harness = 'antigravity' AND a.tombstoned_at IS NULL
 AND a.payload->'bindings' @> jsonb_build_array(jsonb_build_object('hostId', @host_id::text, 'binding', @binding::text));

-- name: AccountLimitRefreshFailures :one
-- Read settled refresh outcomes in receipt order. Three failures are enough to open the account Problem.
SELECT count(*) FILTER (WHERE status = 'failed')::int AS failures
FROM (
 SELECT c.status FROM execution x JOIN command c ON c.execution_id = x.id
 WHERE x.account_id = @account_id AND x.kind IN ('host_job','tool_run')
   AND c.kind = 'account-inspect' AND c.payload #>> '{payload,mode}' = 'limits'
   AND c.status IN ('completed','failed')
 ORDER BY c.updated_at DESC, c.seq DESC LIMIT 3
) latest;

-- name: AccountQuotaAliases :many
SELECT a.id, p.id AS quota_account_id, a.quota_identity_fingerprint
 FROM managed_account a JOIN managed_account p ON p.id=a.quota_account_id
 WHERE a.tombstoned_at IS NULL AND p.tombstoned_at IS NULL AND p.quota_account_id IS NULL
 AND a.harness='codex' AND p.harness='codex' AND a.holder = p.holder;

-- name: AccountQuotaLinkSet :execrows
UPDATE managed_account SET quota_account_id=sqlc.narg(quota_account_id)::text,
 quota_identity_fingerprint=sqlc.narg(quota_identity_fingerprint)::text, updated_at=now()
 WHERE id = @account_id::text AND tombstoned_at IS NULL;

-- name: AccountQuotaHasAliases :one
SELECT EXISTS(SELECT 1 FROM managed_account
 WHERE quota_account_id = @account_id::text AND tombstoned_at IS NULL);

-- name: AccountBindingQuotaIdentity :one
-- Use only a native limits response for this exact account, host and binding.
-- Check the newest matching commands first so older proof history can be skipped.
WITH RECURSIVE proof_search(next_seq, is_run, started_at, data, payload, event_seq) AS (
 -- Seek one sequence before joining executions or reading events.
 SELECT (
  SELECT c.seq FROM command c
  WHERE c.host_id=sqlc.arg(host_id)::text
    AND c.quota_proof_binding_key=md5(sqlc.arg(binding)::text)
  ORDER BY c.seq DESC LIMIT 1
 ), NULL::boolean, NULL::timestamptz, NULL::jsonb, NULL::jsonb, NULL::bigint
 UNION ALL
 SELECT CASE WHEN proof.event_seq IS NULL THEN (
  SELECT c.seq FROM command c
  WHERE c.host_id=sqlc.arg(host_id)::text
    AND c.quota_proof_binding_key=md5(sqlc.arg(binding)::text)
    AND c.seq < previous.next_seq
  ORDER BY c.seq DESC LIMIT 1
 ) END, proof.is_run, proof.started_at, proof.data, proof.payload, proof.event_seq
 FROM proof_search previous
 LEFT JOIN LATERAL (
  SELECT x.kind='agent_run' AS is_run, x.started_at, x.data, e.payload, e.seq AS event_seq
  FROM command c JOIN execution x ON x.id=c.execution_id AND x.host_id=c.host_id
  CROSS JOIN LATERAL (
   SELECT e.payload, e.seq
   FROM event e
   WHERE e.execution_id=x.id AND e.type='limit_reading' AND NOT e.delta
   AND CASE WHEN x.kind='agent_run' THEN e.payload #>> '{data,source}'='execution'
        AND e.payload #>> '{data,quotaIdentityFingerprint}' ~ '^[0-9a-f]{64}$'
       ELSE e.payload #>> '{data,source}'='probe' END
   ORDER BY e.seq DESC LIMIT 1
  ) e
  WHERE c.host_id=sqlc.arg(host_id)::text AND x.account_id=sqlc.arg(account_id)::text
    AND c.quota_proof_binding_key=md5(sqlc.arg(binding)::text) AND c.seq=previous.next_seq
    AND ((c.kind='account-inspect' AND x.kind IN ('host_job','tool_run'))
      OR (c.kind='start' AND x.kind='agent_run'))
    AND CASE WHEN c.kind='start' THEN c.payload #>> '{payload,account}'
        ELSE c.payload #>> '{payload,binding}' END=sqlc.arg(binding)::text
  -- A tied command sequence takes the most recent qualifying event.
  ORDER BY e.seq DESC LIMIT 1
 ) proof ON true
 WHERE previous.next_seq IS NOT NULL
)
SELECT coalesce(CASE WHEN c.is_run THEN c.payload #>> '{data,quotaIdentityFingerprint}'
  WHEN jsonb_typeof(c.payload #> '{data,native,result,accountId}')='string'
  THEN encode(sha256(convert_to(nullif(c.payload #>> '{data,native,result,accountId}', ''), 'UTF8')), 'hex')
  END, '')::text AS fingerprint,
  (CASE WHEN c.is_run AND c.started_at IS NOT NULL
    THEN (extract(epoch FROM c.started_at)*1000)::bigint
    WHEN jsonb_typeof(c.data->'createdAt') = 'number'
    THEN (c.data->>'createdAt')::bigint ELSE 0 END)::bigint AS probe_started_at
 FROM proof_search c WHERE c.event_seq IS NOT NULL;

-- name: AccountQuotaReadingsLatest :many
-- Latest proven reading per account and period for these verified group members, keeping caller visibility.
WITH ranked AS (
 SELECT l.account_id::text AS account_id, l.host_id, l.payload::jsonb AS reading, l.updated_at, l.event_seq,
  row_number() OVER (PARTITION BY l.account_id, l.period ORDER BY l.event_seq DESC) AS recency
 FROM quota_reading_latest l
 JOIN event e ON e.id = l.event_id
 JOIN execution x ON x.id = l.execution_id
 WHERE l.account_id = ANY(@member_ids::text[])
   AND l.fingerprint = (@members::jsonb ->> l.account_id)
   AND EXISTS (
    SELECT 1 FROM command c
    WHERE c.execution_id = x.id AND c.host_id = x.host_id
      AND ((x.kind IN ('host_job','tool_run') AND c.kind='account-inspect' AND c.payload #>> '{payload,mode}'='limits')
        OR (x.kind='agent_run' AND c.kind='start' AND c.payload #> '{payload,verifyQuotaIdentity}'='true'::jsonb))
   )
)
SELECT account_id, host_id, reading, updated_at, event_seq FROM ranked
 WHERE recency=1
 ORDER BY updated_at,event_seq;

-- name: AccountQuotaReadings :many
-- Share only events with native proof for these verified group members since the given time. Keep caller visibility.
-- Start from the time-bounded proven-shape event index so history reads avoid scanning older events or all commands.
WITH candidate_events AS MATERIALIZED (
 SELECT e.id, e.execution_id, e.payload, e.updated_at, e.seq
 FROM event e
 WHERE e.type='limit_reading' AND NOT e.delta
   AND ((e.payload #>> '{data,source}'='execution' AND e.payload #>> '{data,quotaIdentityFingerprint}' IS NOT NULL)
     OR (e.payload #>> '{data,source}'='probe' AND jsonb_typeof(e.payload #> '{data,native,result,accountId}')='string'))
   AND e.updated_at >= @since::pg_catalog.timestamptz
), proven_executions AS MATERIALIZED (
 SELECT DISTINCT x.id, x.account_id, x.host_id, x.kind='agent_run' AS is_run
 FROM (SELECT DISTINCT execution_id FROM candidate_events) ce
 JOIN execution x ON x.id=ce.execution_id
 JOIN command c ON c.execution_id=x.id AND c.host_id=x.host_id
 WHERE x.account_id=ANY(@member_ids::text[])
   AND ((x.kind IN ('host_job','tool_run') AND c.kind='account-inspect' AND c.payload #>> '{payload,mode}'='limits')
     OR (x.kind='agent_run' AND c.kind='start' AND c.payload #> '{payload,verifyQuotaIdentity}'='true'::jsonb))
), proven AS MATERIALIZED (
 SELECT c.account_id, c.host_id, e.id, e.payload, e.updated_at, e.seq, e.execution_id
 FROM candidate_events e JOIN proven_executions c ON c.id=e.execution_id
 WHERE CASE WHEN c.is_run THEN e.payload #>> '{data,source}'='execution'
      AND e.payload #>> '{data,quotaIdentityFingerprint}'=(@members::jsonb->>c.account_id)
     ELSE e.payload #>> '{data,source}'='probe'
      AND jsonb_typeof(e.payload #> '{data,native,result,accountId}')='string'
      AND encode(sha256(convert_to(e.payload #>> '{data,native,result,accountId}', 'UTF8')), 'hex')=(@members::jsonb->>c.account_id)
     END
)
-- The retained event supplies identity proof for both shapes. Keep its reading
-- when there is no exact hourly counterpart, including older unrolled events.
SELECT e.account_id::text AS account_id, e.host_id, r.value::jsonb AS reading, e.updated_at, e.seq AS event_seq
FROM proven e
CROSS JOIN LATERAL jsonb_array_elements(coalesce(e.payload #> '{data,readings}','[]'::jsonb)) r(value)
WHERE NOT EXISTS (
 SELECT 1 FROM limit_reading_hour h
 WHERE h.execution_id=e.execution_id AND h.hour=date_trunc('hour', e.updated_at, 'UTC')
  AND h.period=coalesce(r.value->>'period','') AND h.event_id=e.id AND h.event_seq=e.seq
  AND h.updated_at >= @since::pg_catalog.timestamptz
)
UNION ALL
SELECT e.account_id::text AS account_id, e.host_id, h.reading, h.updated_at, h.event_seq
FROM proven e
JOIN limit_reading_hour h ON h.execution_id=e.execution_id AND h.hour=date_trunc('hour', e.updated_at, 'UTC')
 AND h.event_id=e.id AND h.event_seq=e.seq
WHERE h.updated_at >= @since::pg_catalog.timestamptz
ORDER BY updated_at,event_seq;

-- name: PublicLimitsMonthlySpend :many
SELECT account_id, date_trunc('month', started_at, 'UTC')::pg_catalog.timestamptz AS month,
 coalesce(sum(cost_value) FILTER (WHERE cost_currency='USD' AND cost_basis='subscription' AND NOT has_direct_cost AND payload IS NULL),0)::float8 AS usd,
 count(*) FILTER (WHERE cost_currency='USD' AND cost_basis='subscription' AND NOT has_direct_cost AND payload IS NULL AND cost_value IS NOT NULL)::bigint AS priced,
 coalesce(sum(tokens_input),0)::bigint AS input_tokens, count(tokens_input)::bigint AS input_count,
 coalesce(sum(tokens_output),0)::bigint AS output_tokens, count(tokens_output)::bigint AS output_count,
 bool_or(stale OR has_direct_cost OR cost_unpriced > 0 OR payload IS NOT NULL
  OR cost_currency IS DISTINCT FROM 'USD' OR cost_basis IS DISTINCT FROM 'subscription'
  OR cost_value IS NULL OR tokens_input IS NULL OR tokens_output IS NULL)::bool AS partial
FROM execution_spend
WHERE account_id=ANY(sqlc.arg(account_ids)::text[]) AND is_sub AND tombstoned_at IS NULL
 AND started_at >= sqlc.arg(since)::pg_catalog.timestamptz AND started_at < sqlc.arg(before_at)::pg_catalog.timestamptz
GROUP BY account_id, month;

-- name: AccountRows :many
-- Every subscription, in insertion order.
SELECT * FROM managed_account ORDER BY seq;

-- name: AccountHostSeen :many
-- When each host was last seen, by its observation.
SELECT id, last_seen_at FROM host_observation ORDER BY seq;

-- name: AccountHostHarnessRefused :many
-- The host and harness pairs a host that is not removed refuses (host setting harnesses.<harness>.allowed; only false
-- refuses), each host by its first record.
SELECT h.host_id::text AS host_id, w.harness::text AS harness
 FROM (SELECT DISTINCT ON (host_id) host_id, payload FROM host
   WHERE host_id=ANY(@host_ids::text[]) AND state<>'removed' ORDER BY host_id, seq) h
 CROSS JOIN unnest(@harnesses::text[]) AS w(harness)
 WHERE h.payload->'harnesses'->w.harness->'allowed' = 'false'::jsonb;

-- name: AccountRowOf :one
SELECT * FROM managed_account WHERE id=$1;

-- name: AccountPut :exec
INSERT INTO managed_account(id, name, holder, intake, harness, provider, project_id, payload)
VALUES (@id, sqlc.narg(name), sqlc.narg(holder), sqlc.narg(intake), sqlc.narg(harness), sqlc.narg(provider), sqlc.narg(project_id), @payload)
ON CONFLICT(id) DO UPDATE SET payload=excluded.payload, updated_at=now(),
 name=excluded.name, holder=excluded.holder, intake=excluded.intake, harness=excluded.harness, provider=excluded.provider, project_id=excluded.project_id;

-- name: AccountInspections :many
SELECT * FROM account_inspection
WHERE (sqlc.narg(account_id)::text IS NULL OR account_id = sqlc.narg(account_id)) ORDER BY seq;

-- name: AccountListInspections :many
-- Retain a visible inspection even when its execution is missing or hidden.
SELECT sqlc.embed(i), e.record::jsonb AS record
FROM account_inspection i
LEFT JOIN LATERAL (
 SELECT (x.data || jsonb_build_object('state', x.state, 'observation', x.observation))::jsonb AS record
 FROM execution x
 WHERE x.id=i.execution_id AND x.kind IN ('host_job','tool_run')
  AND x.data->>'actor'='program-worker' AND x.data->>'accountId'=i.account_id
  AND x.project_id IS NOT DISTINCT FROM i.project_id
 LIMIT 1 -- execution id is unique; keep the lookup scoped to the selected inspection
) e ON true
WHERE i.account_id = ANY(sqlc.arg(account_ids)::text[])
ORDER BY i.seq;

-- name: AccountPendingBindings :many
SELECT DISTINCT i.host_id, coalesce(i.payload->>'binding', '')::text AS binding
FROM account_inspection i JOIN execution e ON e.id = i.execution_id
WHERE i.account_id <> @account_id::text AND i.payload->>'binding' IS NOT NULL
  AND e.state IN ('preparing', 'waiting', 'running');

-- name: AccountInspectionPut :exec
INSERT INTO account_inspection(id, account_id, execution_id, host_id, project_id, payload)
VALUES (@id, sqlc.narg(account_id), sqlc.narg(execution_id), sqlc.narg(host_id), sqlc.narg(project_id), @payload)
ON CONFLICT(id) DO UPDATE SET payload=excluded.payload, updated_at=now(),
 account_id=excluded.account_id, execution_id=excluded.execution_id, host_id=excluded.host_id, project_id=excluded.project_id;

-- name: AccountChecks :many
SELECT * FROM account_check
WHERE account_id = @account_id::text
 AND (sqlc.narg(host_id)::text IS NULL OR host_id = sqlc.narg(host_id))
 AND (sqlc.narg(binding)::text IS NULL OR binding = sqlc.narg(binding))
ORDER BY seq;

-- name: AccountCheckPut :exec
INSERT INTO account_check(id, account_id, host_id, binding, project_id, payload)
VALUES (@id, sqlc.narg(account_id), sqlc.narg(host_id), sqlc.narg(binding), sqlc.narg(project_id), @payload)
ON CONFLICT(id) DO UPDATE SET payload=excluded.payload, updated_at=now(),
 account_id=excluded.account_id, host_id=excluded.host_id, binding=excluded.binding, project_id=excluded.project_id;

-- name: AccountCatalogues :many
SELECT * FROM account_catalogue
WHERE (sqlc.narg(host_id)::text IS NULL OR host_id = sqlc.narg(host_id))
 AND (sqlc.narg(harness)::text IS NULL OR harness = sqlc.narg(harness))
ORDER BY seq;

-- name: AccountCataloguePut :exec
INSERT INTO account_catalogue(id, host_id, harness, project_id, payload)
VALUES (@id, sqlc.narg(host_id), sqlc.narg(harness), sqlc.narg(project_id), @payload)
ON CONFLICT(id) DO UPDATE SET payload=excluded.payload, updated_at=now(),
 host_id=excluded.host_id, harness=excluded.harness, project_id=excluded.project_id;

-- name: AccountBindingRejectModel :execrows
-- J5: marks model rejected on the account's binding on a host, in one statement (no read-modify-write of the account).
UPDATE managed_account SET updated_at = now(), payload = jsonb_set(payload, '{bindings}', (
  SELECT jsonb_agg(CASE WHEN b->>'hostId' = sqlc.arg(host_id)::text
    THEN jsonb_set(b, '{rejectedModels}', CASE WHEN jsonb_typeof(b->'rejectedModels') = 'object' THEN b->'rejectedModels' ELSE '{}'::jsonb END || jsonb_build_object(sqlc.arg(model)::text, sqlc.arg(at_ms)::bigint))
    ELSE b END ORDER BY ord)
  FROM jsonb_array_elements(payload->'bindings') WITH ORDINALITY AS x(b, ord)))
WHERE id = sqlc.arg(id) AND jsonb_typeof(payload->'bindings') = 'array'
  AND EXISTS (SELECT 1 FROM jsonb_array_elements(payload->'bindings') b
    WHERE b->>'hostId' = sqlc.arg(host_id)::text AND NOT coalesce(b->'rejectedModels' ? sqlc.arg(model)::text, false));

-- name: AccountDeleteRefs :one
-- What still names a subscription: its inspections, its checks and the runs that used it (account_delete refuses then).
SELECT (SELECT count(*) FROM account_inspection i WHERE i.account_id = @id::text)::bigint AS inspections,
 (SELECT count(*) FROM account_check c WHERE c.account_id = @id::text)::bigint AS checks,
 (SELECT count(*) FROM execution e WHERE e.account_id = @id::text)::bigint AS runs;

-- name: AccountDelete :execrows
DELETE FROM managed_account WHERE id = @id::text;

-- name: AccountRowOfForUpdate :one
SELECT * FROM managed_account WHERE id=$1 FOR UPDATE;

-- name: AccountBindingAuthPut :exec
-- Replace the exact binding while holding the subscription row lock.
UPDATE managed_account SET updated_at=now(), payload=jsonb_set(payload, '{bindings}', (
 SELECT jsonb_agg(CASE WHEN b->>'hostId' = sqlc.arg(host_id)::text AND b->>'binding' = sqlc.arg(binding)::text
  THEN sqlc.arg(observation)::jsonb ELSE b END ORDER BY ord)
 FROM jsonb_array_elements(payload->'bindings') WITH ORDINALITY AS x(b, ord)))
WHERE id = sqlc.arg(id)::text;

-- name: AccountAuthCommand :one
SELECT kind, payload FROM command
WHERE execution_id = @execution_id AND host_id = @host_id
  AND (kind='start' OR (kind='account-inspect' AND payload #>> '{payload,mode}'='limits'))
ORDER BY seq DESC LIMIT 1;

-- name: AccountRowForHandout :one
-- Serialize first command delivery with a holder, intake or take-grant change.
SELECT * FROM managed_account WHERE id = @id::text AND tombstoned_at IS NULL
FOR SHARE SKIP LOCKED;

-- name: TightCleanupCheck :one
SELECT * FROM account_check WHERE id = $1;

-- name: TightCleanupBusy :one
SELECT EXISTS (
 SELECT 1 FROM execution e
 WHERE (e.account_id=ANY(@aliases::text[]) OR e.data #>> '{dispatch,account}'=ANY(@aliases::text[])
   OR e.data #>> '{dispatch,lastAccount}'=ANY(@aliases::text[]))
 AND (e.state IN ('preparing','waiting','running') OR EXISTS (
  SELECT 1 FROM command c WHERE c.execution_id=e.id AND c.status IN ('pending','accepted','started','unknown')
   AND (c.status <> 'unknown' OR NOT EXISTS (
    SELECT 1 FROM event ev WHERE ev.execution_id=e.id AND ev.type='process.closed' AND NOT ev.delta
   ))
 ))
)::bool;

-- name: TightCleanupPinnedSessions :many
SELECT id FROM session WHERE payload->>'account'=ANY(@aliases::text[]) ORDER BY id;

-- name: TightCleanupRedirect :exec
UPDATE session SET payload=jsonb_set(payload,'{account}',to_jsonb(@survivor::text))
WHERE payload->>'account'=ANY(@aliases::text[]);

-- name: TightCleanupRemoveChecks :exec
DELETE FROM account_check WHERE account_id=ANY(@aliases::text[]);

-- name: TightCleanupRemoveInspections :exec
DELETE FROM account_inspection WHERE account_id=ANY(@aliases::text[]);

-- name: TightCleanupRemoveLatest :exec
DELETE FROM limit_reading_latest WHERE account_id=ANY(@aliases::text[]);

-- name: TightCleanupCatalogue :exec
UPDATE account_catalogue SET payload=jsonb_set(payload,'{bindings}',(
 SELECT coalesce(jsonb_agg(b ORDER BY ord),'[]'::jsonb)
 FROM jsonb_array_elements(payload->'bindings') WITH ORDINALITY AS binding(b,ord)
 WHERE b->>'name' IS DISTINCT FROM @binding_name::text
))
WHERE account_catalogue.host_id = sqlc.arg(target_host)::text AND harness = 'codex'
AND jsonb_typeof(payload->'bindings') = 'array';

-- name: TightCleanupRemoveProvenLatest :exec
DELETE FROM quota_reading_latest WHERE account_id=ANY(@aliases::text[]);

-- name: AccountRetired :many
-- The hidden records of account ids that were joined into this account; read them with deleted rows shown.
SELECT id FROM managed_account WHERE quota_account_id = @account_id::text AND tombstoned_at IS NOT NULL;

-- name: AccountMonth :one
-- The subscription runs of these account ids since @since. The materialized step finishes them before the join (S2a).
WITH runs AS MATERIALIZED (
  SELECT s.execution_id, s.cost_value, s.tokens_input, s.tokens_output, s.cost_currency = 'USD' AND s.cost_basis = 'subscription' AS priced,
    s.stale OR s.payload IS NOT NULL OR s.cost_unpriced > 0 AS partial
  FROM execution_spend s
  WHERE s.account_id = ANY (@account_ids::text[]) AND s.is_sub AND s.started_at >= @since::pg_catalog.timestamptz
)
SELECT count(*)::bigint AS runs, coalesce(sum(r.cost_value) FILTER (WHERE r.priced), 0)::float8 AS subscription_usd,
  coalesce(bool_or(r.partial OR r.priced IS NOT TRUE OR r.cost_value IS NULL), false)::bool AS partial,
  coalesce(sum(r.tokens_input), 0)::bigint AS tokens_input, coalesce(sum(r.tokens_output), 0)::bigint AS tokens_output,
  coalesce(sum(t.tokens_cache_read), 0)::bigint AS tokens_cache_read, coalesce(sum(t.tokens_cache_write), 0)::bigint AS tokens_cache_write
FROM runs r LEFT JOIN execution_totals t ON t.execution_id = r.execution_id;
