-- Fleet tests every route that is not healthy itself (docs/designs/fleet-route-health.md): three states, no shares, no
-- recovering steps, no trial claim; the row keeps the last test, the real cause and the Problem it belongs to.
SELECT migration_save_table('route_health');
ALTER TABLE route_health DROP CONSTRAINT route_health_state_check;
ALTER TABLE route_health DROP COLUMN step, DROP COLUMN diagnosis, DROP COLUMN last_execution_id;
ALTER TABLE route_health
 ADD COLUMN detail text NOT NULL DEFAULT '',
 ADD COLUMN fault text NOT NULL DEFAULT '',
 ADD COLUMN proven_by text NOT NULL DEFAULT '' CHECK (proven_by IN ('', 'run', 'test')),
 ADD COLUMN tested_at timestamptz NULL,
 ADD COLUMN passed_at timestamptz NULL,
 ADD COLUMN held_until timestamptz NULL,
 ADD COLUMN test_execution_id text NOT NULL DEFAULT '',
 ADD COLUMN test_failures integer NOT NULL DEFAULT 0,
 ADD COLUMN unknown_tests integer NOT NULL DEFAULT 0,
 ADD COLUMN problem_cause text NOT NULL DEFAULT '';
-- A route that was not healthy is tested at once.
SELECT migration_save_changes('route_health');
UPDATE route_health SET state = 'suspect' WHERE state = 'recovering';
UPDATE route_health SET next_check_at = now() WHERE state <> 'healthy';
UPDATE route_health SET next_check_at = NULL WHERE state = 'healthy';
UPDATE route_health SET proven_by = 'run' WHERE state = 'healthy' AND last_success_at IS NOT NULL;
ALTER TABLE route_health ADD CONSTRAINT route_health_state_check CHECK (state IN ('healthy', 'suspect', 'down'));
