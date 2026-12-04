-- Resume open legacy recovery Problems. A work stall or linked question already has its own continuation.
UPDATE problem SET phase = CASE WHEN question_id IS NULL THEN 'working' ELSE 'escalated' END,
 phase_at = now(), quiet_wakes = 0,
 wake_reason = CASE WHEN stall_stage IS NULL AND question_id IS NULL THEN coalesce(wake_reason, 'changed') ELSE wake_reason END
WHERE source = 'task-recovery' AND state = 'open' AND phase = 'watching';

ALTER TABLE problem ADD CONSTRAINT problem_task_recovery_no_watching
 CHECK (source <> 'task-recovery' OR state <> 'open' OR phase <> 'watching');
