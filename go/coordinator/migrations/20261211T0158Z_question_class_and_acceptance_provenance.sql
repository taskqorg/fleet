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
  WHEN data ?| ARRAY['designOffer','unsealedDesign','productChoice','deliveryAuthority','taskFailureTriage','stallEscalation']
    OR data->>'escalation' IN ('product','authority','work-stall','closed-change')
    OR data->>'blocker' = 'product'
    OR kind = 'rating'
    THEN 'owner_decision'
  WHEN asked_by = 'fleet' AND kind = 'operator_decision' THEN 'information'
  ELSE 'owner_decision'
END;

ALTER TABLE task
  ADD COLUMN IF NOT EXISTS delivered_state jsonb,
  ADD COLUMN IF NOT EXISTS acceptance_evidence jsonb;

CREATE INDEX IF NOT EXISTS task_delivered_open
  ON task(updated_at DESC)
  WHERE delivered_state IS NOT NULL AND state NOT IN ('completed', 'cancelled') AND tombstoned_at IS NULL;
