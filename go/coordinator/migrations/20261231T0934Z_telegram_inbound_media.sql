ALTER TABLE telegram_update
  ADD COLUMN album_leader text,
  ADD COLUMN media_route jsonb,
  ADD COLUMN media_upload text,
  ADD COLUMN voice_transcript text;

CREATE INDEX telegram_update_album_pending ON telegram_update
  (chat_id, from_id, (payload->'message'->>'media_group_id'))
  WHERE album_leader IS NULL AND outcome = '' AND payload->'message' ? 'media_group_id';
CREATE INDEX telegram_update_album_members ON telegram_update (album_leader)
  WHERE album_leader IS NOT NULL;
