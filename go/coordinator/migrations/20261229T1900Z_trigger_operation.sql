-- A Schedule entry is a time plus one call of a Fleet operation with its input (FLT-143, decided 29 December 2026).
-- op '' is the older form: the entry wakes its bot or conversation. An entry with an op has no target and stands in a
-- project. The entries of the task column of 29 December become calls of task_create. The column itself stays for now:
-- the releases before this one read it, and a rollback runs them on this database; a later release drops it.
SELECT migration_save_changes('trigger');
ALTER TABLE trigger ADD COLUMN op text NOT NULL DEFAULT '', ADD COLUMN op_input jsonb;
ALTER TABLE trigger DROP CONSTRAINT trigger_check;
UPDATE trigger SET op = 'task_create', project_id = task_project_id, bot_id = NULL, session_id = NULL,
  op_input = jsonb_build_object('projectId', task_project_id, 'title', name, 'expectedOutcome', text, 'completionRequirements', '{"visualImpact":"unknown"}'::jsonb)
WHERE task_project_id IS NOT NULL;
ALTER TABLE trigger ADD CONSTRAINT trigger_target_check CHECK (
  CASE WHEN op = '' THEN (session_id IS NULL) <> (bot_id IS NULL) ELSE session_id IS NULL AND bot_id IS NULL AND project_id IS NOT NULL END);
