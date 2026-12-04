CREATE TABLE design_verifier_state (
 field text PRIMARY KEY CHECK (field IN ('provider-ready', 'provider-unknown', 'pull_request', 'merge_group')),
 observed_at timestamptz NOT NULL,
 value jsonb NOT NULL
);

-- Carry forward readiness and the last verdicts across the upgrade.
INSERT INTO design_verifier_state (field, observed_at, value)
SELECT DISTINCT ON (field) field, at, value
FROM audit_log
WHERE project_id = 'fleet' AND target = 'design-verifier:taskqorg/fleet' AND actor = 'fleet-design-verifier'
  AND field IN ('provider-ready', 'provider-unknown', 'pull_request', 'merge_group') AND value IS NOT NULL
ORDER BY field, seq DESC;

-- Keep the first observation and each provider transition. Token renewal alone is a heartbeat.
WITH provider_activity AS (
 SELECT seq, jsonb_build_array(detail->>'field', detail->'value'->>'state', detail->'value'->>'revision',
                               detail->'value'->>'keyFingerprint') AS edge
 FROM activity
 WHERE project_id = 'fleet' AND kind = 'settings' AND subject = 'design-verifier:taskqorg/fleet'
   AND actor = 'fleet-design-verifier' AND detail->>'field' IN ('provider-ready', 'provider-unknown')
), edges AS (
 SELECT seq, edge, lag(edge) OVER (ORDER BY seq) AS previous FROM provider_activity
)
DELETE FROM activity a USING edges e
WHERE a.seq = e.seq AND e.edge = e.previous;
