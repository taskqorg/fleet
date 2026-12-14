-- Bugsink issues below the events-per-day threshold (fleet-error-tracking.md, Alerts become problems): a NEW alert
-- waits here until the issue passes the threshold, is resolved, muted, gone or quiet.
CREATE TABLE bugsink_pending (
    issue text PRIMARY KEY,
    bugsink_project text NOT NULL DEFAULT '',
    alerted_at timestamptz NOT NULL DEFAULT now()
);
