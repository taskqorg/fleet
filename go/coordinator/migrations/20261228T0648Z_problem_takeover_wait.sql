-- Retain the current coordinator transfer and recheck accepted waits in the existing queue.
CREATE OR REPLACE FUNCTION public.problem_takeover_reference(p problem)
 RETURNS text
 LANGUAGE sql
 STABLE
AS $function$
 SELECT a.seq::text FROM audit_log a
 WHERE p.state = 'open' AND p.held_at IS NOT NULL AND a.target = 'problem:P-' || p.seq
   AND a.project_id IS NOT DISTINCT FROM p.project_id AND a.at = p.held_at
   AND a.field = 'holder' AND a.value = '"coordinator"'::jsonb
 ORDER BY a.seq DESC LIMIT 1
$function$;

CREATE OR REPLACE FUNCTION public.problem_takeover_observation(p problem)
 RETURNS TABLE(fingerprint text, waiting boolean)
 LANGUAGE plpgsql
 STABLE
AS $function$
DECLARE prev text := current_setting('fleet.project_ids', true); subjects jsonb;
BEGIN
 IF p.state <> 'open' THEN RETURN; END IF;
 IF p.phase = 'watching' OR p.phase = 'snoozed' AND p.snoozed_until IS NOT NULL THEN
  subjects := jsonb_build_array(p.phase, p.phase_at, p.snoozed_until);
 ELSIF problem_lost_run(p) IS NULL THEN
  PERFORM set_config('fleet.project_ids', '*', true);
  SELECT jsonb_agg(jsonb_build_array(w.kind, w.ref, w.recipient) ORDER BY w.kind, w.ref, w.recipient)
  INTO subjects FROM problem_wait_subjects(p) w WHERE w.kind <> 'notice' AND NOT w.unconfirmed;
  PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 END IF;
 -- Store only a comparison value in the audit. Its readers do not need a
 -- dependency's private identity or the contents of the producer's report.
 RETURN QUERY SELECT encode(sha256(convert_to(jsonb_build_array(p.source, p.rule, p.cause,
  p.phase, p.work, p.question_id, p.data->'executionId', p.data->'sessionId', p.data->'code',
  p.data->'reasonCode', p.data->'reason', p.data->'rootReason', p.data->'questionIds', subjects)::text,
  'UTF8')), 'hex'), subjects IS NOT NULL;
END
$function$;

CREATE OR REPLACE FUNCTION public.problem_takeover_status(p problem)
 RETURNS TABLE(reference text, accepted boolean, actively_waiting boolean)
 LANGUAGE plpgsql
 STABLE
AS $function$
DECLARE hold text := problem_takeover_reference(p); receipt record; observed record;
BEGIN
 IF hold IS NULL THEN RETURN; END IF;
 SELECT a.seq, a.previous #>> '{}' AS attempt, a.value->>'wait' AS wait
 INTO receipt FROM audit_log a
 WHERE a.target = 'problem:P-' || p.seq AND a.project_id IS NOT DISTINCT FROM p.project_id
   AND a.field = 'takeover' AND a.value->>'hold' = hold
 ORDER BY a.seq DESC LIMIT 1;
 IF receipt.seq IS NOT NULL AND receipt.wait IS NULL THEN
  RETURN QUERY SELECT receipt.attempt, true, false;
  RETURN;
 END IF;
 SELECT * INTO observed FROM problem_takeover_observation(p);
 IF receipt.seq IS NULL THEN
  RETURN QUERY SELECT hold || '/' || observed.fingerprint, false, false;
 ELSIF observed.waiting AND receipt.wait = observed.fingerprint THEN
  RETURN QUERY SELECT receipt.attempt, true, true;
 ELSE
  -- The receipt bounds the continuation and the current observation fences
  -- a late action based on a different reason or dependency.
  RETURN QUERY SELECT hold || '/' || receipt.seq || '/' || observed.fingerprint, false, false;
 END IF;
END
$function$;

CREATE OR REPLACE FUNCTION public.problem_waiting_since(p problem)
 RETURNS timestamp with time zone
 LANGUAGE plpgsql
 STABLE
 SET plan_cache_mode TO 'force_generic_plan'
