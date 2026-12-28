-- Subscriptions over the change feed (signals.go): the cause and owner observed with each work transition, and each
-- reader's processed position (docs/designs/fleet-telemetry.md#subscriptions-and-replay).
ALTER TABLE change ADD COLUMN work_snapshot jsonb;
CREATE TABLE signal_position (
  person text NOT NULL REFERENCES person(email) ON DELETE CASCADE,
  subscription text NOT NULL,
  xid text NOT NULL,
  seq bigint NOT NULL,
  seen_at timestamptz NOT NULL,
  PRIMARY KEY (person, subscription)
);
