-- Watch term (fleet-system-management.md, Watching): a quiet watch closes as 'quiet-watch'; a watch that ended with
-- events marks the Problem (watch_noisy_at) until an open fix task is linked or it is escalated.
ALTER TABLE problem DROP CONSTRAINT IF EXISTS problem_close_reason_check;
ALTER TABLE problem ADD CONSTRAINT problem_close_reason_check
  CHECK (close_reason IN ('cleared', 'fixed', 'duplicate', 'tracked', 'quiet-watch'));
ALTER TABLE problem ADD COLUMN IF NOT EXISTS watch_noisy_at timestamptz;
ALTER TABLE problem ADD COLUMN IF NOT EXISTS watch_observed_at timestamptz;
-- The term of an existing watch starts at install: none ends, and none closes, before the term has passed.
UPDATE problem SET phase_at = now() WHERE state = 'open' AND phase = 'watching';
