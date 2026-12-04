ALTER TABLE youtrack_comment_work DROP CONSTRAINT youtrack_comment_work_kind_check;
ALTER TABLE youtrack_comment_work ADD CONSTRAINT youtrack_comment_work_kind_check
  CHECK (kind IN ('link', 'question', 'result', 'accepted'));
