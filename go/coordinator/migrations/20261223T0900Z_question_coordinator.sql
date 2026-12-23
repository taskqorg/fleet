-- Owner decision 2026-12-23: every open question that holds work has one addressee: the owner when it names what only he can
-- give, else a running bot that is not a PM bot, else the coordinator (class coordinator). New questions follow
-- schema/functions.sql; this moves the open ones with the same two functions, copied here because schema/functions.sql is
-- applied after the migrations and the old trigger demands a bot for a technical question. A review question that asks the
-- owner to drop a part of the expected outcome names the need and stays his.
SELECT migration_save_changes('question');
SELECT migration_save_changes('problem');
ALTER TABLE question DROP CONSTRAINT question_class_check, ADD CONSTRAINT question_class_check
 CHECK (class IN ('owner_action', 'owner_decision', 'coordinator', 'information'));
CREATE OR REPLACE FUNCTION public.classify_question(kind text, data jsonb)
 RETURNS text
 LANGUAGE sql
 IMMUTABLE
AS $function$
  -- Who answers (owner decision 2026-12-23). owner_action and owner_decision reach the owner: the question names money, access,
  -- deletion, design or a result that would be lost. Every other question goes to a bot or the coordinator. information
  -- is what Fleet asks beside its own recovery: it does not stop that recovery, while coordinator does.
  SELECT CASE
    WHEN kind IN ('acceptance', 'rating')
      OR data ?| ARRAY['taskRecovery', 'notice', 'rule', 'cause']
      OR data @> '{"idle":true}'::jsonb THEN 'information'
    WHEN kind = 'secret'
      OR data ?| ARRAY['access', 'approval', 'budget', 'budgetAsk', 'siteAccessKeys', 'ownerActionReason', 'need']
      OR data->>'blocker' IN ('access', 'authority')
      OR data->>'escalation' IN ('only-you', 'authority') THEN 'owner_action'
    WHEN data ?| ARRAY['designOffer', 'designUnsealedSelection', 'deliveryAuthority']
      OR data->'productChoice' ?| ARRAY['unsealedArtifacts', 'need']
      OR data->>'escalation' = 'product' THEN 'owner_decision'
    WHEN data ?| ARRAY['stallEscalation', 'closedChange', 'taskFailureTriage'] THEN 'information'
    ELSE 'coordinator'
  END
$function$;
CREATE OR REPLACE FUNCTION public.assign_question_class()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
  IF TG_OP = 'INSERT' THEN
    -- Whether the question holds work is decided once, at creation (migration 20261222T0300Z_question_holds_work).
    NEW.holds_work := question_holds_work_at_creation(NEW.kind::text, NEW.data, NEW.asked_by);
  END IF;
  IF TG_OP = 'INSERT' OR NEW.data IS DISTINCT FROM OLD.data THEN
    NEW.class := classify_question(NEW.kind::text, NEW.data);
  END IF;
  -- A question that holds work has one addressee: the owner by its class, else the bot in addressed_to (AddressQuestionToBot),
  -- else the coordinator, whose list shows it (question_waiting_since). A person's address never stands beside the coordinator.
  IF NEW.holds_work AND NEW.addressed_to IS NOT NULL AND (NEW.class IN ('owner_action', 'owner_decision')) = (NEW.addressed_to LIKE 'bot:%') THEN
    NEW.addressed_to := CASE WHEN TG_OP = 'UPDATE' AND NEW.class NOT IN ('owner_action', 'owner_decision') AND OLD.addressed_to LIKE 'bot:%' THEN OLD.addressed_to END;
  END IF;
  RETURN NEW;
END
$function$;
-- A card about a stalled task that names nothing only the owner can give ends, as in 20261223T0640Z. Its Problem returns to
-- the coordinator's list; the next stall pass closes it or puts the choice to the coordinator.
UPDATE question q SET state = 'withdrawn', data = q.data || jsonb_build_object('withdrawal', jsonb_build_object('kind', 'replaced',
  'reason', 'The owner is not asked about a stalled task; the Problem waits on the coordinator''s list', 'actor', 'fleet', 'automatic', true))
WHERE q.state = 'open' AND q.asked_by = 'fleet' AND q.data->>'stallEscalation' = 'true' AND q.addressed_to NOT LIKE 'bot:%'
  AND NOT EXISTS (SELECT 1 FROM problem p WHERE p.id = q.data->>'problemId' AND p.state = 'open' AND p.data->>'ownerOnlyReason' IN ('access', 'connection_grant'));
UPDATE problem p SET phase = CASE WHEN p.phase = 'escalated' THEN 'working' ELSE p.phase END, question_id = NULL
WHERE p.state = 'open' AND EXISTS (SELECT 1 FROM question q WHERE q.id = p.question_id AND q.state = 'withdrawn'
  AND starts_with(q.data #>> '{withdrawal,reason}', 'The owner is not asked about a stalled task'));
-- An acceptance is no need of the owner: the coordinator may give it.
UPDATE problem SET data = data - 'ownerOnlyReason' WHERE state = 'open' AND data->>'ownerOnlyReason' = 'human_acceptance';
UPDATE question q SET data = q.data || jsonb_build_object('need', p.data->>'ownerOnlyReason')
FROM problem p WHERE q.state = 'open' AND q.asked_by = 'fleet' AND q.data->>'stallEscalation' = 'true' AND p.id = q.data->>'problemId' AND p.data->>'ownerOnlyReason' IN ('access', 'connection_grant');
UPDATE question SET data = data || '{"need":"lost_result"}'::jsonb
WHERE state = 'open' AND data ? 'reviewConvergence' AND strpos(text, 'Decision for the owner: ') > 0;
UPDATE question q SET class = classify_question(q.kind::text, q.data),
 addressed_to = CASE WHEN q.addressed_to LIKE 'bot:%' AND NOT EXISTS (SELECT 1 FROM bot b JOIN bot_revision r ON r.bot_id = b.id AND r.revision = b.revision
  WHERE q.addressed_to = 'bot:' || b.id AND NOT b.paused AND b.tombstoned_at IS NULL AND (r.profile_id <> 'pm' OR r.duty ? 'problems'))
  THEN NULL ELSE q.addressed_to END
WHERE q.state = 'open';
