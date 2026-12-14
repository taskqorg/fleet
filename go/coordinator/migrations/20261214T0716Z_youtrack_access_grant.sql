ALTER TABLE access_grant ALTER COLUMN server_id DROP NOT NULL;
ALTER TABLE access_grant DROP CONSTRAINT access_grant_kind_check;
ALTER TABLE access_grant DROP CONSTRAINT access_grant_level_check;
ALTER TABLE access_grant ADD CONSTRAINT access_grant_kind_check CHECK (kind IN ('mysql', 'postgres', 'files', 'youtrack'));
ALTER TABLE access_grant ADD CONSTRAINT access_grant_level_check CHECK (level IN ('read', 'write') OR (kind = 'youtrack' AND level = 'comment'));
ALTER TABLE access_grant ADD CONSTRAINT access_grant_server_check CHECK ((kind = 'youtrack') = (server_id IS NULL));
