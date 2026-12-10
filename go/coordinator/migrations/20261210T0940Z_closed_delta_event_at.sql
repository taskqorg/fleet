-- Retain timestamps and action name on compacted closed-delta rows so execution_status.activity
-- (lastDeltaAt, lastAgentActivityAt, lastAction) and stall clocks (updated_at) stay consistent after cleanupClosedDeltas.
ALTER TABLE closed_delta_identity
  ADD COLUMN IF NOT EXISTS event_at timestamptz,
  ADD COLUMN IF NOT EXISTS updated_at timestamptz,
  ADD COLUMN IF NOT EXISTS action_name text;
