CREATE TABLE IF NOT EXISTS delivery_site_observation (
  first_seen timestamptz PRIMARY KEY,
  last_seen timestamptz NOT NULL,
  covered_from timestamptz,
  coordinator_version text NOT NULL,
  ui_version text NOT NULL,
  project_id text NOT NULL,
  tombstoned_at timestamptz,
  CHECK (first_seen <= last_seen),
  CHECK (covered_from <= first_seen)
);

-- T-FLT-86: the old collector stopped storing version sightings when workflow_runs_day was removed.
-- NULL covered_from marks the lost interval. It starts at grant removal and ends at the
-- first sighting retained by the process that saved its observations once reads recovered.
-- Existing exact observations are still usable.
INSERT INTO delivery_site_observation(first_seen, last_seen, coordinator_version, ui_version, project_id)
VALUES ('2026-11-25T17:58:04Z', '2026-11-26T03:59:44Z', '', '', 'fleet')
ON CONFLICT (first_seen) DO NOTHING;
