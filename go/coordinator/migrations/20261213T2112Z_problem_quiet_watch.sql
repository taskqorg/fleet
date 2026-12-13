-- Watch term (fleet-system-management.md, Watching): a quiet watch closes as 'quiet-watch'; a watch that ended with
-- events marks the Problem (watch_noisy_at) until an open fix task is linked or it is escalated.
ALTER TABLE problem DROP CONSTRAINT IF EXISTS problem_close_reason_check;
ALTER TABLE problem ADD CONSTRAINT problem_close_reason_check
  CHECK (close_reason IN ('cleared', 'fixed', 'duplicate', 'tracked', 'quiet-watch'));
ALTER TABLE problem ADD COLUMN IF NOT EXISTS watch_noisy_at timestamptz;

-- Bugsink issues below the events-per-day threshold (fleet-error-tracking.md, Alerts become problems): a NEW alert
-- waits here until the issue passes the threshold, is resolved, muted, gone or quiet.
CREATE TABLE bugsink_pending (
    issue text PRIMARY KEY,
    bugsink_project text NOT NULL DEFAULT '',
    alerted_at timestamptz NOT NULL DEFAULT now()
);
