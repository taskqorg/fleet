-- Watch term (fleet-system-management.md, Watching): a quiet watch closes as 'quiet-watch'; a watch that ended with
-- events marks the Problem (watch_noisy_at) until an open fix task is linked or it is escalated.
ALTER TABLE problem DROP CONSTRAINT IF EXISTS problem_close_reason_check;
ALTER TABLE problem ADD CONSTRAINT problem_close_reason_check
  CHECK (close_reason IN ('cleared', 'fixed', 'duplicate', 'tracked', 'quiet-watch'));
ALTER TABLE problem ADD COLUMN IF NOT EXISTS watch_noisy_at timestamptz;
-- The last valid Bugsink read of the issue: a quiet-watch close of a Bugsink Problem needs one after the term ended.
ALTER TABLE problem ADD COLUMN IF NOT EXISTS event_observed_at timestamptz;
-- The term starts at install for a watch that exists now (the old term was 24 hours); nothing closes at install.
UPDATE problem SET phase_at = now() WHERE state = 'open' AND phase = 'watching';

-- Bugsink issues below the events-per-day threshold (fleet-error-tracking.md, Alerts become problems): a NEW alert
-- waits here until the issue passes the threshold, is resolved, muted, gone or quiet.
CREATE TABLE bugsink_pending (
    issue text PRIMARY KEY,
    bugsink_project text NOT NULL DEFAULT '',
    alerted_at timestamptz NOT NULL DEFAULT now()
);
