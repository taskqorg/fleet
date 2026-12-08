-- Revisit installed deliveries whose abandoned publisher previously left a recovery Problem.
INSERT INTO task_wake(id,kind,source_id,task_id,project_id)
SELECT 'task:'||t.id,'task',t.id,t.id,t.project_id
FROM task t JOIN task_delivery_result d ON d.task_id=t.id
JOIN LATERAL (
 SELECT e.state,e.observation,e.problem,e.data->'report'->>'outcome' AS outcome
 FROM execution e WHERE e.task_id=t.id AND e.kind='agent_run' AND e.tombstoned_at IS NULL
 ORDER BY e.seq DESC LIMIT 1
) latest ON true
WHERE t.state IN ('waiting','in_progress') AND t.tombstoned_at IS NULL AND t.held_by IS NULL
 AND coalesce(t.completion_requirements->>'visualImpact','') IN ('','nonvisual')
 AND d.proof->>'stage'='installed' AND d.proof->>'delivered'='true'
 AND latest.state='failed' AND latest.observation='unconfirmed' AND latest.problem='unknown:abandoned'
 AND latest.outcome IS DISTINCT FROM 'failed'
 AND EXISTS (SELECT 1 FROM problem p
   WHERE p.cause='problem:task-recovery:'||t.id||':delivery' AND p.state='open')
ON CONFLICT (id) DO UPDATE SET disposition=NULL, attempts=0, last_error=NULL, next_attempt_at=now(), revision=task_wake.revision+1
WHERE task_wake.disposition IS NOT NULL;

-- Let the existing focused triggers see answers that still have an outstanding reply and bot blocker.
INSERT INTO change(kind,id,task_id,session_id,project_id,op)
SELECT 'question',a.id,a.task_id,a.session_id,a.project_id,'U'
FROM question a JOIN task t ON t.id=a.task_id
JOIN task_wake w ON w.id='reply:'||a.id AND w.disposition IS NULL
WHERE a.state='answered' AND a.tombstoned_at IS NULL AND t.tombstoned_at IS NULL
 AND t.state='waiting' AND t.wait_reason='question' AND t.held_by IS NULL
 AND EXISTS (SELECT 1 FROM question p WHERE p.task_id=a.task_id
   AND p.state='open' AND p.tombstoned_at IS NULL AND p.addressed_to LIKE 'bot:%' AND p.asked_at<=a.answered_at);
