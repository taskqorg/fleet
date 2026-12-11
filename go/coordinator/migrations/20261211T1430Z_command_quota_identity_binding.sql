-- Hash the binding for a bounded index key. The proof query still compares the full binding.
CREATE INDEX command_quota_identity_binding ON command (host_id,
 md5(CASE WHEN kind='start' THEN payload #>> '{payload,account}' ELSE payload #>> '{payload,binding}' END))
 WHERE (kind='account-inspect' AND payload #>> '{payload,mode}'='limits')
    OR (kind='start' AND payload #> '{payload,verifyQuotaIdentity}'='true'::jsonb);
