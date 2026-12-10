-- Reconcile any soft-deleted (tombstoned) executions that still have a retained resource_contribution
-- so the resource processor removes them and prepared project_context reads can resume.
SELECT resource_enqueue_source(rc.execution_id, rc.project_id, rc.project_id)
FROM resource_contribution rc
JOIN execution e ON e.id = rc.execution_id
WHERE rc.project_id IS NOT NULL AND e.tombstoned_at IS NOT NULL;
