-- Waiting NEW Bugsink alerts (docs/designs/fleet-error-tracking.md §5): a NEW alert waits here until its issue has
-- at least 5 events in a day. Read errors, outages and missing fields keep the row waiting without dropping or opening it.
CREATE TABLE IF NOT EXISTS bugsink_waiting_alert (
  issue_id        text PRIMARY KEY,
  bugsink_project text NOT NULL DEFAULT '',
  project_id      text,
  first_alert_at  timestamptz NOT NULL DEFAULT now(),
  last_alert_at   timestamptz NOT NULL DEFAULT now(),
  last_checked_at timestamptz,
  last_error      text
);
