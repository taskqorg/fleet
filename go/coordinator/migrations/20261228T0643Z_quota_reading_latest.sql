-- Index proven-shape limit_reading events by update time for bounded quota history reads
-- and keep the latest proven reading per account, fingerprint, period and visibility scope
-- (updated by fleet_quota_reading_latest in schema/triggers.sql) so access_status,
-- subscription_limits and dispatch read latest verified quota without scanning event history.
CREATE INDEX event_limit_reading_proof_at ON event (updated_at)
 WHERE type = 'limit_reading' AND NOT delta
   AND ((payload #>> '{data,source}' = 'execution' AND payload #>> '{data,quotaIdentityFingerprint}' IS NOT NULL)
     OR (payload #>> '{data,source}' = 'probe' AND jsonb_typeof(payload #> '{data,native,result,accountId}') = 'string'));

CREATE TABLE quota_reading_latest (
 account_id text NOT NULL,
 fingerprint text NOT NULL,
 period text NOT NULL,
 scope text NOT NULL,
 host_id text NULL,
 execution_id text NOT NULL REFERENCES execution(id) ON DELETE CASCADE,
 event_id text NOT NULL REFERENCES event(id) ON DELETE CASCADE,
 event_seq bigint NOT NULL,
 updated_at timestamptz NOT NULL,
 payload jsonb NOT NULL,
 PRIMARY KEY (account_id, fingerprint, period, scope)
);

WITH proven_events AS (
 SELECT e.id, e.execution_id, e.project_id, e.session_id, e.seq, e.updated_at, e.payload,
  x.account_id, x.host_id, x.directed_by,
  CASE WHEN x.kind = 'agent_run' THEN e.payload #>> '{data,quotaIdentityFingerprint}'
       ELSE encode(sha256(convert_to(e.payload #>> '{data,native,result,accountId}', 'UTF8')), 'hex')
  END AS fingerprint
 FROM event e
 JOIN execution x ON x.id = e.execution_id
 WHERE e.type = 'limit_reading' AND NOT e.delta AND e.tombstoned_at IS NULL AND x.tombstoned_at IS NULL
   AND ((e.payload #>> '{data,source}' = 'execution' AND e.payload #>> '{data,quotaIdentityFingerprint}' IS NOT NULL)
     OR (e.payload #>> '{data,source}' = 'probe' AND jsonb_typeof(e.payload #> '{data,native,result,accountId}') = 'string'))
   AND x.account_id IS NOT NULL
   AND EXISTS (
    SELECT 1 FROM command c
    WHERE c.execution_id = x.id AND c.host_id = x.host_id AND c.tombstoned_at IS NULL
      AND ((x.kind IN ('host_job','tool_run') AND c.kind = 'account-inspect' AND c.payload #>> '{payload,mode}' = 'limits' AND e.payload #>> '{data,source}' = 'probe')
        OR (x.kind = 'agent_run' AND c.kind = 'start' AND c.payload #> '{payload,verifyQuotaIdentity}' = 'true'::jsonb AND e.payload #>> '{data,source}' = 'execution'))
   )
)
INSERT INTO quota_reading_latest (account_id, fingerprint, period, scope, host_id, execution_id, event_id, event_seq, updated_at, payload)
SELECT DISTINCT ON (p.account_id, p.fingerprint, coalesce(r.value->>'period', ''),
  coalesce(p.project_id, CASE WHEN p.session_id IS NOT NULL THEN 'session:' || p.session_id ELSE 'dir:' || coalesce(p.directed_by, '') END))
 p.account_id, p.fingerprint, coalesce(r.value->>'period', ''),
 coalesce(p.project_id, CASE WHEN p.session_id IS NOT NULL THEN 'session:' || p.session_id ELSE 'dir:' || coalesce(p.directed_by, '') END),
 p.host_id, p.execution_id, p.id, p.seq, p.updated_at, r.value
FROM proven_events p
CROSS JOIN LATERAL jsonb_array_elements(
 CASE WHEN jsonb_typeof(p.payload #> '{data,readings}') = 'array' THEN p.payload #> '{data,readings}' ELSE '[]'::jsonb END
) WITH ORDINALITY AS r(value, ord)
WHERE p.fingerprint IS NOT NULL AND p.fingerprint <> ''
ORDER BY p.account_id, p.fingerprint, coalesce(r.value->>'period', ''),
 coalesce(p.project_id, CASE WHEN p.session_id IS NOT NULL THEN 'session:' || p.session_id ELSE 'dir:' || coalesce(p.directed_by, '') END),
 p.seq DESC, r.ord DESC
ON CONFLICT (account_id, fingerprint, period, scope) DO NOTHING;
