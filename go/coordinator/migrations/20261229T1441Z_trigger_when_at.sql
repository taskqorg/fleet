-- A trigger with one time (when_kind 'at', FLT-143): the time stands in next_at. No data changes.
ALTER TABLE trigger DROP CONSTRAINT trigger_when_kind_check;
ALTER TABLE trigger ADD CONSTRAINT trigger_when_kind_check CHECK (when_kind IN ('every', 'daily', 'manual', 'at'));
