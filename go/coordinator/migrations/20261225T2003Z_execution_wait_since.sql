-- The task chain (docs/designs/fleet-telemetry.md §1, Task chain): the start of a run's current wait, kept by
-- fleet_execution_wait. NULL on a wait that began before this column, which is not recorded.
ALTER TABLE execution ADD COLUMN wait_since timestamptz NULL;
