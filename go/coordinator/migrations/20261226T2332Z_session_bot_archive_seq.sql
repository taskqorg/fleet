CREATE INDEX session_bot_archive_seq ON session(bot_id, archived_at, seq DESC)
WHERE bot_id IS NOT NULL AND tombstoned_at IS NULL;
