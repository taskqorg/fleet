ALTER TABLE task_delivery_verification ADD COLUMN attempt integer NOT NULL DEFAULT 1 CHECK (attempt IN (1, 2));
ALTER TABLE task_delivery_verification DROP CONSTRAINT task_delivery_verification_pkey, ADD PRIMARY KEY (verification_key, attempt);

-- Existing in-flight checks keep their earlier deadline if they already have one.
UPDATE task_delivery_verification v SET deadline=p.stage_since + interval '90 minutes'
FROM task_delivery_result p, execution e
WHERE p.task_id=v.task_id AND p.verification_key=v.verification_key AND e.id=v.execution_id
 AND e.state IN ('preparing','running','waiting')
 AND p.proof->>'repo'='taskqorg/fleet' AND p.proof->>'stage'='installed' AND p.proof->>'delivered'='true'
 AND v.deadline>p.stage_since + interval '90 minutes';

-- Reconcile tasks parked by the old single-attempt policy once under the new policy.
UPDATE task_wake w SET disposition=NULL, attempts=0, last_error=NULL, next_attempt_at=now(), revision=revision+1
FROM task t WHERE w.id='task:'||t.id AND w.disposition='live check requires recovery'
 AND t.state IN ('in_progress','waiting');
