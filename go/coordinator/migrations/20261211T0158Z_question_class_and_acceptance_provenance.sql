-- Owner decision 2026-12-09 (T-FLT-756):
-- 1. Declared question class on every question row (owner_action, owner_decision, information).
-- 2. Acceptance is a task state (delivered_state), not an open question.
-- 3. Every acceptance records who answered and what was checked (acceptance_evidence).

ALTER TABLE question
  ADD COLUMN IF NOT EXISTS class text NOT NULL DEFAULT 'owner_decision'
  CHECK (class IN ('owner_action', 'owner_decision', 'information'));

UPDATE question SET class = CASE
  WHEN kind = 'acceptance' THEN 'information'
  WHEN data->>'blocker' = 'technical' THEN 'information'
  WHEN data ? 'taskRecovery' OR data->>'idle' = 'true' THEN 'information'
  WHEN data ? 'cause' THEN 'information'
  WHEN kind = 'secret'
    OR data ?| ARRAY['access','siteAccessKeys','budgetAsk','budget','approval','ownerAction','peopleFile','appsEdge','projectApp','serviceGrant']
    OR data->>'escalation' = 'only-you'
    OR data->>'blocker' IN ('access','authority')
    THEN 'owner_action'
  WHEN data ?| ARRAY['designOffer','unsealedDesign','productChoice','deliveryAuthority','taskFailureTriage','stallEscalation','problemId']
    OR data->>'escalation' IN ('product','authority','work-stall','closed-change')
    OR data->>'blocker' = 'product'
    OR kind = 'rating'
    THEN 'owner_decision'
  WHEN asked_by = 'fleet' AND kind = 'operator_decision' THEN 'information'
  WHEN options IS NOT NULL AND (
      (jsonb_typeof(options) = 'array' AND jsonb_array_length(options) >= 2)
      OR (jsonb_typeof(options) = 'object' AND jsonb_typeof(options->'choices') = 'array' AND jsonb_array_length(options->'choices') >= 2)
    ) THEN 'owner_decision'
  ELSE 'information'
END
WHERE class IS NOT NULL;

ALTER TABLE task
  ADD COLUMN IF NOT EXISTS delivered_state jsonb,
  ADD COLUMN IF NOT EXISTS acceptance_evidence jsonb;

-- Transfer any open legacy acceptance questions onto task.delivered_state before withdrawing them.
UPDATE task t
SET delivered_state = jsonb_strip_nulls(jsonb_build_object(
      'at', q.asked_at,
      'executionId', q.execution_id,
      'artifactIds', q.data->'artifactIds',
      'summary', q.text,
      'askedBy', q.asked_by,
      'earlierResult', CASE WHEN coalesce((q.data->>'earlierResult')::boolean, false) THEN true ELSE NULL END,
      'delivery', q.data->'delivery',
      'failedCheckExecutionId', q.data->>'failedCheckExecutionId',
      'failedCheckSummary', q.data->>'failedCheckSummary'
    )),
    wait_reason = CASE WHEN t.state = 'waiting' THEN 'delivered' ELSE t.wait_reason END
FROM (
  SELECT DISTINCT ON (task_id) task_id, asked_at, asked_by, execution_id, text, data
  FROM question
  WHERE kind = 'acceptance' AND state = 'open' AND task_id IS NOT NULL AND tombstoned_at IS NULL
  ORDER BY task_id, seq DESC
) q
WHERE t.id = q.task_id
  AND t.delivered_state IS NULL
  AND t.state NOT IN ('completed', 'cancelled', 'failed')
  AND t.tombstoned_at IS NULL;

UPDATE question
SET state = 'withdrawn',
    updated_at = now(),
    data = coalesce(data, '{}'::jsonb) || jsonb_build_object(
      'withdrawal', jsonb_build_object('actor', 'fleet', 'reason', 'Migrated acceptance offer to task delivered state (owner decision 2026-12-09)')
    )
WHERE kind = 'acceptance' AND state = 'open' AND tombstoned_at IS NULL;

CREATE INDEX IF NOT EXISTS task_delivered_open
  ON task(updated_at DESC)
  WHERE delivered_state IS NOT NULL AND state NOT IN ('completed', 'cancelled') AND tombstoned_at IS NULL;
