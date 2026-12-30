-- Validate under the same lock the DROP requires, before a concurrent write can change the result.
LOCK TABLE trigger IN ACCESS EXCLUSIVE MODE;
ALTER TABLE trigger ADD CONSTRAINT trigger_task_project_matches_canonical CHECK (
  task_project_id IS NULL
  OR (op IS NOT DISTINCT FROM 'task_create'
    AND project_id IS NOT DISTINCT FROM task_project_id
    AND op_input->'projectId' IS NOT DISTINCT FROM to_jsonb(task_project_id))
);

SELECT migration_save_table('trigger');
ALTER TABLE trigger DROP COLUMN task_project_id;
