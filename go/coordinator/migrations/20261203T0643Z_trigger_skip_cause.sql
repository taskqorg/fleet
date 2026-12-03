ALTER TABLE trigger_log ADD COLUMN cause text,
  ADD COLUMN state text,
  ADD COLUMN trigger_name text,
  ADD COLUMN trigger_revision integer;
