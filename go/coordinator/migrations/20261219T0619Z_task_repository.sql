-- For tasks with an explicit selection, store the project repository ID. NULL uses the project default.
ALTER TABLE task ADD COLUMN IF NOT EXISTS repository_id text NULL;
