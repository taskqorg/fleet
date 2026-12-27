CREATE INDEX event_limit_reading_unarchived_at ON event (updated_at)
 WHERE type = 'limit_reading' AND NOT delta AND archive_sha256 IS NULL;
