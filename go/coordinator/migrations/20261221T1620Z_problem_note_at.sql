-- T-FLT-1222: the owner deadline holds an answered card until the Problem has new evidence after the answer. A note
-- change moves no phase clock outside `stuck`, so it carries its own time. NULL: the note never changed since this column.
ALTER TABLE problem ADD COLUMN note_at timestamptz;