AS $function$
-- The one definition of a Problem that waits for the coordinator (problems_list waiting, the "nobody is watching" message;
-- owner decision 2026-12-23): it is open, no bot can act on it (no owner bot, a paused or deleted one, one whose wakes
-- keep failing, that no trigger wakes for Problems or that the Problem is about, a paused task at which it rests, a run in its
-- work that is lost or does not start (problem_lost_run), or held_at: the coordinator holds it), no live run (run_alive) has it, no question about it is open and no live run is its subject. The answer is the time from which it waits, NULL when it does not.
-- A held one that is snoozed without an end is on the list.
-- The answer does not depend on the reader: the scope is widened for the lookups and restored, as in question_subject_live.
DECLARE prev text := current_setting('fleet.project_ids', true); prev_del text := current_setting('fleet.deleted', true); since timestamptz; takeover record;
BEGIN
 IF p.state <> 'open' OR p.tombstoned_at IS NOT NULL THEN RETURN NULL; END IF;
 IF p.held_at IS NULL AND (p.phase IN ('watching', 'snoozed') OR p.source IN ('reader-watch', 'stuck-cluster'))
  THEN RETURN NULL; END IF;
 PERFORM set_config('fleet.project_ids', '*', true), set_config('fleet.deleted', 'on', true);
 SELECT * INTO takeover FROM problem_takeover_status(p);
 IF takeover.reference IS NOT NULL AND NOT takeover.accepted THEN
  since := p.held_at;
 ELSIF NOT coalesce(takeover.actively_waiting, false) AND p.phase <> 'watching'
   AND (p.phase <> 'snoozed' OR p.snoozed_until IS NULL) AND (p.held_at IS NOT NULL OR (p.data->>'affectedBotId') = p.owner_bot_id OR problem_paused_task(p) IS NOT NULL OR problem_lost_run(p) IS NOT NULL
   OR NOT EXISTS (SELECT 1 FROM bot b WHERE b.id = p.owner_bot_id AND NOT b.paused AND NOT b.wakes_failing AND b.tombstoned_at IS NULL
    AND (p.stall_stage IS NOT NULL OR EXISTS (SELECT 1 FROM trigger t WHERE t.bot_id = b.id AND t.enabled AND 'problem' = ANY(t.if_changed)))))
  -- A Problem that a run has is that run's, unless it is about that run (decided below).
  AND (p.held_at IS NOT NULL OR NOT EXISTS (SELECT 1 FROM execution e WHERE e.id = p.given_to AND e.id IS DISTINCT FROM p.data->>'executionId' AND run_alive(e)))
  AND NOT EXISTS (SELECT 1 FROM question q WHERE q.state = 'open' AND q.tombstoned_at IS NULL AND (q.id = p.question_id OR q.data->>'problemId' = p.id))
  -- A live run works on its Problem, unless that the run lives is the fault: it hangs, or nothing can place it.
  AND (p.rule IN ('stuck', 'missing-capability', 'native_inactivity') OR p.data->>'stallKind' IN ('handoff', 'silent')
   OR NOT EXISTS (SELECT 1 FROM execution e WHERE e.id = p.data->>'executionId' AND run_alive(e))) THEN
  -- Turning stuck, or a step of the coordinator on a Problem that it holds, is nothing new for whoever read the list.
  since := GREATEST(CASE WHEN p.phase = 'stuck' OR p.held_at IS NOT NULL AND p.phase <> 'new' THEN p.opened_at ELSE p.phase_at END, CASE WHEN p.held_need <> '' THEN p.held_at END,
   (SELECT coalesce(b.tombstoned_at, b.paused_at) FROM bot b WHERE b.id = p.owner_bot_id),
   (SELECT d.phase_at FROM problem d WHERE d.cause = 'duty:' || p.owner_bot_id || ':down' AND d.state = 'open'),
   (SELECT q.updated_at FROM question q WHERE q.id = p.question_id AND p.phase = 'escalated'));
 END IF;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true), set_config('fleet.deleted', coalesce(prev_del, ''), true);
 RETURN since;
END
$function$;
