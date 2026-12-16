-- Scheduled start (docs/contracts/task-lifecycle.md): not_before is the time before which Fleet does not start, retry
-- or raise a stall for the task. NULL is no schedule.
ALTER TABLE task ADD COLUMN IF NOT EXISTS not_before timestamptz NULL;
