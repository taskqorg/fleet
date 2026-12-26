-- Store a fixed-width lookup key so RLS can use an ordinary column comparison.
-- The reader checks the original binding as well, since the key can collide.
ALTER TABLE command ADD COLUMN quota_proof_binding_key text GENERATED ALWAYS AS (
  CASE WHEN kind='account-inspect' AND payload #>> '{payload,mode}'='limits'
       THEN md5(payload #>> '{payload,binding}')
       WHEN kind='start' AND payload #> '{payload,verifyQuotaIdentity}'='true'::jsonb
       THEN md5(payload #>> '{payload,account}')
  END
) STORED;
CREATE INDEX command_quota_proof_binding ON command (host_id, quota_proof_binding_key, seq DESC)
 WHERE quota_proof_binding_key IS NOT NULL;
DROP INDEX command_quota_proof_host;
