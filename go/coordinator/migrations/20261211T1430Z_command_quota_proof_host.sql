-- Restrict the binding proof lookup to commands that can carry native limits proof.
CREATE INDEX command_quota_proof_host ON command (host_id)
 WHERE (kind='account-inspect' AND payload #>> '{payload,mode}'='limits')
    OR (kind='start' AND payload #> '{payload,verifyQuotaIdentity}'='true'::jsonb);
