-- The recovery of a task has no fixed number of turns, and its deadline stands still while the task waits
-- (task_recovery_deadline). Waits before clock_at are in the deadline already.
ALTER TABLE task_recovery DROP CONSTRAINT task_recovery_turns_check, ADD CONSTRAINT task_recovery_turns_check CHECK (turns >= 0),
  ADD COLUMN clock_at timestamptz NOT NULL DEFAULT now();
