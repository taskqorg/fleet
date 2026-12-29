-- Conversations put away and opened again are a kind of their own in History.
ALTER TABLE activity DROP CONSTRAINT activity_kind_check,
 ADD CONSTRAINT activity_kind_check CHECK (kind IN ('run', 'task', 'question', 'lab', 'settings', 'access', 'delivery', 'release', 'problem', 'conversation'));

-- History filtered by who acted, and by time.
CREATE INDEX activity_actor ON activity (actor, seq);
CREATE INDEX activity_at ON activity (at);
