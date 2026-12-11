-- Retained only for review turns admitted with a task accounting link. No backfill.
ALTER TABLE execution ADD COLUMN review_task_id text;
-- Task-linked bot attribution is for accounting. Execution authority uses bot_id.
ALTER TABLE execution ADD COLUMN spend_bot_id text;
ALTER TABLE execution_spend ADD COLUMN review_task_id text;
CREATE INDEX execution_review_task ON execution(review_task_id) WHERE review_task_id IS NOT NULL;
