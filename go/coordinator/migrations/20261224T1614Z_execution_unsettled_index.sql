-- DispDesignPreviewBlocked (queries/dispatch.sql) asks about the few runs that are live or unconfirmed, many times a
-- minute, and read every execution to find them. The predicate is the query's own.
CREATE INDEX execution_unsettled ON execution (id)
 WHERE (state IN ('preparing', 'running', 'waiting') OR observation = 'unconfirmed') AND tombstoned_at IS NULL;
