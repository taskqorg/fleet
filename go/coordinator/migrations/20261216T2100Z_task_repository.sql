-- A task names the project repository its work is in (settings repos[].id). NULL is the project's primary repository.
ALTER TABLE task ADD COLUMN IF NOT EXISTS repository_id text NULL;
