-- home_view (TaskExecutionsPage with home_since) shows the runs that need a look only from the last 24 hours and read
-- every run with a problem to find them (P-4921). Plain columns, not an expression over them: under row security
-- PostgreSQL takes no COALESCE as an index condition. The predicate is the query's own.
CREATE INDEX execution_problem_seen ON execution (last_seen_at, started_at)
 WHERE problem IS NOT NULL AND problem NOT IN ('unknown:abandoned', 'cancelled') AND kind <> 'tool_run';
