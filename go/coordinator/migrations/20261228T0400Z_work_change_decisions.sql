-- Snapshot observable execution and Problem transitions alongside the existing feed cursor.
ALTER TABLE change ADD COLUMN work_state text, ADD COLUMN work_observation observation;
