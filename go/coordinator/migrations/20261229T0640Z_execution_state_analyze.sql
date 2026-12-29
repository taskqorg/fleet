-- 20261229T0505Z_execution_state_count told the planner that execution.state has six values, but PostgreSQL applies
-- n_distinct only at the next ANALYZE. An automatic one waits for changes to a tenth of the table (26,000 rows, about six
-- hours), and until then the planner still counts three. One column: the automatic ANALYZE of the table stays due.
ANALYZE execution (state);
-- On a new database the table is empty. Without its size on record the planner estimates from the file, not from nothing.
SELECT pg_clear_relation_stats('public', 'execution') WHERE NOT EXISTS (SELECT 1 FROM execution);
