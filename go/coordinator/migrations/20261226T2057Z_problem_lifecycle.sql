ALTER TABLE problem ADD COLUMN lifecycle text NOT NULL DEFAULT 'incident',
 ADD COLUMN target_kind text NOT NULL DEFAULT 'signal',
 ADD COLUMN target_id text NOT NULL DEFAULT '',
 ADD COLUMN defect_class text NOT NULL DEFAULT '',
 ADD COLUMN disposition_until timestamptz;
ALTER TABLE problem ADD CONSTRAINT problem_lifecycle_check
 CHECK (lifecycle IN ('condition', 'incident', 'workflow_blocker'));
ALTER TABLE problem DROP CONSTRAINT problem_close_reason_check;
ALTER TABLE problem ADD CONSTRAINT problem_close_reason_check
 CHECK (close_reason IN ('cleared', 'fixed', 'duplicate', 'tracked', 'quiet-watch', 'nothing-to-do', 'suppressed'));
UPDATE problem SET
 lifecycle = CASE
  WHEN source = 'task-recovery' AND data->>'reason' LIKE 'Fleet recorded a failure%retained installation%' THEN 'incident'
  WHEN source IN ('task-recovery', 'work-stall', 'delivery-verification-gap', 'publishing-blocker') THEN 'workflow_blocker'
  WHEN source IN ('', 'rules', 'digest-rules', 'route-health', 'grants', 'delivery', 'pins', 'paid-check', 'price-refresh',
   'reconcile', 'readiness', 'executor-attempt-observation', 'trigger-monitor', 'login-coverage', 'bot-failures', 'postgres-backup', 'release-runs', 'vulnerability-check', 'design-pin-drift') THEN 'condition'
  ELSE 'incident' END,
 target_kind = CASE
  WHEN source = 'publishing-blocker' AND data #>> '{delivery,reason}' = 'project-forge-permission-denied' THEN 'repository'
  WHEN source = 'publishing-blocker' AND nullif(data->'delivery'->>'taskId', '') IS NOT NULL THEN 'task'
  WHEN source IN ('task-recovery', 'delivery-verification-gap') AND nullif(data->>'taskId', '') IS NOT NULL THEN 'task'
  WHEN source = 'task-recovery' AND nullif(data->>'sessionId', '') IS NOT NULL THEN 'session'
  WHEN source = '' AND cause ~ '^route:[^:]+:down$' THEN 'host'
  WHEN source = 'route-health' AND nullif(data->>'hostId', '') IS NOT NULL THEN 'host'
  WHEN starts_with(cause, 'problem:bugsink:') THEN 'bugsink_issue'
  ELSE 'signal' END,
 target_id = CASE
  WHEN source = 'publishing-blocker' AND data #>> '{delivery,reason}' = 'project-forge-permission-denied' THEN cause
  WHEN source = 'publishing-blocker' THEN coalesce(nullif(data->'delivery'->>'taskId', ''), cause)
  WHEN source IN ('task-recovery', 'delivery-verification-gap') THEN coalesce(nullif(data->>'taskId', ''), nullif(data->>'sessionId', ''), cause)
  WHEN source = '' AND cause ~ '^route:[^:]+:down$' THEN split_part(cause, ':', 2)
  WHEN source = 'route-health' THEN coalesce(nullif(data->>'hostId', ''), cause)
  WHEN starts_with(cause, 'problem:bugsink:') THEN coalesce(nullif(data->>'issueId', ''), substr(cause, length('problem:bugsink:') + 1))
  ELSE cause END,
 defect_class = CASE
  WHEN source = '' AND cause ~ '^route:[^:]+:down$' THEN 'route-down'
  WHEN source = 'delivery-verification-gap' OR
   (source = 'task-recovery' AND cause IN ('problem:task-recovery:' || (data->>'taskId') || ':delivery',
    'problem:task-recovery:' || (data->>'taskId') || ':delivery_proof')) THEN 'delivery-verification'
  WHEN source = 'task-recovery' AND nullif(data->>'taskId', '') IS NOT NULL THEN split_part(cause, ':', 4)
  ELSE cause END
WHERE target_id = '';
CREATE INDEX problem_open_workflow_target ON problem (target_kind, target_id, defect_class)
 WHERE lifecycle = 'workflow_blocker' AND state = 'open';
