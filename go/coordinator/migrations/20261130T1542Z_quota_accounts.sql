ALTER TABLE managed_account ADD COLUMN quota_account_id text REFERENCES managed_account(id) ON DELETE SET NULL;
ALTER TABLE managed_account ADD CONSTRAINT distinct_quota_account CHECK (quota_account_id IS NULL OR quota_account_id <> id);
ALTER TABLE managed_account ADD COLUMN quota_identity_fingerprint text;
