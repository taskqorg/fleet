-- What a run was given and left behind stays with the Problem and its bot (problem_outcome.go; owner decision 2026-12-23).
-- given_to: the run that has the Problem now. empty_run_by: the bot whose run looked at it and left no outcome.
ALTER TABLE problem ADD COLUMN given_to text, ADD COLUMN empty_run_by text;
-- failed_wakes: runs in a row that were given Problems and failed for a reason outside them.
ALTER TABLE bot ADD COLUMN failed_wakes integer NOT NULL DEFAULT 0,
 ADD COLUMN wakes_failing boolean NOT NULL GENERATED ALWAYS AS (failed_wakes >= 3) STORED;
ALTER TABLE problem DROP CONSTRAINT IF EXISTS problem_close_reason_check;
ALTER TABLE problem ADD CONSTRAINT problem_close_reason_check
 CHECK (close_reason IN ('cleared', 'fixed', 'duplicate', 'tracked', 'quiet-watch', 'nothing-to-do'));
