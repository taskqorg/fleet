-- The departure checks before a prepared resource read (ResourcePreparedHasPendingDeparture) and the tombstone
-- reconcile look for the few deleted executions; without this they read the whole table on each project_context.
CREATE INDEX execution_tombstoned ON execution (id) WHERE tombstoned_at IS NOT NULL;
