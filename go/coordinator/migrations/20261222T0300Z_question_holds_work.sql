-- An explicit "this question holds work" flag (T-FLT-1221), set when the question is created by the trigger in
-- schema/triggers.sql. Recovery control, the owner-deadline ladder and the task wait reason read it with
-- question_subject_live instead of "any open linked question".
ALTER TABLE question ADD COLUMN holds_work boolean NOT NULL DEFAULT false;

-- plpgsql, so classify_question (schema/functions.sql, applied after the migrations) binds when the function runs.
CREATE OR REPLACE FUNCTION public.question_holds_work_at_creation(kind text, data jsonb, addressed_to text, options jsonb, asked_by text)
 RETURNS boolean
 LANGUAGE plpgsql
 STABLE
AS $function$
BEGIN
  IF kind NOT IN ('acceptance', 'secret', 'agent_question', 'operator_decision') THEN RETURN false; END IF;
  -- An acceptance offer, a work-stall Retry/Cancel card, a closed-change or authority decision and a failure triage change the work.
  IF kind = 'acceptance' OR data ?| ARRAY['stallEscalation', 'closedChange', 'deliveryAuthority', 'taskFailureTriage'] THEN RETURN true; END IF;
  -- Informational: the 30-minute "nobody able to act" card and cards a Problem or watchdog rule raised.
  IF coalesce(data->>'escalation' = 'only-you' AND asked_by = 'fleet', false) OR data ?| ARRAY['rule', 'cause', 'notice', 'taskRecovery']
    OR data @> '{"idle":true}'::jsonb THEN RETURN false; END IF;
  -- Decisions, secrets and questions for a person or a bot, and a question that offers answer options; a plain
  -- information note with no options holds nothing.
  RETURN classify_question(kind, data) <> 'information' OR coalesce(addressed_to, '') LIKE 'bot:%'
    OR coalesce(jsonb_typeof(options) = 'array' AND jsonb_array_length(options) > 0, false);
END
$function$;

UPDATE question SET holds_work = question_holds_work_at_creation(kind::text, data, addressed_to, options, asked_by) WHERE state = 'open';
