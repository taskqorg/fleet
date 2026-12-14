-- Watch term (fleet-system-management.md, Watching): a quiet watch closes as 'quiet-watch'; a watch that ended with
-- events marks the Problem (watch_noisy_at) until an open fix task is linked or it is escalated; seen_read_at is the
-- time a Bugsink pass last read the issue of a watching Problem, so a stale read never proves quietness.
ALTER TABLE problem DROP CONSTRAINT IF EXISTS problem_close_reason_check;
ALTER TABLE problem ADD CONSTRAINT problem_close_reason_check
  CHECK (close_reason IN ('cleared', 'fixed', 'duplicate', 'tracked', 'quiet-watch'));
ALTER TABLE problem ADD COLUMN IF NOT EXISTS watch_noisy_at timestamptz;
ALTER TABLE problem ADD COLUMN IF NOT EXISTS seen_read_at timestamptz;
-- The term of every existing watch starts at install, so none ends (and none closes) at install.
UPDATE problem SET phase_at = now() WHERE state = 'open' AND phase = 'watching';
