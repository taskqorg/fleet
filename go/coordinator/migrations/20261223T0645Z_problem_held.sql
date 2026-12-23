-- Owner decision 2026-12-23: a Problem has one holder at a time. held_at is set while the coordinator holds it instead of its
-- bot: the bot handed it up (held_need says what is needed) or a person or an outside agent took it from the waiting list.
ALTER TABLE problem ADD COLUMN held_by text, ADD COLUMN held_at timestamptz, ADD COLUMN held_need text;
