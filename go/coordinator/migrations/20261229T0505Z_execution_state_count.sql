-- execution.state has six values. The live ones are a few rows of 240,000, so a sample often holds only the three ended
-- ones. Under row level security the planner uses only the number of values of an enum column: with three it takes
-- execution_active_seq (three live states) for the whole table and reads every agent run instead (29 December 2026).
-- The next autoanalyze applies it, every few hours. No ANALYZE here: on a new, empty database it records an empty table.
ALTER TABLE execution ALTER COLUMN state SET (n_distinct = 6);
