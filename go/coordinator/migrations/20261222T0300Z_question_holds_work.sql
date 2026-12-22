-- An explicit "this question holds work" flag (T-FLT-1221), set when the question is created by the trigger
-- assign_question_class. Recovery control, the owner-deadline ladder and the task wait reason read it through
-- question_blocks_work instead of "any open linked question".
ALTER TABLE question ADD COLUMN holds_work boolean NOT NULL DEFAULT false;

-- The same body as in schema/functions.sql, which is applied after the migrations; the backfill needs it here.
CREATE OR REPLACE FUNCTION public.question_holds_work_at_creation(kind text, data jsonb, asked_by text)
 RETURNS boolean
 LANGUAGE sql
 IMMUTABLE
AS $function$
  -- Every question whose answer changes work holds it: acceptance, secret, agent question and every operator decision
  -- (product, design, review, triage, authority, closed change, work-stall Retry/Cancel). Informational cards do not:
  -- one a Problem or watchdog rule raised, and Fleet's own "only you" card, which offers no recovery action (the
  -- 30-minute "nobody able to act" card, a stall card without actions). An agent's "only you" question is a decision.
  SELECT coalesce(kind IN ('acceptance', 'secret', 'agent_question', 'operator_decision')
    AND NOT (kind = 'operator_decision' AND (
      coalesce(data ?| ARRAY['rule', 'cause', 'notice'], false)
      OR coalesce(asked_by = 'fleet' AND data->>'escalation' = 'only-you'
        AND NOT data ?| ARRAY['closedChange', 'deliveryAuthority', 'taskFailureTriage'], false))), false)
$function$;

UPDATE question SET holds_work = question_holds_work_at_creation(kind::text, data, asked_by) WHERE state = 'open';
