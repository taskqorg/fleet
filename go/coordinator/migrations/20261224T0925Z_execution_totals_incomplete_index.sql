-- A session's or project's cost (ListSpendCached, queries/list_spend.sql) asks which of its executions have an
-- incomplete history. Without an index that was one execution_totals lookup per execution (25k for one conversation);
-- the index holds only the few incomplete rows.
CREATE INDEX execution_totals_incomplete ON execution_totals (execution_id) WHERE history_incomplete > 0;
