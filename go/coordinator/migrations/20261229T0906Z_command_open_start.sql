-- The pass over stranded commands looks for the few start commands whose process may still close, several times a minute.
-- No index served that condition, so it read every command (90,805 rows for 7 on 29 December 2026).
CREATE INDEX command_open_start ON command (execution_id) WHERE kind = 'start' AND status IN ('accepted', 'started');
