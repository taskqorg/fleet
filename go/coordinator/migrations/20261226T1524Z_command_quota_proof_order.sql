-- Walk a host's quota-proof candidates newest first.
CREATE INDEX command_quota_proof_order ON command (host_id, seq DESC)
 WHERE (kind='account-inspect' AND payload #>> '{payload,mode}'='limits')
    OR (kind='start' AND payload #> '{payload,verifyQuotaIdentity}'='true'::jsonb);
DROP INDEX command_quota_proof_host;
