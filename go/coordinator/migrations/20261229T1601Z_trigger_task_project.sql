-- A trigger that creates a task when due (FLT-143): the project of that task. NULL: the trigger wakes its target.
ALTER TABLE trigger ADD COLUMN task_project_id text;
