-- Problems have a kind of their own in History, so a reader can show only them or leave them out.
ALTER TABLE activity DROP CONSTRAINT activity_kind_check,
 ADD CONSTRAINT activity_kind_check CHECK (kind IN ('run', 'task', 'question', 'lab', 'settings', 'access', 'delivery', 'release', 'problem'));

-- History filtered by one kind: a rare kind read the whole table.
CREATE INDEX activity_kind ON activity (kind, seq);
