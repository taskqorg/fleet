ALTER TABLE task_wake DROP CONSTRAINT task_wake_kind_check;
ALTER TABLE task_wake ADD CONSTRAINT task_wake_kind_check
 CHECK (kind IN ('task','reply','blocker','problem','problem-task'));
