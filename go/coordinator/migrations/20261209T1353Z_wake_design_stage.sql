-- One wake for every open Fleet task with a design stage: a designer that ended without a decision card is asked for
-- its draft pictures and a waiting writer names who acts. A paused task records the pause and is woken on resume.
INSERT INTO task_wake(id,kind,source_id,task_id,project_id)
SELECT 'task:'||t.id,'task',t.id,t.id,t.project_id
FROM task t
WHERE t.project_id='fleet' AND t.tombstoned_at IS NULL
 AND t.completion_requirements->>'visualImpact' IN ('visual','unknown')
 AND t.state IN ('queued','in_progress','waiting','paused')
ON CONFLICT (id) DO UPDATE SET disposition=NULL, attempts=0, last_error=NULL, next_attempt_at=now(), revision=task_wake.revision+1
WHERE task_wake.disposition IS NOT NULL;
