ALTER TABLE artifact DROP CONSTRAINT artifact_role_check;
ALTER TABLE artifact ADD CONSTRAINT artifact_role_check CHECK (role IN (
 'original', 'thumbnail', 'poster', 'example', 'example-file', 'attachment', 'diagnostic', 'blocked-diagnostic'));
