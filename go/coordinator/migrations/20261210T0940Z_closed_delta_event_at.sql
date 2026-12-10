-- Retain the event timestamp on compacted closed-delta rows so execution_status.activity.lastDeltaAt
-- does not disappear after cleanupClosedDeltas deletes closed stream chunks from event.
ALTER TABLE closed_delta_identity ADD COLUMN IF NOT EXISTS event_at timestamptz;
