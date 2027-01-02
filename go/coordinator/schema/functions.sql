-- Current definitions (docs/designs/fleet-standard.md S1), applied after the migrations by applySchemaFiles
-- (store.go) whenever the file changes. Edit here, never in a migration; TestMigrationSchemaFiles keeps the file in
-- the database's deparsed form (FLEET_UPDATE_SCHEMA_FILES=1 go test ./coordinator -run TestMigrationSchemaFiles).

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

CREATE OR REPLACE FUNCTION public.bot_started_run(bot text, x execution)
 RETURNS boolean
 LANGUAGE sql
 STABLE
AS $function$
 -- An agent run that the bot itself started: in a conversation that one of its runs opened, or its own turn on one Problem.
 SELECT x.kind = 'agent_run' AND EXISTS (SELECT 1 FROM session s LEFT JOIN execution c ON c.id = s.created_by_execution_id
  WHERE s.id = x.session_id AND (c.bot_id = bot OR x.bot_id = bot AND s.subject LIKE 'problem:%'))
$function$;

CREATE OR REPLACE FUNCTION public.bot_takes_questions(b bot)
 RETURNS boolean
 LANGUAGE sql
 STABLE
AS $function$
 -- A bot that gets the questions addressed to it: it runs, its wakes do not keep failing, and a trigger wakes it for questions.
 SELECT NOT b.paused AND NOT b.wakes_failing AND b.tombstoned_at IS NULL
  AND EXISTS (SELECT 1 FROM trigger t WHERE t.bot_id = b.id AND t.enabled AND NOT t.shadow AND 'question' = ANY(t.if_changed))
$function$;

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

CREATE OR REPLACE FUNCTION public.execution_dispatch_workspace_key(payload jsonb)
 RETURNS text
 LANGUAGE sql
 IMMUTABLE PARALLEL SAFE STRICT
AS $function$
 SELECT jsonb_path_query_first(payload, 'strict $.dispatch.workspaceKey ? (@.type() == "string")', '{}'::jsonb, true) #>> '{}'
$function$;

CREATE OR REPLACE FUNCTION public.execution_never_started(x execution)
 RETURNS boolean
 LANGUAGE sql
 STABLE
AS $function$
 -- A cancelled run that was never placed on a host did no work. A placed run may have started.
 SELECT x.kind='agent_run' AND x.state='cancelled' AND x.observation='confirmed' AND x.started_at IS NULL
  AND NOT (x.data ? 'handoffPlacedAt')
$function$;

CREATE OR REPLACE FUNCTION public.execution_offline_reclaimable(x execution, offline_secs double precision)
 RETURNS boolean
 LANGUAGE plpgsql
 SET search_path TO 'public'
AS $function$
DECLARE prev text := current_setting('fleet.project_ids', true); r boolean;
BEGIN
 -- The one definition of a run no offline host can finish: running, waiting (not for artifacts), or preparing once its
 -- start was handed out, on a host last seen before offline_secs ago. A host never observed has no last-seen time.
 -- A host heartbeat has no project: read it whatever the caller's scope, as hosts_list does.
 PERFORM set_config('fleet.project_ids', '*', true);
 SELECT x.kind='agent_run' AND x.host_id IS NOT NULL
  AND coalesce(x.wait_reason, x.data->>'waitReason', '') IS DISTINCT FROM CASE WHEN x.state='waiting' THEN 'artifacts' END
  AND (x.state IN ('running','waiting') OR (x.state='preparing' AND EXISTS (
   SELECT 1 FROM command c WHERE c.execution_id=x.id AND c.kind='start'
    AND (c.status IN ('accepted','started','unknown') OR (c.status='pending' AND c.handed_out)))))
  AND EXISTS (SELECT 1 FROM host_observation o WHERE o.id=x.host_id AND o.last_seen_at IS NOT NULL)
  AND NOT EXISTS (SELECT 1 FROM host_observation o WHERE o.id=x.host_id
   AND o.last_seen_at > now() - make_interval(secs => offline_secs))
  -- A closed run (recorded close, or a close queued in the host outbox) with undelivered outbox work for it stays open
  -- (task-lifecycle.md, Recovery and reconciliation): the lost-run pass takes it to duty instead.
  AND NOT EXISTS (SELECT 1 FROM host_observation o, jsonb_array_elements(CASE
    WHEN jsonb_typeof(o.payload->'outbox'->'executions')='array' THEN o.payload->'outbox'->'executions'
    WHEN jsonb_typeof(o.payload->'lastCompleteOutbox'->'executions')='array' THEN o.payload->'lastCompleteOutbox'->'executions'
    ELSE '[]'::jsonb END) ex
   WHERE o.id=x.host_id AND ex->>'executionId'=x.id
    AND (ex->>'terminalQueued'='true' OR (jsonb_typeof(ex->'depth')='number' AND ex->'depth'>'0'::jsonb))
    AND ((ex->>'terminalQueued'='true' AND jsonb_typeof(ex->'close')='object') OR EXISTS (
     SELECT 1 FROM event ev WHERE NOT ev.delta AND ev.execution_id=x.id
      AND (ev.type='process.closed' OR (ev.type='outbox.failed' AND jsonb_typeof(ev.payload->'data'->'close')='object')))))
 INTO r;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN r;
END
$function$;

CREATE OR REPLACE FUNCTION public.execution_problem_payload_write()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'pg_catalog', 'public'
AS $function$
BEGIN
 IF NEW.problem IS NOT NULL AND NEW.kind <> 'tool_run' THEN
  INSERT INTO public.execution_problem_payload AS p (execution_id, report, run_work)
  VALUES (NEW.id, NEW.data->'report', NEW.data#>'{runHealth,work}')
  ON CONFLICT (execution_id) DO UPDATE SET report = excluded.report, run_work = excluded.run_work
  WHERE (p.report, p.run_work) IS DISTINCT FROM (excluded.report, excluded.run_work);
 ELSIF TG_OP = 'UPDATE' AND OLD.problem IS NOT NULL AND OLD.kind <> 'tool_run' THEN
  DELETE FROM public.execution_problem_payload WHERE execution_id = NEW.id;
 END IF;
 RETURN NULL;
END
$function$;
REVOKE ALL ON FUNCTION execution_problem_payload_write() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.execution_spend_on_conn()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE
 prev_scope text := current_setting('fleet.project_ids', true);
 prev_del text := current_setting('fleet.deleted', true);
 cid text := CASE WHEN TG_OP = 'DELETE' THEN OLD.id ELSE NEW.id END;
 cname text;
BEGIN
 IF TG_OP = 'UPDATE' AND OLD.id IS NOT DISTINCT FROM NEW.id AND OLD.provider IS NOT DISTINCT FROM NEW.provider AND (OLD.payload->>'provider') IS NOT DISTINCT FROM (NEW.payload->>'provider') AND OLD.tombstoned_at IS NOT DISTINCT FROM NEW.tombstoned_at THEN
  RETURN NULL;
 END IF;
 cname := CASE WHEN cid LIKE 'connection:%' THEN substr(cid, 12) END;
 PERFORM set_config('fleet.project_ids', '*', true), set_config('fleet.deleted', 'on', true);
 BEGIN
  UPDATE execution_spend
  SET stale = true
  WHERE NOT stale
    AND (account_id = cid OR (cname IS NOT NULL AND connection = cname));
 EXCEPTION WHEN OTHERS THEN
  PERFORM set_config('fleet.project_ids', coalesce(prev_scope, ''), true), set_config('fleet.deleted', coalesce(prev_del, ''), true);
  RAISE;
 END;
 PERFORM set_config('fleet.project_ids', coalesce(prev_scope, ''), true), set_config('fleet.deleted', coalesce(prev_del, ''), true);
 RETURN NULL;
END $function$;
REVOKE ALL ON FUNCTION execution_spend_on_conn() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.execution_spend_on_exec_del()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE
 prev_scope text := current_setting('fleet.project_ids', true);
 prev_del text := current_setting('fleet.deleted', true);
 eids text[];
BEGIN
 IF coalesce(current_setting('fleet.purge', true), '') = 'on' THEN
  RETURN NULL;
 END IF;
 SELECT array_agg(id) INTO eids FROM old_rows;
 IF eids IS NULL OR array_length(eids, 1) IS NULL THEN
  RETURN NULL;
 END IF;
 PERFORM set_config('fleet.project_ids', '*', true), set_config('fleet.deleted', 'on', true);
 BEGIN
  DELETE FROM execution_spend WHERE execution_id = ANY(eids);
 EXCEPTION WHEN OTHERS THEN
  PERFORM set_config('fleet.project_ids', coalesce(prev_scope, ''), true), set_config('fleet.deleted', coalesce(prev_del, ''), true);
  RAISE;
 END;
 PERFORM set_config('fleet.project_ids', coalesce(prev_scope, ''), true), set_config('fleet.deleted', coalesce(prev_del, ''), true);
 RETURN NULL;
END $function$;
REVOKE ALL ON FUNCTION execution_spend_on_exec_del() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.execution_spend_on_exec_ins()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE
 eids text[];
BEGIN
 SELECT array_agg(id) INTO eids
 FROM new_rows
 WHERE started_at IS NOT NULL
   AND kind NOT IN ('pipeline_run', 'pipeline_step', 'child_agent');
 IF eids IS NOT NULL THEN
  PERFORM fleet_refresh_execution_spend_ids(eids);
 END IF;
 RETURN NULL;
END $function$;
REVOKE ALL ON FUNCTION execution_spend_on_exec_ins() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.execution_spend_on_exec_upd()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE
 eids text[];
BEGIN
 SELECT array_agg(n.id) INTO eids
 FROM new_rows n
 JOIN old_rows o ON o.id = n.id
 WHERE fleet_spend_execution_changed(o, n);
 IF eids IS NOT NULL THEN
  PERFORM fleet_refresh_execution_spend_ids(eids);
 END IF;
 RETURN NULL;
END $function$;
REVOKE ALL ON FUNCTION execution_spend_on_exec_upd() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.execution_spend_on_price()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE
 prev_scope text := current_setting('fleet.project_ids', true);
 prev_del text := current_setting('fleet.deleted', true);
 since timestamptz;
BEGIN
 PERFORM set_config('fleet.project_ids', '*', true), set_config('fleet.deleted', 'on', true);
 BEGIN
  -- The first price of a subject and unit also covers what ran before it (fleet_price); a later one starts on its day.
  SELECT CASE WHEN EXISTS (SELECT 1 FROM price_entry p WHERE p.subject = NEW.subject AND p.unit = NEW.unit AND p.id <> NEW.id
    AND p.effective_from < NEW.effective_from) THEN NEW.effective_from ELSE '-infinity' END INTO since;
  IF NEW.unit LIKE '%\_tokens' THEN
   -- A dated model ID uses the price of its undated name; the bounds only let the index find those IDs
   UPDATE execution_spend SET stale = true
   WHERE NOT stale AND (model = NEW.subject OR model > NEW.subject || '-2' AND model < NEW.subject || '-3' AND fleet_model_undated(model) = NEW.subject)
    AND started_at >= since AND NOT has_direct_cost AND (kind = 'tool_run' OR NOT has_conn_cost);
  END IF;
  UPDATE execution_spend SET stale = true
  WHERE NOT stale AND has_conn_cost AND conn_subject = NEW.subject AND conn_unit = NEW.unit AND started_at >= since AND NOT has_direct_cost;
 EXCEPTION WHEN OTHERS THEN
  PERFORM set_config('fleet.project_ids', coalesce(prev_scope, ''), true), set_config('fleet.deleted', coalesce(prev_del, ''), true);
  RAISE;
 END;
 PERFORM set_config('fleet.project_ids', coalesce(prev_scope, ''), true), set_config('fleet.deleted', coalesce(prev_del, ''), true);
 RETURN NULL;
END $function$;
REVOKE ALL ON FUNCTION execution_spend_on_price() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.execution_spend_on_totals_del()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE
 eids text[];
BEGIN
 IF coalesce(current_setting('fleet.purge', true), '') = 'on' THEN
  RETURN NULL;
 END IF;
 SELECT array_agg(execution_id) INTO eids FROM old_rows;
 IF eids IS NOT NULL THEN
  PERFORM fleet_refresh_execution_spend_ids(eids);
 END IF;
 RETURN NULL;
END $function$;
REVOKE ALL ON FUNCTION execution_spend_on_totals_del() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.execution_spend_on_totals_ins()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE
 eids text[];
BEGIN
 SELECT array_agg(execution_id) INTO eids FROM new_rows;
 IF eids IS NOT NULL THEN
  PERFORM fleet_refresh_execution_spend_ids(eids);
 END IF;
 RETURN NULL;
END $function$;
REVOKE ALL ON FUNCTION execution_spend_on_totals_ins() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.execution_spend_on_totals_upd()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE
 eids text[];
BEGIN
 SELECT array_agg(n.execution_id) INTO eids
 FROM new_rows n
 JOIN old_rows o ON o.execution_id = n.execution_id
 WHERE fleet_spend_totals_changed(o, n);
 IF eids IS NOT NULL THEN
  PERFORM fleet_refresh_execution_spend_ids(eids);
 END IF;
 RETURN NULL;
END $function$;
REVOKE ALL ON FUNCTION execution_spend_on_totals_upd() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.execution_workspace_write()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
 workspace text;
BEGIN
 IF NEW.kind IN ('agent_run', 'host_job') THEN
  workspace := public.execution_dispatch_workspace_key(NEW.data);
 END IF;
 IF workspace IS NULL OR workspace = '' THEN
  IF TG_OP = 'UPDATE' THEN
   DELETE FROM public.execution_workspace WHERE execution_id = NEW.id;
  END IF;
 ELSE
  INSERT INTO public.execution_workspace AS w (execution_id, workspace_key) VALUES (NEW.id, workspace)
  ON CONFLICT (execution_id) DO UPDATE SET workspace_key = excluded.workspace_key
  WHERE w.workspace_key IS DISTINCT FROM excluded.workspace_key;
 END IF;
 RETURN NULL;
END
$function$;
REVOKE ALL ON FUNCTION execution_workspace_write() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.fleet_activity()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
-- History (docs/designs/fleet-history.md): the one writer of activity, run by the triggers of the tables it records in
-- the same transaction as their write. It writes in the coordinator's scope, so the writer's row rights never make
-- recording fail a write the writer may make (any other error here does); activity's policies decide who reads the entry.
DECLARE prev text := current_setting('fleet.project_ids', true); r record; k text; v text; o text; sec text; subj text; ttl text; act text;
 tid text; sid text; hid text; bid text; xid text; hold text; gk text; det jsonb; namespace text; pid text; job text; checkout_finished boolean; event_at timestamptz;
BEGIN
 r := NEW; pid := r.project_id;
 IF TG_TABLE_NAME = 'execution' THEN
  checkout_finished := r.kind = 'host_job' AND r.state = 'succeeded' AND r.data->'checkoutPreparation' = 'true';
  IF checkout_finished THEN
   IF r.ended_at IS NULL OR nullif(pid, '') IS NULL OR nullif(r.host_id, '') IS NULL
      OR TG_OP = 'UPDATE' AND OLD.ended_at IS NOT NULL AND OLD.state IN ('succeeded', 'failed', 'cancelled') THEN RETURN NULL; END IF;
   k := 'run'; sec := 'system'; v := 'finished'; o := 'ok'; event_at := r.ended_at;
   subj := 'execution:' || r.id; gk := subj; hid := r.host_id;
   act := coalesce(r.data->'startedBy'->>0, 'fleet');
   ttl := 'Prepare checkout'; det := jsonb_build_object('executionKind', 'host_job');
  ELSIF r.kind = 'tool_run' AND r.data ? 'agentConnectionId' THEN
   IF r.started_at IS NULL OR r.ended_at IS NULL OR r.state NOT IN ('succeeded', 'failed', 'cancelled') THEN RETURN NULL; END IF;
   -- One entry per end. A row the gateway's line wrote first gets its entry when the hub's record names the agent
   -- connection, and a call whose lost answer the gateway's line gives gets a second entry with its real end.
   IF TG_OP = 'UPDATE' AND OLD.data ? 'agentConnectionId' AND OLD.state = r.state AND OLD.started_at IS NOT NULL AND OLD.ended_at IS NOT NULL AND OLD.state IN ('succeeded', 'failed', 'cancelled') THEN RETURN NULL; END IF;
   k := 'run';
   IF r.state = 'failed' THEN v := 'failed'; o := 'failed';
   ELSIF r.state = 'cancelled' THEN v := 'stopped'; o := 'stopped';
   ELSE v := 'finished'; o := 'ok'; END IF;
   subj := 'execution:' || r.id; act := r.directed_by;
   det := jsonb_strip_nulls(jsonb_build_object(
    'executionKind', r.kind, 'tool', r.data->>'tool', 'connection', r.data->>'connection',
    'agentConnectionId', r.data->>'agentConnectionId', 'mcpSessionId', r.data->>'mcpSessionId',
    'clientClaim', r.data->>'clientClaim', 'subagent', r.data->>'subagent', 'detail', r.data->>'detail', 'startedAt', r.started_at, 'problem', r.problem,
    'errorCode', r.data->>'errorCode', 'sqlState', r.data->>'sqlState'));
  ELSIF r.kind NOT IN ('agent_run', 'child_agent', 'pipeline_run', 'pipeline_step', 'host_job')
     OR (r.ended_at IS NULL) = (r.state IN ('succeeded', 'failed', 'cancelled'))
     -- Without a start only a bad end is an entry: of a run that failed or was cancelled first, and of a host job, whose
     -- record never has a start, when it failed.
     OR r.started_at IS NULL AND NOT (r.state = 'failed' AND r.kind <> 'pipeline_step' OR r.state = 'cancelled' AND r.kind NOT IN ('pipeline_step', 'host_job')) THEN RETURN NULL;
  ELSE
   -- A host job and a pipeline step record their end only: the start says nothing more.
   IF r.ended_at IS NULL AND (r.kind IN ('host_job', 'pipeline_step') OR TG_OP = 'UPDATE' AND OLD.started_at IS NOT NULL) THEN RETURN NULL; END IF;
   IF TG_OP = 'UPDATE' AND OLD.ended_at IS NOT NULL AND (OLD.state IN ('failed', 'cancelled') OR OLD.state = 'succeeded' AND OLD.started_at IS NOT NULL) THEN RETURN NULL; END IF;
   k := 'run';
   IF r.ended_at IS NULL THEN v := 'started'; o := 'running';
   ELSIF r.state = 'failed' THEN v := 'failed'; o := 'failed';
   ELSIF r.state = 'cancelled' THEN v := 'stopped'; o := 'stopped';
   ELSE v := 'finished'; o := 'ok'; END IF;
   -- A start that failed on one host is a failed copy of the run that went on (hostfault.go): no failure of the work.
   IF r.data ? 'hostFaultOf' THEN v := 'start failed, moved on'; o := 'info';
   ELSIF r.started_at IS NULL AND r.kind <> 'host_job' THEN v := v || ' before its start'; END IF;
   -- A host job is named by who started it (Fleet, a run or a person), a pipeline by the outside session that did; directed_by
   -- is only whose rights it has.
   subj := 'execution:' || r.id; act := coalesce(r.bot_id, r.harness, r.system_actor, CASE r.kind WHEN 'host_job' THEN r.data->'startedBy'->>0 WHEN 'pipeline_run' THEN r.data->>'actingSession' END, r.directed_by);
   sid := r.session_id; hid := r.host_id; bid := r.bot_id; xid := r.experiment_id;
   det := jsonb_strip_nulls(jsonb_build_object('executionKind', r.kind, 'harness', r.harness, 'model', r.model, 'startedAt', r.started_at, 'problem', r.problem));
  END IF;
 ELSIF TG_TABLE_NAME = 'task' THEN
  IF TG_OP = 'UPDATE' AND OLD.state = r.state THEN RETURN NULL; END IF;
  k := 'task'; sec := 'work'; subj := 'task:' || r.id; tid := r.id; gk := subj;
  IF TG_OP = 'INSERT' THEN v := 'created'; o := 'info'; act := coalesce(r.created_by, r.requested_by); sid := r.created_by_session_id;
  ELSE v := r.state::text;
   o := CASE r.state WHEN 'completed' THEN 'ok' WHEN 'failed' THEN 'failed' WHEN 'cancelled' THEN 'stopped' WHEN 'paused' THEN 'stopped' WHEN 'waiting' THEN 'waiting' WHEN 'in_progress' THEN 'running' ELSE 'info' END;
   det := jsonb_build_object('from', OLD.state);
  END IF;
  -- The task forgets why it stood still when it moves on; the entry keeps it.
  IF r.state IN ('paused', 'cancelled') THEN
   det := coalesce(det, '{}') || jsonb_build_object('reason', coalesce(nullif(r.hold_reason, ''), 'no reason given'), 'held', r.pause_reason IS NOT DISTINCT FROM 'held');
  END IF;
 ELSIF TG_TABLE_NAME = 'question' THEN
  -- Owner authority stays on the question. Work history is visible to the project.
  IF r.data ? 'deliveryAuthority' THEN RETURN NULL; END IF;
  IF TG_OP = 'UPDATE' AND OLD.state = r.state THEN RETURN NULL; END IF;
  k := 'question'; subj := 'question:' || r.id; gk := subj; tid := r.task_id; sid := r.session_id;
  -- A coordinator problem question (a cause: stuck run, no host, failing resource) is system upkeep, one per run or
  -- host: it groups by its rule, so a sweep that opens or withdraws fifty is one entry with ×50. Its cause is in data
  -- at insert (problems.go sets the column after).
  IF coalesce(r.cause, r.data->>'cause') IS NOT NULL THEN
   sec := 'system';
   -- A withdrawn card raised without a task of its own (a work stall) belongs to its problem's task history.
   IF tid IS NULL AND r.state = 'withdrawn' THEN
    SELECT p.data->>'taskId' INTO tid FROM problem p WHERE p.cause = coalesce(r.cause, r.data->>'cause') AND p.data ? 'taskId' LIMIT 1;
   END IF;
   gk := 'cause:' || coalesce(r.data->>'rule', regexp_replace(coalesce(r.cause, r.data->>'cause'), ':[^:]*[0-9][^:]*', ':*', 'g'));
  ELSE sec := 'work'; END IF;
  IF TG_OP = 'INSERT' THEN v := 'asked'; o := 'waiting'; act := r.asked_by;
  ELSE v := r.state::text; o := CASE WHEN r.state = 'answered' THEN 'ok' WHEN r.state = 'open' THEN 'waiting' ELSE 'stopped' END; act := r.answered_by;
   det := jsonb_strip_nulls(jsonb_build_object('answer', left(r.answer, 2000), 'reason', left(r.data->'withdrawal'->>'reason', 2000)));
  END IF;
 ELSIF TG_TABLE_NAME = 'experiment' THEN
  IF TG_OP = 'UPDATE' AND OLD.state = r.state AND OLD.decision IS NOT DISTINCT FROM r.decision THEN RETURN NULL; END IF;
  k := 'lab'; sec := 'lab'; subj := 'experiment:' || r.id; gk := subj; xid := r.id;
  -- What Fleet itself creates is Fleet's act (signedMove); requested_by is only whose rights the trials have.
  IF TG_OP = 'INSERT' THEN v := 'created'; o := 'info'; act := CASE WHEN current_setting('fleet.actor', true) = 'fleet' THEN 'fleet' ELSE r.requested_by END;
  ELSIF OLD.decision IS DISTINCT FROM r.decision AND r.decision IS NOT NULL AND r.decision <> 'pending' THEN v := 'decided'; o := 'ok'; act := r.decided_by;
  ELSE v := r.state::text; o := CASE r.state WHEN 'done' THEN CASE WHEN r.decision = 'pending' THEN 'waiting' ELSE 'ok' END WHEN 'running' THEN 'running' ELSE 'stopped' END;
  END IF;
  det := jsonb_strip_nulls(jsonb_build_object('labGroup', r.lab_group, 'decision', r.decision));
 ELSIF TG_TABLE_NAME = 'route_decision' THEN
  -- Where placement put a run, or that it found no place. host_id of the row is the host that asked, not the chosen one.
  k := 'run'; o := 'info'; act := 'fleet'; subj := 'execution:' || r.execution_id; gk := 'route_decision:' || r.id;
  IF r.winner IS NULL THEN v := 'not placed'; o := 'waiting'; ELSE v := 'placed'; END IF; hid := r.winner->>'host';
 ELSIF TG_TABLE_NAME = 'message' THEN
  -- Who wrote in which conversation. The text stays in message: history_view reads its first line in the reader's own scope.
  k := 'conversation'; v := 'wrote'; o := 'info'; subj := 'message:' || r.id; gk := subj; sid := r.session_id;
 ELSIF TG_TABLE_NAME = 'audit_log' THEN
  -- A person's own preferences (pins, widths, panels) are not history.
  IF r.target = 'person:' || coalesce(r.actor, '') THEN RETURN NULL; END IF;
  -- Only operator-facing semantic changes project into History. The audit keeps every source row.
  namespace := split_part(r.target, ':', 1);
  k := CASE
   WHEN namespace = 'task' AND (r.field IN ('designImpactReduction', 'live_check_attached', 'edited', 'holdReason', 'dependency', 'acceptance_refused') OR r.field = 'review-replan' AND coalesce(r.value->>'Applied', '') = 'true') THEN 'task'
   WHEN r.target LIKE 'publishing:%' AND r.field IN ('publish_draft', 'mark_ready', 'record_code_review', 'request_merge', 'cancel_merge_request') THEN 'delivery'
   -- An admission is stored twice; the row of its command is the entry.
   WHEN namespace = 'publishing-merge' AND r.field IN ('merge_admitted', 'merge_refused') THEN 'delivery'
   WHEN namespace IN ('outside-merge', 'review-verdict') THEN 'delivery'
   WHEN r.target ~ '^problem:P-[0-9]+$' AND r.field IN ('open', 'close') THEN 'problem'
   WHEN namespace = 'session' AND r.field = 'archivedAt' THEN 'conversation'
   WHEN r.target LIKE 'host:%' AND r.field IN ('release', 'update') THEN 'release'
   WHEN r.target = 'people' OR namespace IN ('person', 'person-group', 'access-grant', 'access-server', 'service-grant', 'telegram-person', 'connection-key', 'agent-connection')
     OR (namespace = 'project-app' AND r.field IN ('state', 'key')) OR (namespace = 'account' AND r.field = 'holder') THEN 'access'
   WHEN namespace IN ('definition', 'project', 'trigger', 'connection', 'budget', 'deleted-account', 'deleted-connection', 'apps-edge')
     OR (namespace = 'project-app' AND r.field = 'settings')
     OR (namespace = 'host' AND r.field IN ('intake', 'paused', 'autoUpdate', 'harnesses', 'maxConcurrent', 'state'))
     OR (namespace = 'bot' AND r.field IN ('settingsRevision', 'paused', 'identity', 'avatar'))
     OR (namespace = 'account' AND r.field IN ('intake', 'plan', 'comment', 'switchPct', 'planWeight', 'lowPct', 'take', 'preference', 'billing', 'monthlyFeeUsd'))
     OR (namespace = 'telegram-room' AND r.field = 'projectHint')
     OR r.target = 'installation:balancing' THEN 'settings'
  END;
  IF k IS NULL THEN RETURN NULL; END IF;
  IF k = 'release' THEN hid := substr(r.target, length('host:') + 1); END IF;
  IF k = 'task' THEN tid := substr(r.target, length('task:') + 1); END IF;
  v := 'changed'; o := CASE WHEN namespace = 'access-grant' AND r.value = '"failed"' THEN 'failed' ELSE 'info' END; sec := CASE WHEN k = 'task' THEN 'work' ELSE 'system' END;
  subj := r.target; act := r.actor; hold := r.holder; gk := r.target || ':' || r.field || CASE WHEN r.field = 'live_check_attached' THEN ':' || r.id ELSE '' END;
  det := jsonb_strip_nulls(jsonb_build_object('field', r.field, 'previous', CASE WHEN length(r.previous::text) <= 2000 THEN r.previous END,
   -- A forge's record is long; its row needs the change it is about.
   'value', CASE WHEN namespace = 'publishing' THEN jsonb_build_object('number', r.value->'number', 'title', left(r.value->>'title', 300))
     WHEN r.field = 'review-replan' THEN jsonb_build_object('Change', left(r.value->>'Change', 500), 'Dropped', r.value->'Dropped', 'DroppedTotal', r.value->'DroppedTotal', 'FollowUps', r.value->'FollowUps')
     WHEN length(r.value::text) <= 2000 THEN r.value END));
  IF k = 'task' THEN
   v := CASE r.field WHEN 'edited' THEN 'edited' WHEN 'holdReason' THEN 'reason changed' WHEN 'dependency' THEN 'dependency changed'
     WHEN 'acceptance_refused' THEN 'acceptance refused' ELSE v END;
   IF r.field = 'acceptance_refused' THEN o := 'stopped'; END IF;
   IF v <> 'changed' THEN
    det := det || jsonb_strip_nulls(jsonb_build_object('reason', left(nullif(CASE WHEN r.field = 'holdReason' THEN r.value #>> '{}' ELSE r.payload->>'reason' END, ''), 2000)));
   END IF;
  ELSIF k = 'conversation' THEN
   sid := substr(r.target, length('session:') + 1);
   v := CASE WHEN coalesce(r.value, 'null') = 'null' THEN 'opened again' ELSE 'archived' END;
   det := jsonb_strip_nulls(jsonb_build_object('reason', left(r.payload->>'reason', 2000)));
  ELSIF k = 'problem' THEN
   v := CASE WHEN r.field = 'close' THEN 'closed' WHEN r.value = '"back"' THEN 'returned' ELSE 'opened' END;
   o := CASE WHEN r.field = 'close' THEN 'ok' ELSE 'waiting' END;
  ELSIF k = 'release' AND r.field = 'update' THEN
   -- An update that did not succeed: a rolled back one is stored as failed, one that did not run as error.
   v := CASE r.value->>'state' WHEN 'error' THEN 'failed' WHEN 'failed' THEN 'rolled back' ELSE r.value->>'state' END;
   o := CASE v WHEN 'held' THEN 'stopped' ELSE 'failed' END;
   det := det || jsonb_strip_nulls(jsonb_build_object('reason', left(nullif(r.payload->>'reason', ''), 2000)));
  ELSIF namespace = 'outside-merge' THEN
   -- Fleet saw the merge; its author on GitHub made it.
   v := 'merged'; o := 'ok'; act := 'github:' || coalesce(r.value->>'author', '');
   det := jsonb_strip_nulls(jsonb_build_object('harness', nullif(r.value->>'agent', '')));
  ELSIF namespace = 'publishing-merge' THEN
   v := CASE WHEN r.field = 'merge_refused' THEN 'merge refused' ELSE 'merge admitted' END;
   o := CASE WHEN r.field = 'merge_refused' THEN 'failed' ELSE 'info' END; tid := r.payload->>'taskId';
  ELSIF namespace = 'review-verdict' THEN
   -- The reviewer's judgement of the work. A Fail is no fault of Fleet or of the run, so it is not a failed entry.
   v := CASE WHEN r.value = '"pass"' THEN 'review passed' ELSE 'review failed' END;
   o := CASE WHEN r.value = '"pass"' THEN 'ok' ELSE 'stopped' END;
   act := 'execution:' || substr(r.target, length('review-verdict:') + 1); tid := r.payload->>'taskId';
   det := jsonb_strip_nulls(jsonb_build_object('reason', r.payload->>'reason'));
  END IF;
 ELSE RETURN NULL; END IF;
 -- What an outside session does in its person's name is that session's act; the row itself keeps the person. A call's own
 -- entry names the session in its detail and keeps the person as its actor.
 IF TG_TABLE_NAME <> 'execution' AND act LIKE '%@%' AND current_setting('fleet.actor', true) LIKE 'agent-connection:%' THEN act := current_setting('fleet.actor', true); END IF;
 PERFORM set_config('fleet.project_ids', '*', true);
 BEGIN
  IF checkout_finished THEN
   IF NOT EXISTS (SELECT FROM command c WHERE c.execution_id = r.id AND c.project_id = pid AND c.host_id = hid
                  AND c.kind = 'prepare-checkout' AND c.status = 'completed' AND c.tombstoned_at IS NULL) THEN
    PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true); RETURN NULL;
   END IF;
  ELSIF TG_TABLE_NAME = 'execution' THEN
   IF r.kind = 'host_job' THEN
    -- A readiness check is asked again and again for the same host and project, so it is no entry.
    SELECT c.kind INTO job FROM command c WHERE c.execution_id = r.id LIMIT 1;
    IF job = 'readiness' THEN PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true); RETURN NULL; END IF;
   END IF;
   SELECT t.id, coalesce(nullif(nullif(s.title, ''), 'Conversation'), s.code) INTO tid, ttl
   FROM session s
   LEFT JOIN task t ON t.id = s.task_id AND t.project_id IS NOT DISTINCT FROM r.project_id
   WHERE s.id = sid AND s.project_id IS NOT DISTINCT FROM r.project_id;
   tid := coalesce(r.task_id, tid, CASE WHEN r.kind = 'tool_run' AND r.data ? 'agentConnectionId' THEN r.data->>'hubTaskId' END);
   sec := CASE WHEN xid IS NOT NULL THEN 'lab' WHEN r.kind = 'host_job' AND tid IS NULL THEN 'system' ELSE 'work' END;
   -- A trial of an experiment that Fleet itself created is Fleet's too; directed_by is only whose rights it has.
   IF xid IS NOT NULL AND act = r.directed_by AND (SELECT a.actor FROM activity a WHERE a.experiment_id = xid AND a.kind = 'lab' AND a.verb = 'created' ORDER BY a.seq LIMIT 1) = 'fleet' THEN act := 'fleet'; END IF;
   gk := CASE WHEN r.kind = 'tool_run' AND r.data ? 'agentConnectionId' OR r.data ? 'hostFaultOf' THEN subj
     ELSE coalesce('task:' || tid, 'experiment:' || xid, CASE WHEN r.kind = 'host_job' THEN 'host_job:' || coalesce(hid, '') END, 'session:' || sid, subj) END;
   ttl := coalesce((SELECT coalesce(t.code || ' ', '') || t.title FROM task t WHERE t.id = tid), (SELECT coalesce(x.title, x.lab_group, x.goal, x.kind::text) || ' trial' FROM experiment x WHERE x.id = xid), ttl, '');
   -- A run with no task, experiment or conversation name is named by what ran it.
   IF r.kind = 'pipeline_step' THEN
    ttl := coalesce(r.pipeline_id, 'Pipeline') || ' step ' || coalesce(r.data->>'id', '');
    gk := ttl;
   ELSIF ttl = '' THEN ttl := CASE r.kind WHEN 'host_job' THEN coalesce(upper(left(job, 1)) || replace(substr(job, 2), '-', ' '), 'Host job') WHEN 'pipeline_run' THEN coalesce(r.pipeline_id, 'Pipeline') || ' run' WHEN 'tool_run' THEN coalesce(r.data->>'tool', 'Tool') || ' call' ELSE coalesce(r.harness, 'Agent') || ' run' END; END IF;
  ELSIF TG_TABLE_NAME = 'task' THEN ttl := coalesce(r.code || ' ', '') || r.title;
  ELSIF TG_TABLE_NAME = 'question' THEN ttl := r.text;
  ELSIF TG_TABLE_NAME = 'experiment' THEN ttl := coalesce(r.title, r.lab_group, r.goal, r.kind::text);
  ELSIF k = 'task' THEN
   SELECT coalesce(t.code || ' ', '') || t.title INTO ttl FROM task t WHERE t.id = tid;
   IF r.field = 'dependency' THEN
    det := det || jsonb_strip_nulls(jsonb_build_object(
     'from', (SELECT t.code FROM task t WHERE t.id = r.previous #>> '{}' AND t.project_id IS NOT DISTINCT FROM r.project_id),
     'to', (SELECT t.code FROM task t WHERE t.id = r.value #>> '{}' AND t.project_id IS NOT DISTINCT FROM r.project_id)));
   END IF;
  ELSIF TG_TABLE_NAME = 'route_decision' THEN
   -- A start that waits is one entry, once it has waited two minutes (dispatch.go startWaitShown). Its start or end is the next.
   IF r.winner IS NULL AND NOT EXISTS (SELECT 1 FROM execution x WHERE x.id = r.execution_id AND (x.data->'startWaitTold' = 'true' OR x.state IN ('failed', 'cancelled'))) THEN
    PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true); RETURN NULL;
   END IF;
   -- The sentence is the one the run has at this moment; a reader limited to projects gets none (historyView). A placed run
   -- has a reason only where placement stored one.
   SELECT x.session_id, x.experiment_id, t.id, CASE WHEN x.experiment_id IS NULL THEN 'work' ELSE 'lab' END,
     coalesce(coalesce(t.code || ' ', '') || t.title, coalesce(e.title, e.lab_group, e.goal, e.kind::text) || ' trial', nullif(nullif(s.title, ''), 'Conversation'), s.code, coalesce(x.harness, 'Agent') || ' run'),
     jsonb_strip_nulls(jsonb_build_object('harness', r.winner->>'harness', 'model', r.winner->>'model', 'waitCode', CASE WHEN r.winner IS NULL THEN x.data #>> '{dispatchPlacementWait,code}' END, 'reason', left(CASE
      WHEN r.winner IS NOT NULL THEN coalesce(r.winner->'move'->>'reason', r.winner->'review'->>'reason', CASE WHEN r.winner->>'reason' = 'observed-cpu-headroom' THEN 'more free processor capacity there' END)
      WHEN x.state IN ('failed', 'cancelled') THEN coalesce(x.data->>'stopDetail', x.problem) ELSE x.data->>'waitDetail' END, 2000)))
   INTO sid, xid, tid, sec, ttl, det
   FROM execution x LEFT JOIN session s ON s.id = x.session_id LEFT JOIN experiment e ON e.id = x.experiment_id
   LEFT JOIN task t ON t.id = CASE WHEN x.task_id IS NOT NULL THEN x.task_id ELSE s.task_id END AND t.project_id IS NOT DISTINCT FROM r.project_id
   WHERE x.id = r.execution_id;
  ELSIF TG_TABLE_NAME = 'message' THEN
   -- The run or the session that wrote it is named, as in the conversation (senderOf, signature.go). A message that a running
   -- turn took names its writer itself.
   SELECT x.experiment_id, coalesce(x.data->>'actingSession', CASE WHEN x.data->'startedBy'->>0 = 'fleet:task' THEN 'fleet' END, x.data->>'traceActor') INTO xid, act
   FROM execution x WHERE x.id = r.execution_id;
   act := CASE WHEN r.payload ? 'writer' THEN r.payload->>'writer' WHEN lower(r.sent_by) = 'fleet' THEN 'fleet' WHEN act = 'fleet' OR act LIKE 'execution:%' OR act LIKE 'agent-connection:%' THEN act ELSE r.sent_by END;
   sec := CASE WHEN xid IS NULL THEN 'work' ELSE 'lab' END;
   SELECT t.id, coalesce(nullif(nullif(s.title, ''), 'Conversation'), s.code) INTO tid, ttl
   FROM session s LEFT JOIN execution x ON x.id = r.execution_id
   LEFT JOIN task t ON t.id = coalesce(x.task_id, s.task_id) AND t.project_id IS NOT DISTINCT FROM r.project_id WHERE s.id = sid;
  ELSIF k = 'conversation' THEN
   -- The audit row names no project; the conversation does.
   SELECT s.project_id, t.id, coalesce(nullif(nullif(s.title, ''), 'Conversation'), s.code) INTO pid, tid, ttl
   FROM session s LEFT JOIN task t ON t.id = s.task_id AND t.project_id IS NOT DISTINCT FROM s.project_id WHERE s.id = sid;
  ELSIF k = 'problem' THEN
   -- A project reader sees why a hand-over waits only in the short form (visibleHandoffStall), so the entry leaves it out.
   SELECT t.id, substr(r.target, length('problem:') + 1) || ' ' || CASE WHEN p.data->>'stallKind' = 'handoff' AND p.data->>'reason' <> ''
     THEN replace(p.text, p.data->>'reason', 'the hand-over waits.') ELSE p.text END INTO tid, ttl
   FROM problem p LEFT JOIN task t ON t.id = coalesce(p.data->>'taskId', CASE WHEN p.target_kind = 'task' THEN p.target_id END)
     AND t.project_id IS NOT DISTINCT FROM r.project_id
   WHERE p.seq = substr(r.target, length('problem:P-') + 1)::bigint;
  ELSIF namespace = 'publishing-merge' THEN
   SELECT t.id, coalesce(t.code || ' ', '') || t.title INTO tid, ttl FROM task t WHERE t.id = tid AND t.project_id IS NOT DISTINCT FROM r.project_id;
   ttl := coalesce(nullif(concat_ws(' · ', ttl, r.payload->>'change'), ''), 'Merge');
  ELSIF namespace = 'review-verdict' THEN
   SELECT t.id, x.session_id, x.experiment_id, CASE WHEN x.experiment_id IS NULL THEN sec ELSE 'lab' END,
     coalesce(coalesce(t.code || ' ', '') || t.title, nullif(nullif(s.title, ''), 'Conversation'), s.code, 'A change') INTO tid, sid, xid, sec, ttl
   FROM execution x LEFT JOIN session s ON s.id = x.session_id LEFT JOIN task t ON t.id = tid AND t.project_id IS NOT DISTINCT FROM r.project_id
   WHERE x.id = substr(r.target, length('review-verdict:') + 1);
  ELSIF namespace = 'outside-merge' THEN ttl := concat_ws(' · ', nullif(r.value->>'title', ''), r.payload->>'change');
  ELSIF k = 'release' AND r.field = 'update' THEN ttl := 'Update to ' || coalesce(r.value->>'version', '');
  ELSE ttl := r.target || ' ' || r.field; END IF;
  INSERT INTO activity (at, kind, verb, outcome, section, subject, title, actor, project_id, task_id, session_id, host_id, bot_id, experiment_id, holder, group_key, detail)
  VALUES (coalesce(event_at, clock_timestamp()), k, v, o, sec, subj, left(coalesce(ttl, ''), 300), coalesce(act, nullif(current_setting('fleet.actor', true), ''), nullif(current_setting('fleet.person', true), '')),
   pid, tid, sid, hid, bid, xid, hold, gk, det);
 EXCEPTION WHEN OTHERS THEN
  PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true); RAISE;
 END;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN NULL;
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_append_only()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$ BEGIN RAISE EXCEPTION '% rows are append-only', TG_TABLE_NAME; END $function$;

CREATE OR REPLACE FUNCTION public.fleet_artifact_change()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$ DECLARE r record; k text; i text; t text; s text; h text; p text; BEGIN IF TG_OP = 'DELETE' THEN r := OLD; ELSE r := NEW; END IF; IF TG_TABLE_NAME = 'store' THEN IF TG_OP = 'UPDATE' AND (to_jsonb(OLD) - 'observed_at' - 'updated_at') IS NOT DISTINCT FROM (to_jsonb(NEW) - 'observed_at' - 'updated_at') THEN RETURN NULL; END IF; k := 'host'; i := r.host_id; h := r.host_id; ELSE IF TG_TABLE_NAME = 'artifact_copy' THEN IF TG_OP = 'UPDATE' AND (to_jsonb(OLD) - 'lease_expires_at' - 'updated_at') IS NOT DISTINCT FROM (to_jsonb(NEW) - 'lease_expires_at' - 'updated_at') THEN RETURN NULL; END IF; i := r.artifact_id; ELSE i := r.id; END IF; k := 'artifact'; p := r.project_id; SELECT coalesce(a.task_id, e.task_id), coalesce(a.session_id, e.session_id) INTO t, s FROM artifact a LEFT JOIN execution e ON e.id = a.execution_id WHERE a.id = i; IF TG_TABLE_NAME = 'artifact' THEN s := coalesce(s, r.session_id); END IF; END IF; INSERT INTO change(kind, id, task_id, session_id, host_id, project_id, op) VALUES (k, i, t, s, h, p, left(TG_OP, 1)); PERFORM fleet_enqueue_wake('fleet_change', ''); RETURN NULL; END $function$;

CREATE OR REPLACE FUNCTION public.fleet_billing_basis(aid text, conn_name text)
 RETURNS text
 LANGUAGE plpgsql
 STABLE SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
-- How a run or call is paid: the stored mark of its connection, else of its subscription, in the words of
-- execution_totals.billing_basis. Read once, when its totals are first written; a later change of the mark leaves it.
DECLARE prev text := current_setting('fleet.project_ids', true); mark text;
BEGIN
 PERFORM set_config('fleet.project_ids', '*', true);
 BEGIN
  SELECT coalesce((SELECT c.payload->>'billing' FROM api_connection c WHERE c.id = 'connection:' || conn_name),
   (SELECT c.payload->>'billing' FROM api_connection c WHERE c.id = aid),
   (SELECT a.payload->>'billing' FROM managed_account a WHERE a.id = aid)) INTO mark;
 EXCEPTION WHEN OTHERS THEN
  PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true); RAISE;
 END;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN CASE mark WHEN 'subscription' THEN 'subscription' WHEN 'per_use' THEN 'metered' ELSE 'unavailable' END;
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_change()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$ DECLARE r record; k text; i text; t text; s text; h text; w text; ek text; st text; signal text; task_signal text; work_state text; work_observation observation; work jsonb; spend text; ep text; BEGIN IF TG_OP = 'DELETE' THEN r := OLD; ELSE r := NEW; END IF; IF TG_OP = 'UPDATE' THEN
 IF TG_TABLE_NAME = 'event' THEN
  IF OLD.frame_digest IS NULL AND NEW.frame_digest IS NOT NULL THEN RETURN NULL; END IF;
 ELSIF TG_TABLE_NAME = 'command' THEN
  IF OLD.payload_refs IS NULL AND NEW.payload_refs IS NOT NULL AND OLD.updated_at = NEW.updated_at THEN RETURN NULL; END IF;
 END IF;
END IF;
 -- Use the committed row versions. Reading the latest row during replay would
 -- mistake a later write for what an earlier event changed.
 IF TG_TABLE_NAME IN ('task_derived', 'task_dependency') THEN
  spend := 'none';
 ELSIF TG_OP = 'INSERT' AND TG_TABLE_NAME = 'task' THEN
  IF NEW.created_by_execution_id IS NULL AND NEW.created_by_session_id IS NULL THEN
   spend := 'task:' || NEW.id;
  END IF;
 ELSIF TG_OP = 'INSERT' AND TG_TABLE_NAME IN ('session', 'execution') THEN
  -- A direct session or run of an independent task cannot enter another task's
  -- lineage. Leave legacy session attachments, reviews and delegated work broad.
  IF TG_TABLE_NAME = 'session' THEN
   IF NEW.parent_execution_id IS NULL THEN spend := 'task-root'; END IF;
  ELSIF NEW.kind = 'agent_run' AND NEW.parent_execution_id IS NULL
    AND NEW.delegation IS NULL AND NEW.review_task_id IS NULL
    AND (NEW.session_id IS NULL OR EXISTS (
      SELECT 1 FROM session s WHERE s.id = NEW.session_id AND s.task_id = NEW.task_id AND s.parent_execution_id IS NULL
    )) THEN
   spend := 'task-root';
  END IF;
  IF spend = 'task-root' THEN
   SELECT 'task:' || t.id INTO spend FROM task t WHERE t.id = NEW.task_id AND t.project_id = NEW.project_id
     AND t.created_by_execution_id IS NULL AND t.created_by_session_id IS NULL;
  END IF;
 ELSIF TG_OP = 'UPDATE' THEN
  IF TG_TABLE_NAME = 'task' THEN
   IF (OLD.id, OLD.project_id, OLD.tombstoned_at, OLD.created_by_execution_id, OLD.created_by_session_id)
      IS NOT DISTINCT FROM (NEW.id, NEW.project_id, NEW.tombstoned_at, NEW.created_by_execution_id, NEW.created_by_session_id) THEN
    spend := 'none';
   END IF;
  ELSIF TG_TABLE_NAME = 'session' THEN
   IF (OLD.id, OLD.project_id, OLD.tombstoned_at, OLD.actor, OLD.directed_by, OLD.director_access_revoked_at,
       OLD.task_id, OLD.parent_execution_id, OLD.created_by_execution_id, OLD.created_by_session_id)
      IS NOT DISTINCT FROM
      (NEW.id, NEW.project_id, NEW.tombstoned_at, NEW.actor, NEW.directed_by, NEW.director_access_revoked_at,
       NEW.task_id, NEW.parent_execution_id, NEW.created_by_execution_id, NEW.created_by_session_id) THEN
    spend := 'none';
   END IF;
  ELSIF TG_TABLE_NAME = 'execution' THEN
   IF (OLD.id, OLD.seq, OLD.kind, OLD.project_id, OLD.tombstoned_at, OLD.directed_by, OLD.data ? 'directorAccessRevokedAt',
       OLD.task_id, OLD.session_id, OLD.parent_execution_id, OLD.delegation, OLD.review_task_id, OLD.system_actor)
      IS NOT DISTINCT FROM
      (NEW.id, NEW.seq, NEW.kind, NEW.project_id, NEW.tombstoned_at, NEW.directed_by, NEW.data ? 'directorAccessRevokedAt',
       NEW.task_id, NEW.session_id, NEW.parent_execution_id, NEW.delegation, NEW.review_task_id, NEW.system_actor) THEN
    -- Legacy leaves without a start can still price at their last observation.
    IF NOT fleet_spend_execution_changed(OLD, NEW)
       AND (OLD.ended_at, OLD.data->>'startedAt') IS NOT DISTINCT FROM (NEW.ended_at, NEW.data->>'startedAt')
       AND (NEW.started_at IS NOT NULL OR NEW.ended_at IS NOT NULL OR OLD.last_seen_at IS NOT DISTINCT FROM NEW.last_seen_at) THEN
     spend := 'none';
    ELSE
     spend := 'leaf';
    END IF;
   END IF;
  END IF;
 END IF;
 IF TG_TABLE_NAME = 'audit_log' THEN k := 'setting-change'; i := r.id; w := r.holder; st := nullif(r.target, ''); ELSIF TG_TABLE_NAME IN ('project_recommendation', 'project_recommendation_by_capability') THEN k := 'project-recommendation'; i := r.id; ELSIF TG_TABLE_NAME IN ('delivery_state', 'delivery_pr', 'delivery_run', 'delivery_release', 'delivery_check') THEN IF TG_OP = 'UPDATE' AND (to_jsonb(OLD) - '{updated_at,attempts,next_attempt_at,last_error}'::text[]) = (to_jsonb(NEW) - '{updated_at,attempts,next_attempt_at,last_error}'::text[]) THEN RETURN NULL; END IF; k := 'delivery'; i := r.id; ELSIF TG_TABLE_NAME = 'host_observation' THEN IF TG_OP = 'UPDATE' AND (to_jsonb(OLD) - '{last_seen_at,updated_at}'::text[]) = (to_jsonb(NEW) - '{last_seen_at,updated_at}'::text[]) THEN RETURN NULL; END IF; k := 'host'; i := r.id; h := r.id; ELSIF TG_TABLE_NAME = 'host_diagnosis' THEN IF TG_OP = 'UPDATE' AND OLD.reported_at IS NOT DISTINCT FROM NEW.reported_at THEN RETURN NULL; END IF; k := 'host'; i := r.host_id; h := r.host_id; ELSIF TG_TABLE_NAME IN ('managed_account', 'api_connection') THEN k := replace(TG_TABLE_NAME, '_', '-'); i := r.id; w := r.holder; ELSIF TG_TABLE_NAME = 'connection_key' THEN k := 'connection-key'; i := r.id; ELSIF TG_TABLE_NAME IN ('access_grant', 'access_server') THEN k := replace(TG_TABLE_NAME, '_', '-'); i := r.id; ELSIF TG_TABLE_NAME = 'project_app' THEN k := 'project-app'; i := r.id; ELSIF TG_TABLE_NAME = 'session' THEN k := 'session'; i := r.id; s := r.id; ELSIF TG_TABLE_NAME IN ('message', 'event') THEN k := 'event'; i := r.id; s := r.session_id; ELSIF TG_TABLE_NAME = 'command' THEN k := 'command'; i := r.id; h := r.host_id; s := r.session_id; ELSIF TG_TABLE_NAME = 'task' THEN k := 'task'; i := r.id; t := r.id;
 task_signal := '';
 IF TG_OP = 'INSERT' OR (TG_OP = 'UPDATE' AND
   (NEW.state, NEW.pause_reason, NEW.wait_reason) IS DISTINCT FROM (OLD.state, OLD.pause_reason, OLD.wait_reason)) THEN
  task_signal := CASE WHEN NEW.pause_reason = 'held' THEN 'held' ELSE NEW.state::text END;
 END IF;
 -- Subscriptions read the state, cause and owner observed here, never the current row (signals.go).
 IF TG_OP = 'INSERT' OR (TG_OP = 'UPDATE' AND
   (NEW.state, NEW.pause_reason, NEW.wait_reason, NEW.directed_by) IS DISTINCT FROM (OLD.state, OLD.pause_reason, OLD.wait_reason, OLD.directed_by)) THEN
  work_state := CASE WHEN NEW.pause_reason = 'held' THEN 'held' ELSE NEW.state::text END;
  work := jsonb_build_object('cause', coalesce(NEW.pause_reason, NEW.wait_reason), 'owner', coalesce(NEW.directed_by, NEW.created_by));
 END IF;
 ELSIF TG_TABLE_NAME IN ('task_derived', 'task_dependency') THEN k := 'task'; i := r.task_id; t := r.task_id; task_signal := ''; ELSIF TG_TABLE_NAME = 'execution' THEN IF r.kind = 'tool_run' THEN RETURN NULL; END IF; k := 'execution'; i := r.id; t := r.task_id; s := r.session_id; h := r.host_id;
 IF TG_OP = 'DELETE' THEN
  signal := '';
 ELSE
  IF TG_OP = 'INSERT' OR (NEW.state, NEW.observation, NEW.problem, NEW.directed_by) IS DISTINCT FROM (OLD.state, OLD.observation, OLD.problem, OLD.directed_by)
    OR (NEW.state = 'preparing' AND NEW.wait_reason IS DISTINCT FROM OLD.wait_reason) THEN
   work_state := NEW.state::text;
   work_observation := NEW.observation;
   work := jsonb_build_object('cause', coalesce(NEW.problem, CASE WHEN NEW.state = 'preparing' THEN NEW.wait_reason END), 'owner', NEW.directed_by);
  END IF;
  signal := fleet_execution_watch_signal(NEW.state, NEW.observation, NEW.problem);
  IF TG_OP = 'UPDATE' AND signal = fleet_execution_watch_signal(OLD.state, OLD.observation, OLD.problem) THEN
   signal := '';
  END IF;
 END IF;
 ELSIF TG_TABLE_NAME = 'execution_totals' THEN SELECT e.kind::text, e.task_id, e.session_id, e.host_id, e.project_id INTO ek, t, s, h, ep FROM execution e WHERE e.id = r.execution_id;
 IF ek = 'tool_run' THEN RETURN NULL; END IF;
 k := 'execution'; i := r.execution_id; signal := '';
 IF TG_OP <> 'UPDATE' AND ek IS NOT NULL AND ep IS NOT DISTINCT FROM r.project_id THEN
  spend := 'leaf';
 ELSIF TG_OP = 'UPDATE' AND ek IS NOT NULL AND ep IS NOT DISTINCT FROM NEW.project_id
    AND (OLD.execution_id, OLD.project_id, OLD.directed_by) IS NOT DISTINCT FROM (NEW.execution_id, NEW.project_id, NEW.directed_by) THEN
  IF NOT fleet_spend_totals_changed(OLD, NEW) THEN
   spend := 'none';
  ELSE
   spend := 'leaf';
  END IF;
 END IF; ELSIF TG_TABLE_NAME = 'question' THEN k := 'question'; i := r.id; t := r.task_id; s := r.session_id;
 -- A direct human addressee can read the question even without a grant on its project.
 IF NOT (r.data ? 'deliveryAuthority') AND coalesce(r.addressed_to, '') NOT LIKE 'bot:%' THEN
  w := nullif(r.addressed_to, '');
 END IF; ELSIF TG_TABLE_NAME = 'experiment' THEN k := 'experiment'; i := r.id; ELSIF TG_TABLE_NAME = 'score' THEN k := 'score'; i := r.id; ELSIF TG_TABLE_NAME = 'definition' THEN k := 'definition'; i := r.kind || '/' || r.id; ELSIF TG_TABLE_NAME = 'bot' THEN k := 'bot'; i := r.id; ELSIF TG_TABLE_NAME = 'bot_task' THEN k := 'bot'; i := r.bot_id; t := r.task_id; s := r.session_id; ELSIF TG_TABLE_NAME = 'watch' THEN k := 'watch'; i := r.id; s := r.session_id; ELSIF TG_TABLE_NAME = 'trigger' THEN k := 'trigger'; i := r.id; s := r.session_id; ELSIF TG_TABLE_NAME = 'trigger_log' THEN k := 'trigger'; i := r.trigger_id; ELSIF TG_TABLE_NAME = 'activity' THEN k := 'activity'; i := r.seq::text; t := r.task_id; s := r.session_id; h := r.host_id; ELSIF TG_TABLE_NAME = 'problem' THEN
 IF TG_OP = 'UPDATE' AND (to_jsonb(OLD) - '{count,seen_at,misses,quiet_wakes,text,data,woken_at,wake_reason}'::text[]) = (to_jsonb(NEW) - '{count,seen_at,misses,quiet_wakes,text,data,woken_at,wake_reason}'::text[])
  AND NOT (NEW.rule = 'agent-run-gap' AND starts_with(NEW.cause, 'gap:run:')
   AND right(NEW.cause, length(':unobserved-edit')) = ':unobserved-edit'
   AND (OLD.data->>'class', OLD.data->>'url') IS DISTINCT FROM (NEW.data->>'class', NEW.data->>'url')) THEN RETURN NULL; END IF;
 IF TG_OP = 'INSERT' OR (TG_OP = 'UPDATE' AND
   (NEW.state, NEW.cause, NEW.owner_bot_id, NEW.held_by, NEW.given_to) IS DISTINCT FROM (OLD.state, OLD.cause, OLD.owner_bot_id, OLD.held_by, OLD.given_to)) THEN
  work_state := NEW.state;
  work := jsonb_build_object('cause', NEW.cause, 'rule', NEW.rule, 'source', NEW.source, 'episode', NEW.reopened,
   'task', CASE WHEN NEW.target_kind = 'task' THEN NEW.target_id ELSE NEW.data->>'taskId' END,
   'owner', coalesce(NEW.given_to, NEW.held_by, 'bot:' || NEW.owner_bot_id));
 END IF;
 k := 'problem'; i := r.id; ELSIF TG_TABLE_NAME IN ('work_plan', 'board_message') THEN k := 'board'; i := r.scope_kind || ':' || r.scope_id; IF r.scope_kind = 'task' THEN t := r.scope_id; ELSIF r.scope_kind = 'session' THEN s := r.scope_id; END IF; ELSE RETURN NULL; END IF; INSERT INTO change(kind, id, task_id, session_id, host_id, project_id, op, actor, holder, setting_target, execution_watch_signal, task_watch_state, work_state, work_observation, work_snapshot, spend_impact) VALUES (k, i, t, s, h, r.project_id, left(TG_OP, 1), nullif(current_setting('fleet.actor', true), ''), w, st, signal, task_signal, work_state, work_observation, work, spend); PERFORM fleet_enqueue_wake('fleet_change', ''); RETURN NULL; END $function$;

CREATE OR REPLACE FUNCTION public.fleet_conn_meta_all()
 RETURNS TABLE(id text, provider text)
 LANGUAGE plpgsql
 STABLE SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE prev text := current_setting('fleet.project_ids', true);
BEGIN
 PERFORM set_config('fleet.project_ids', '*', true);
 BEGIN
  RETURN QUERY SELECT c.id, coalesce(c.provider, c.payload->>'provider') FROM api_connection c;
 EXCEPTION WHEN OTHERS THEN
  PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true); RAISE;
 END;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_conversation_state(sid text)
 RETURNS TABLE(state text)
 LANGUAGE sql
 STABLE ROWS 1
AS $function$
 SELECT coalesce((SELECT e.state::text FROM execution e
   WHERE e.session_id = sid AND e.kind = 'agent_run'
   ORDER BY e.seq DESC LIMIT 1), 'idle');
$function$;

CREATE OR REPLACE FUNCTION public.fleet_deleted_projects()
 RETURNS text[]
 LANGUAGE sql
 STABLE
AS $function$ SELECT coalesce(array_agg(id), '{}') FROM definition WHERE kind = 'project' AND deleted_at IS NOT NULL $function$;

CREATE OR REPLACE FUNCTION public.fleet_enqueue_wake(ch text, body text)
 RETURNS void
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE old_scope text := current_setting('fleet.project_ids',true);
BEGIN
 IF ch IS NULL OR body IS NULL OR ch NOT IN ('fleet_change','fleet_work','fleet_resource_summary')
  OR octet_length(body)>=8000 OR (ch='fleet_change' AND body<>'') OR (ch='fleet_work' AND body !~ '^[a-z][a-z0-9-]*$') THEN
  RAISE EXCEPTION 'invalid wake channel or payload';
 END IF;
 PERFORM set_config('fleet.project_ids','*',true);
 INSERT INTO wake_outbox(channel,payload) VALUES(ch,body);
 PERFORM set_config('fleet.project_ids',coalesce(old_scope,''),true);
EXCEPTION WHEN OTHERS THEN
 PERFORM set_config('fleet.project_ids',coalesce(old_scope,''),true); RAISE;
END $function$;
REVOKE ALL ON FUNCTION fleet_enqueue_wake(ch text, body text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fleet_enqueue_wake(ch text, body text) TO fleet_app;

CREATE OR REPLACE FUNCTION public.fleet_entity_code()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE t text := CASE TG_TABLE_NAME WHEN 'task' THEN 'T' WHEN 'session' THEN 'C' WHEN 'artifact' THEN 'R' WHEN 'experiment' THEN 'E' WHEN 'bot' THEN 'B' ELSE 'Q' END; prev text;
BEGIN
 IF t = 'R' THEN
  IF NEW.role <> 'original' THEN
   RETURN NEW;
  END IF;
 END IF;
 IF TG_OP = 'INSERT' THEN
  prev := current_setting('fleet.project_ids', true);
  PERFORM set_config('fleet.project_ids', '*', true);
  IF t = 'C' AND EXISTS(SELECT 1 FROM session WHERE id=NEW.id) THEN NEW.code := NULL; ELSE NEW.code := fleet_issue_code(t, NEW.project_id, NEW.id); END IF;
  PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 ELSIF NEW.code IS NOT NULL AND NEW.code IS DISTINCT FROM OLD.code THEN
  RAISE EXCEPTION 'codes are issued, never written (set code to NULL to reissue)';
 ELSIF NEW.project_id IS DISTINCT FROM OLD.project_id OR NEW.code IS NULL THEN
  IF t NOT IN ('B', 'E') AND NEW.project_id IS NOT DISTINCT FROM OLD.project_id THEN
   NEW.updated_at := OLD.updated_at;
  END IF;
  NEW.code := fleet_issue_code(t, NEW.project_id, NEW.id);
  prev := current_setting('fleet.project_ids', true);
  PERFORM set_config('fleet.project_ids', '*', true);
  UPDATE entity_code SET superseded_by=NEW.code, project_id=nullif(NEW.project_id, '') WHERE entity_id=NEW.id AND type=t AND code<>NEW.code;
  PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 END IF;
 RETURN NEW;
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_execution_created()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
  -- data.createdAt of a bot run beside the run, so that the run-rate breaker does not load data (execution_created).
  IF jsonb_typeof(NEW.data->'createdAt') = 'number' THEN
    INSERT INTO execution_created AS c (execution_id, created_at) VALUES (NEW.id, to_timestamp((NEW.data->>'createdAt')::float8 / 1000))
      ON CONFLICT (execution_id) DO UPDATE SET created_at = excluded.created_at WHERE c.created_at <> excluded.created_at;
  ELSIF TG_OP = 'UPDATE' THEN
    DELETE FROM execution_created WHERE execution_id = NEW.id;
  END IF;
  RETURN NULL;
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_execution_wait()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE task text := coalesce(NEW.review_task_id, NEW.task_id); was boolean; waits boolean; since timestamptz := OLD.wait_since; old_scope text;
BEGIN
 was := coalesce(OLD.state = 'preparing' AND OLD.wait_reason IS NOT NULL, false);
 waits := coalesce(NEW.state = 'preparing' AND NEW.wait_reason IS NOT NULL, false);
 -- A pass that writes the same reason again (a new detail, other free memory) goes on with the same wait.
 IF was AND waits AND NEW.wait_reason = OLD.wait_reason THEN RETURN NEW; END IF;
 NEW.wait_since := CASE WHEN waits THEN now() END;
 -- A wait that began before wait_since was kept has no start, so it gets no span.
 IF since IS NULL THEN RETURN NEW; END IF;
 -- Its own insert and scope, as in fleet_task_span.
 old_scope := current_setting('fleet.project_ids', true);
 PERFORM set_config('fleet.project_ids', '*', true);
 -- A pipeline step's agent run names no task: the primary pipeline run does, as in PipelinePrimaryTaskForRun.
 IF task IS NULL THEN
  SELECT p.task_id INTO task FROM execution p WHERE p.id = NEW.data->>'pipelineRunId' AND p.kind = 'pipeline_run'
   AND p.parent_execution_id IS NULL AND p.experiment_id IS NULL AND p.tombstoned_at IS NULL;
 END IF;
 IF task IS NOT NULL THEN
 INSERT INTO wake_outbox(channel, payload) VALUES ('fleet_task_span', jsonb_build_object('name', 'task.run_wait', 'task', task, 'project', NEW.project_id,
  'execution', NEW.id, 'start', (extract(epoch FROM since) * 1000000)::bigint, 'end', (extract(epoch FROM now()) * 1000000)::bigint,
  'attrs', jsonb_strip_nulls(jsonb_build_object('fleet.wait_reason', OLD.wait_reason, 'fleet.next_state', NEW.state,
   'fleet.next_wait_reason', CASE WHEN waits THEN NEW.wait_reason END)))::text);
 END IF;
 PERFORM set_config('fleet.project_ids', coalesce(old_scope, ''), true);
 RETURN NEW;
EXCEPTION WHEN OTHERS THEN
 -- Telemetry never stops a run write.
 RAISE WARNING 'fleet_execution_wait: span lost: %', SQLERRM;
 RETURN NEW;
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_execution_watch_signal(state execution_state, observation observation, problem text)
 RETURNS text
 LANGUAGE sql
 IMMUTABLE
AS $function$
 SELECT CASE
  WHEN coalesce(problem, '') IN ('unknown:abandoned', 'cancelled') THEN ''
  WHEN state = 'failed' THEN 'failed'
  WHEN observation = 'unconfirmed' THEN 'unknown'
  ELSE ''
 END
$function$;

CREATE OR REPLACE FUNCTION public.fleet_experiment_record()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$ BEGIN IF NEW.state IN ('stopped', 'done') AND NEW.decision IS NULL THEN NEW.decision := 'pending'; END IF; IF OLD.state = 'draft' AND NEW.state <> 'draft' AND NEW.launched_at IS NULL THEN NEW.launched_at := now(); END IF; RETURN NEW; END $function$;

CREATE OR REPLACE FUNCTION public.fleet_free_call(kind text, data jsonb, cost jsonb)
 RETURNS boolean
 LANGUAGE sql
 IMMUTABLE
AS $function$
 -- A tool call without an amount that costs nothing: its provider does not charge for the tool, or refused the call.
 -- data.billed is the catalogue's fact (providers.go). A billed call without an amount is a gap: the provider reported none.
 SELECT kind = 'tool_run' AND cost IS NULL AND (coalesce(data->>'billed', '') <> 'true' OR coalesce(data->>'outcome', '') = 'error')
$function$;

CREATE OR REPLACE FUNCTION public.fleet_identity_assign()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE k text := CASE TG_TABLE_NAME WHEN 'bot' THEN 'bot' ELSE 'project' END; c text;
BEGIN
 IF TG_TABLE_NAME = 'definition' THEN IF NEW.kind <> 'project' THEN RETURN NULL; END IF; END IF;
 PERFORM pg_advisory_xact_lock(hashtext('fleet_identity_assign'));
 SELECT u.p INTO c FROM unnest(ARRAY['rose', 'violet', 'sky', 'teal', 'lime', 'sand', 'coral', 'slate']) WITH ORDINALITY AS u(p, o)
  LEFT JOIN identity_colour i ON i.kind = k AND i.colour = u.p AND i.id <> NEW.id
   AND (EXISTS (SELECT 1 FROM definition d WHERE k = 'project' AND d.kind = 'project' AND d.id = i.id AND d.retired_at IS NULL)
    OR EXISTS (SELECT 1 FROM bot b WHERE k = 'bot' AND b.id = i.id AND b.tombstoned_at IS NULL))
  GROUP BY u.p, u.o ORDER BY count(i.id), u.o LIMIT 1;
 INSERT INTO identity_colour(kind, id, colour) VALUES (k, NEW.id, c) ON CONFLICT DO NOTHING;
 RETURN NULL;
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_inherit_app()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$ BEGIN IF NEW.app_id IS NULL AND NEW.parent_execution_id IS NOT NULL THEN SELECT e.app_id INTO NEW.app_id FROM execution e WHERE e.id = NEW.parent_execution_id; END IF; RETURN NEW; END $function$;

CREATE OR REPLACE FUNCTION public.fleet_inherit_tombstone()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$ DECLARE e text; s text; BEGIN
 IF NEW.tombstoned_at IS NOT NULL OR NOT fleet_show_deleted() THEN RETURN NEW; END IF;
 e := to_jsonb(NEW)->>TG_ARGV[0];
 IF TG_NARGS > 1 THEN s := to_jsonb(NEW)->>TG_ARGV[1]; END IF;
 IF e IS NULL AND s IS NOT NULL AND EXISTS (SELECT 1 FROM session WHERE id = s AND tombstoned_at IS NOT NULL) THEN
  NEW.tombstoned_at := now(); RETURN NEW;
 END IF;
 IF e IS NOT NULL AND EXISTS (SELECT 1 FROM execution WHERE id = e AND tombstoned_at IS NOT NULL) THEN NEW.tombstoned_at := now(); END IF;
 RETURN NEW;
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_issue_code(p_type text, p_project text, p_entity text)
 RETURNS text
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE s text; n bigint; c text; prev text := current_setting('fleet.project_ids', true);
BEGIN
 PERFORM pg_advisory_xact_lock_shared(hashtext('fleet_project_code'));
 s := fleet_project_code(p_project);
 INSERT INTO code_counter(scope, type, next) VALUES(s, p_type, 2) ON CONFLICT(scope, type, section) DO UPDATE SET next=code_counter.next+1 RETURNING next-1 INTO n;
 c := p_type || '-' || s || '-' || n;
 PERFORM set_config('fleet.project_ids', '*', true);
 INSERT INTO entity_code(code, entity_id, type, project_id) VALUES(c, p_entity, p_type, nullif(p_project, ''));
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN c;
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_lab_trial_execution()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
BEGIN
 INSERT INTO lab_trial (execution_id, cell_example, example_use_case_id, duration_ms, state, ended_at, observation, variant, changed_at)
 VALUES (NEW.id, coalesce(NEW.data->'cell'->>'example', ''), coalesce(NEW.data->'example'->>'use_case_id', ''),
  coalesce(CASE WHEN (NEW.data->>'durationMs') ~ '^([0-9]+(\.[0-9]*)?|\.[0-9]+)$' THEN (NEW.data->>'durationMs')::float8 END, -1),
  NEW.state::text, NEW.ended_at, NEW.observation::text, NEW.variant, now())
 ON CONFLICT (execution_id) DO UPDATE SET cell_example = EXCLUDED.cell_example, example_use_case_id = EXCLUDED.example_use_case_id,
  duration_ms = EXCLUDED.duration_ms, state = EXCLUDED.state, ended_at = EXCLUDED.ended_at, observation = EXCLUDED.observation,
  variant = EXCLUDED.variant, changed_at = now()
 WHERE (lab_trial.cell_example, lab_trial.example_use_case_id, lab_trial.duration_ms, lab_trial.state, lab_trial.ended_at, lab_trial.observation, lab_trial.variant)
  IS DISTINCT FROM (EXCLUDED.cell_example, EXCLUDED.example_use_case_id, EXCLUDED.duration_ms, EXCLUDED.state, EXCLUDED.ended_at, EXCLUDED.observation, EXCLUDED.variant);
 RETURN NULL;
END;
$function$;

CREATE OR REPLACE FUNCTION public.fleet_limit_reading_latest()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE prev text := current_setting('fleet.project_ids', true);
BEGIN
 PERFORM set_config('fleet.project_ids', '*', true);
 INSERT INTO limit_reading_latest (account_id, period, scope, project_id, session_id, host_id, event_seq, updated_at, payload)
 SELECT DISTINCT ON (x.account_id, w.period, k.scope)
  x.account_id, w.period, k.scope, n.project_id, n.session_id, x.host_id, n.seq, least(n.at, n.updated_at), r.value
 FROM new_rows n JOIN execution x ON x.id = n.execution_id
 CROSS JOIN LATERAL jsonb_array_elements(coalesce(n.payload->'data'->'readings', '[]'::jsonb)) AS r(value)
 CROSS JOIN LATERAL (SELECT coalesce(r.value->>'period', '') AS period) w
 CROSS JOIN LATERAL (
  SELECT coalesce(n.project_id, 'session:' || coalesce(n.session_id, '')) ||
   CASE WHEN w.period IN ('5h-gemini-models', '5h-claude-and-gpt-models')
         AND r.value->>'status' = 'rejected' AND jsonb_typeof(r.value->'resetsAt') = 'number'
        THEN ':quota-rejection' ELSE '' END AS scope
 ) k
 WHERE NOT n.delta AND n.type = 'limit_reading' AND x.account_id IS NOT NULL
 ORDER BY x.account_id, w.period, k.scope,
  CASE WHEN k.scope LIKE '%:quota-rejection' THEN
   (r.value->>'resetsAt')::numeric END DESC NULLS LAST,
  CASE WHEN k.scope LIKE '%:quota-rejection' THEN least(n.at, n.updated_at) END DESC NULLS LAST, n.seq DESC
 ON CONFLICT (account_id, period, scope) DO UPDATE SET project_id = excluded.project_id, session_id = excluded.session_id,
  host_id = excluded.host_id, event_seq = excluded.event_seq, updated_at = excluded.updated_at, payload = excluded.payload
  WHERE CASE WHEN excluded.scope LIKE '%:quota-rejection' THEN
   ((excluded.payload->>'resetsAt')::numeric, excluded.updated_at, excluded.event_seq)
   >= ((limit_reading_latest.payload->>'resetsAt')::numeric,
       limit_reading_latest.updated_at, limit_reading_latest.event_seq)
   ELSE excluded.event_seq >= limit_reading_latest.event_seq END;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN NULL;
EXCEPTION WHEN OTHERS THEN
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true); RAISE;
END;
$function$;

CREATE OR REPLACE FUNCTION public.fleet_live_execution_hour_dirty()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
  IF OLD.kind IS DISTINCT FROM 'agent_run' AND NEW.kind IS DISTINCT FROM 'agent_run' THEN
    RETURN NULL;
  END IF;
  IF TG_OP = 'UPDATE' AND
    (OLD.id,OLD.project_id,OLD.kind,OLD.state,OLD.started_at,OLD.ended_at,OLD.tombstoned_at,OLD.system_actor)
    IS NOT DISTINCT FROM
    (NEW.id,NEW.project_id,NEW.kind,NEW.state,NEW.started_at,NEW.ended_at,NEW.tombstoned_at,NEW.system_actor)
  THEN
    RETURN NULL;
  END IF;
  INSERT INTO live_execution_hour_dirty (hour,project_id)
  SELECT DISTINCT date_bin('1 hour', v.at, 'epoch'::timestamptz), v.project_id
  FROM (
    SELECT OLD.project_id, unnest(ARRAY[OLD.started_at,CASE WHEN OLD.state = 'failed' THEN OLD.ended_at END]) AS at
    WHERE TG_OP <> 'INSERT' AND OLD.kind = 'agent_run' AND OLD.system_actor IS NULL AND OLD.tombstoned_at IS NULL
    UNION ALL
    SELECT NEW.project_id, unnest(ARRAY[NEW.started_at,CASE WHEN NEW.state = 'failed' THEN NEW.ended_at END])
    WHERE TG_OP <> 'DELETE' AND NEW.kind = 'agent_run' AND NEW.system_actor IS NULL AND NEW.tombstoned_at IS NULL
  ) v
  WHERE v.project_id IS NOT NULL AND isfinite(v.at);
  RETURN NULL;
END
$function$;

CREATE OR REPLACE FUNCTION public.fleet_live_execution_window_start(p_at timestamp with time zone)
 RETURNS timestamp with time zone
 LANGUAGE sql
 IMMUTABLE PARALLEL SAFE
AS $function$ SELECT date_bin('1 hour', p_at, 'epoch'::timestamptz) - interval '168 hours' $function$;

CREATE OR REPLACE FUNCTION public.fleet_long_context(p_model text)
 RETURNS bigint
 LANGUAGE sql
 IMMUTABLE
AS $function$
 -- Above how many prompt tokens, cached ones included, one request pays the provider's long-context rates
 SELECT CASE WHEN p_model LIKE 'gpt-%' THEN 272000 WHEN p_model LIKE 'gemini-%' THEN 200000 WHEN p_model LIKE 'claude-haiku-5-5%' THEN 100000 END::bigint
$function$;

CREATE OR REPLACE FUNCTION public.fleet_long_sum(parts jsonb[])
 RETURNS jsonb
 LANGUAGE sql
 IMMUTABLE
AS $function$
 -- The sum of fleet_long_tokens values; NULL when one of them is
 SELECT CASE WHEN array_position(parts, NULL) IS NULL THEN (SELECT coalesce(jsonb_object_agg(s.key, s.n), '{}'::jsonb)
  FROM (SELECT v.key, sum(v.value::bigint) AS n FROM unnest(parts) x(part), jsonb_each_text(x.part) v GROUP BY v.key) s) END
$function$;

CREATE OR REPLACE FUNCTION public.fleet_long_tokens(p_model text, p_request boolean, tin bigint, tout bigint, cache_read bigint, cache_write bigint)
 RETURNS jsonb
 LANGUAGE sql
 IMMUTABLE
AS $function$
 -- The tokens of long requests in one usage reading: {} when none was long, NULL when a sum of several requests does not tell
 SELECT CASE WHEN coalesce(tin, 0) + coalesce(cache_read, 0) + coalesce(cache_write, 0) <= fleet_long_context(p_model) THEN '{}'::jsonb
  WHEN p_request AND fleet_long_context(p_model) IS NOT NULL THEN jsonb_build_object('input_tokens', coalesce(tin, 0), 'output_tokens', coalesce(tout, 0),
   'cache_read_tokens', coalesce(cache_read, 0), 'cache_write_tokens', coalesce(cache_write, 0)) END
$function$;

CREATE OR REPLACE FUNCTION public.fleet_model_undated(p_model text)
 RETURNS text
 LANGUAGE sql
 IMMUTABLE
AS $function$
 -- gpt-5.4-nano for gpt-5.4-nano-2026-03-17
 SELECT regexp_replace(p_model, '-20[0-9]{2}-?[0-9]{2}-?[0-9]{2}$', '')
$function$;

CREATE OR REPLACE FUNCTION public.fleet_native_launch_work(event_type text, payload jsonb)
 RETURNS boolean
 LANGUAGE sql
 IMMUTABLE
AS $function$
 SELECT coalesce(payload->'data' ? 'fleetNormalized', false) AND coalesce(
   CASE event_type
   WHEN 'item.completed' THEN payload->'data'->'item'->>'type' NOT IN ('error', 'userMessage', 'user_message')
   WHEN 'assistant' THEN payload->'data'->'message'->>'model' IS DISTINCT FROM '<synthetic>'
     AND nullif(payload->'data'->'error', 'null'::jsonb) IS NULL
   WHEN 'turn.completed' THEN nullif(payload->'data'->'error', 'null'::jsonb) IS NULL
   WHEN 'acp.update' THEN payload->'data'->'update'->>'sessionUpdate' IN
     ('agent_message_chunk', 'agent_thought_chunk', 'tool_call', 'tool_call_update', 'plan')
   ELSE false
   END, false
 );
$function$;

CREATE OR REPLACE FUNCTION public.fleet_note_append_only()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$ BEGIN
 IF TG_OP = 'DELETE' AND coalesce(current_setting('fleet.purge', true), '') = 'on' THEN RETURN OLD; END IF;
 IF TG_OP = 'UPDATE' AND to_jsonb(NEW) - 'tombstoned_at' = to_jsonb(OLD) - 'tombstoned_at' THEN RETURN NEW; END IF;
 RAISE EXCEPTION 'experiment notes are append-only';
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_own_projectless_execution(eid text)
 RETURNS boolean
 LANGUAGE plpgsql
 STABLE SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE prev text := current_setting('fleet.project_ids',true); who text := current_setting('fleet.person',true); sid text; director text;
BEGIN
 IF coalesce(who,'')='' OR eid IS NULL THEN RETURN false; END IF;
 PERFORM set_config('fleet.project_ids','*',true);
 SELECT session_id,directed_by INTO sid,director FROM execution WHERE id=eid AND project_id IS NULL;
 PERFORM set_config('fleet.project_ids',coalesce(prev,''),true);
 RETURN coalesce(director=who AND fleet_own_projectless_session(sid),false);
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_own_projectless_session(sid text)
 RETURNS boolean
 LANGUAGE plpgsql
 STABLE SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE prev text := current_setting('fleet.project_ids',true); who text := current_setting('fleet.person',true); allowed boolean;
BEGIN
 IF coalesce(who,'')='' OR sid IS NULL THEN RETURN false; END IF;
 PERFORM set_config('fleet.project_ids','*',true);
 SELECT EXISTS(SELECT 1 FROM session WHERE id=sid AND project_id IS NULL AND directed_by=who AND director_access_revoked_at IS NULL) INTO allowed;
 PERFORM set_config('fleet.project_ids',coalesce(prev,''),true); RETURN allowed;
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_payload_restore(body jsonb, refs jsonb, scope_id text)
 RETURNS jsonb
 LANGUAGE plpgsql
 STABLE
AS $function$
DECLARE ref jsonb; value jsonb;
BEGIN
 FOR ref IN SELECT jsonb_array_elements(refs) LOOP
  IF ref ? 'source' THEN
   value := body #> ARRAY(SELECT jsonb_array_elements_text(ref->'source'));
  ELSE
   SELECT c.content INTO STRICT value FROM payload_content c
    WHERE c.scope=scope_id AND c.skill_id=ref->>'skill_id' AND c.content_sha256=ref->>'content_sha256';
  END IF;
  body := jsonb_set(body, ARRAY(SELECT jsonb_array_elements_text(ref->'path')), value, false);
 END LOOP;
 RETURN body;
END;
$function$;

CREATE OR REPLACE FUNCTION public.fleet_price(p_subject text, p_unit text, p_at timestamp with time zone)
 RETURNS SETOF price_entry
 LANGUAGE sql
 STABLE
AS $function$
 -- The one price lookup: the latest price in force at p_at. Before the first price, that first one, unless it was only
 -- announced for later when it was read. A dated model ID without a price of its own has the price of its undated name.
 -- One subject and one unit, so that the planner reads the index and not the whole table for every part of a run.
 SELECT p.* FROM price_entry p
 WHERE p.subject = CASE WHEN EXISTS (SELECT 1 FROM price_entry e WHERE e.subject = p_subject AND e.unit = p_unit AND e.effective_from <= greatest(p_at, e.observed_at)) THEN p_subject ELSE fleet_model_undated(p_subject) END
  AND p.unit = p_unit AND p_at IS NOT NULL AND p.effective_from <= greatest(p_at, p.observed_at)
 ORDER BY p.effective_from <= p_at DESC, CASE WHEN p.effective_from <= p_at THEN p.effective_from END DESC, p.effective_from, p.seq DESC LIMIT 1
$function$;

CREATE OR REPLACE FUNCTION public.fleet_project_app_id_taken(app text)
 RETURNS boolean
 LANGUAGE sql
 STABLE SECURITY DEFINER
 SET search_path TO 'public'
AS $function$ SELECT EXISTS (SELECT 1 FROM project_app WHERE id = app) $function$;

CREATE OR REPLACE FUNCTION public.fleet_project_code(p_project text)
 RETURNS text
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE c text; w text[]; x text; base text := ''; more text; cands text[] := '{}'; cand text; n int;
BEGIN
 IF p_project IS NULL OR p_project = '' THEN RETURN 'ALL'; END IF;
 SELECT code INTO c FROM project_code WHERE project_id=p_project AND current;
 IF c IS NOT NULL THEN RETURN c; END IF;
 PERFORM pg_advisory_xact_lock(hashtext('fleet_project_code_derive'));
 SELECT code INTO c FROM project_code WHERE project_id=p_project AND current;
 IF c IS NOT NULL THEN RETURN c; END IF;
 w := array_remove(regexp_split_to_array(translate(upper(p_project), 'IO', ''), '[^A-Z0-9]+'), '');
 IF coalesce(array_length(w, 1), 0) = 0 THEN w := ARRAY['P']; END IF;
 IF array_length(w, 1) >= 2 THEN
  FOREACH x IN ARRAY w LOOP base := base || left(x, 1); END LOOP;
  more := regexp_replace(substr(w[array_length(w, 1)], 2), '[AEUY]', '', 'g');
  cands := ARRAY[left(base, 5), left(base || more, 4), left(base || more, 5)];
 ELSE
  base := left(w[1], 1) || regexp_replace(substr(w[1], 2), '[AEUY]', '', 'g');
  cands := ARRAY[left(base, 3), left(base, 4), left(base, 5), left(base, 2)];
 END IF;
 IF cands[1] ~ '^[0-9]' THEN cands := ARRAY['P' || left(cands[1], 4)]; END IF;
 FOR n IN 2..9 LOOP cands := cands || (left(cands[1], 4) || n); END LOOP;
 FOREACH cand IN ARRAY cands LOOP
  IF cand ~ '^[A-Z][A-Z0-9]{1,4}$' AND cand !~ '^[A-F0-9]+$' AND cand <> 'ALL' AND NOT EXISTS(SELECT 1 FROM project_code WHERE code=cand) THEN
   INSERT INTO project_code(code, project_id) VALUES(cand, p_project); RETURN cand;
  END IF;
 END LOOP;
 FOR n IN 2..9999 LOOP -- a hex-like or crowded name: P and a number
  IF NOT EXISTS(SELECT 1 FROM project_code WHERE code='P' || n) THEN
   INSERT INTO project_code(code, project_id) VALUES('P' || n, p_project); RETURN 'P' || n;
  END IF;
 END LOOP;
 RAISE EXCEPTION 'no free project code for %', p_project;
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_project_code_set(p_project text, p_code text)
 RETURNS text
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE r record; prev text := current_setting('fleet.project_ids', true);
BEGIN
 PERFORM pg_advisory_xact_lock(hashtext('fleet_project_code'));
 IF EXISTS(SELECT 1 FROM project_code WHERE code=p_code AND project_id=p_project AND current) THEN RETURN p_code; END IF;
 IF EXISTS(SELECT 1 FROM project_code WHERE code=p_code) THEN RAISE EXCEPTION 'project code % was used', p_code USING ERRCODE='23505'; END IF;
 UPDATE project_code SET current=false WHERE project_id=p_project AND current;
 INSERT INTO project_code(code, project_id) VALUES(p_code, p_project);
 PERFORM set_config('fleet.project_ids', '*', true); -- every row of the project, whatever the caller's scope (the op checked the project)
 FOR r IN SELECT id FROM task WHERE project_id=p_project ORDER BY created_at, id LOOP UPDATE task SET code=NULL WHERE id=r.id; END LOOP;
 FOR r IN SELECT id FROM question WHERE project_id=p_project ORDER BY asked_at, id LOOP UPDATE question SET code=NULL WHERE id=r.id; END LOOP;
 FOR r IN SELECT id FROM session WHERE project_id=p_project ORDER BY seq LOOP UPDATE session SET code=NULL WHERE id=r.id; END LOOP;
 FOR r IN SELECT id FROM artifact WHERE project_id=p_project AND role='original' ORDER BY created_at, seq LOOP UPDATE artifact SET code=NULL WHERE id=r.id; END LOOP;
 FOR r IN SELECT id FROM experiment WHERE project_id=p_project ORDER BY created_at, id LOOP UPDATE experiment SET code=NULL WHERE id=r.id; END LOOP;
 FOR r IN SELECT id FROM bot WHERE project_id=p_project ORDER BY id LOOP UPDATE bot SET code=NULL WHERE id=r.id; END LOOP;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN p_code;
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_quota_reading_latest()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE
 prev text := current_setting('fleet.project_ids', true);
 prev_del text := current_setting('fleet.deleted', true);
 g record;
BEGIN
 PERFORM set_config('fleet.project_ids', '*', true);
 PERFORM set_config('fleet.deleted', 'on', true);
 INSERT INTO quota_reading_latest (account_id, fingerprint, period, scope, host_id, execution_id, event_id, event_seq, updated_at, payload)
 SELECT DISTINCT ON (x.account_id, fp.fingerprint, w.period, k.scope)
  x.account_id, fp.fingerprint, w.period, k.scope, x.host_id, n.execution_id, n.id, n.seq, n.updated_at, r.value
 FROM new_rows n
 JOIN execution x ON x.id = n.execution_id
 CROSS JOIN LATERAL (
  SELECT CASE WHEN x.kind = 'agent_run' THEN n.payload #>> '{data,quotaIdentityFingerprint}'
              ELSE encode(sha256(convert_to(n.payload #>> '{data,native,result,accountId}', 'UTF8')), 'hex')
         END AS fingerprint
 ) fp
 CROSS JOIN LATERAL jsonb_array_elements(
  CASE WHEN jsonb_typeof(n.payload #> '{data,readings}') = 'array' THEN n.payload #> '{data,readings}' ELSE '[]'::jsonb END
 ) WITH ORDINALITY AS r(value, ord)
 CROSS JOIN LATERAL (SELECT coalesce(r.value->>'period', '') AS period) w
 CROSS JOIN LATERAL (
  SELECT coalesce(n.project_id, CASE WHEN n.session_id IS NOT NULL THEN 'session:' || n.session_id ELSE 'dir:' || coalesce(x.directed_by, '') END) AS scope
 ) k
 WHERE NOT n.delta AND n.type = 'limit_reading' AND n.tombstoned_at IS NULL AND x.tombstoned_at IS NULL
   AND ((n.payload #>> '{data,source}' = 'execution' AND n.payload #>> '{data,quotaIdentityFingerprint}' IS NOT NULL)
     OR (n.payload #>> '{data,source}' = 'probe' AND jsonb_typeof(n.payload #> '{data,native,result,accountId}') = 'string'))
   AND x.account_id IS NOT NULL
   AND fp.fingerprint IS NOT NULL AND fp.fingerprint <> ''
   AND EXISTS (
    SELECT 1 FROM command c
    WHERE c.execution_id = x.id AND c.host_id = x.host_id AND c.tombstoned_at IS NULL
      AND ((x.kind IN ('host_job','tool_run') AND c.kind = 'account-inspect' AND c.payload #>> '{payload,mode}' = 'limits' AND n.payload #>> '{data,source}' = 'probe')
        OR (x.kind = 'agent_run' AND c.kind = 'start' AND c.payload #> '{payload,verifyQuotaIdentity}' = 'true'::jsonb AND n.payload #>> '{data,source}' = 'execution'))
   )
 ORDER BY x.account_id, fp.fingerprint, w.period, k.scope, n.seq DESC, r.ord DESC
 ON CONFLICT (account_id, fingerprint, period, scope) DO UPDATE SET
  host_id = excluded.host_id,
  execution_id = excluded.execution_id,
  event_id = excluded.event_id,
  event_seq = excluded.event_seq,
  updated_at = excluded.updated_at,
  payload = excluded.payload
 WHERE excluded.event_seq > quota_reading_latest.event_seq
    OR (excluded.event_seq = quota_reading_latest.event_seq
        AND (excluded.host_id, excluded.execution_id, excluded.event_id, excluded.updated_at, excluded.payload)
            IS DISTINCT FROM (quota_reading_latest.host_id, quota_reading_latest.execution_id, quota_reading_latest.event_id, quota_reading_latest.updated_at, quota_reading_latest.payload));
 IF TG_OP = 'UPDATE' AND EXISTS (
  SELECT 1 FROM new_rows n JOIN quota_reading_latest q ON q.event_id = n.id
  WHERE n.tombstoned_at IS NOT NULL
 ) THEN
  FOR g IN
   DELETE FROM quota_reading_latest q
   WHERE q.event_id IN (SELECT n.id FROM new_rows n WHERE n.tombstoned_at IS NOT NULL)
   RETURNING q.account_id, q.fingerprint, q.period, q.scope
  LOOP
   INSERT INTO quota_reading_latest (account_id, fingerprint, period, scope, host_id, execution_id, event_id, event_seq, updated_at, payload)
   SELECT g.account_id, g.fingerprint, g.period, g.scope, x.host_id, e.execution_id, e.id, e.seq, e.updated_at, r.value
   FROM execution x
   JOIN event e ON e.execution_id = x.id AND NOT e.delta AND e.type = 'limit_reading' AND e.tombstoned_at IS NULL
    AND ((e.payload #>> '{data,source}' = 'execution' AND e.payload #>> '{data,quotaIdentityFingerprint}' IS NOT NULL)
      OR (e.payload #>> '{data,source}' = 'probe' AND jsonb_typeof(e.payload #> '{data,native,result,accountId}') = 'string'))
   CROSS JOIN LATERAL jsonb_array_elements(
    CASE WHEN jsonb_typeof(e.payload #> '{data,readings}') = 'array' THEN e.payload #> '{data,readings}' ELSE '[]'::jsonb END
   ) WITH ORDINALITY AS r(value, ord)
   WHERE x.account_id = g.account_id AND x.tombstoned_at IS NULL
     AND coalesce(r.value->>'period', '') = g.period
     AND coalesce(e.project_id, CASE WHEN e.session_id IS NOT NULL THEN 'session:' || e.session_id ELSE 'dir:' || coalesce(x.directed_by, '') END) = g.scope
     AND CASE WHEN x.kind = 'agent_run' THEN e.payload #>> '{data,source}' = 'execution' AND e.payload #>> '{data,quotaIdentityFingerprint}' = g.fingerprint
              ELSE e.payload #>> '{data,source}' = 'probe' AND jsonb_typeof(e.payload #> '{data,native,result,accountId}') = 'string'
                   AND encode(sha256(convert_to(e.payload #>> '{data,native,result,accountId}', 'UTF8')), 'hex') = g.fingerprint
         END
     AND EXISTS (
      SELECT 1 FROM command c
      WHERE c.execution_id = x.id AND c.host_id = x.host_id AND c.tombstoned_at IS NULL
        AND ((x.kind IN ('host_job','tool_run') AND c.kind = 'account-inspect' AND c.payload #>> '{payload,mode}' = 'limits' AND e.payload #>> '{data,source}' = 'probe')
          OR (x.kind = 'agent_run' AND c.kind = 'start' AND c.payload #> '{payload,verifyQuotaIdentity}' = 'true'::jsonb AND e.payload #>> '{data,source}' = 'execution'))
     )
   ORDER BY e.seq DESC, r.ord DESC
   LIMIT 1
   ON CONFLICT (account_id, fingerprint, period, scope) DO UPDATE SET
    host_id = excluded.host_id,
    execution_id = excluded.execution_id,
    event_id = excluded.event_id,
    event_seq = excluded.event_seq,
    updated_at = excluded.updated_at,
    payload = excluded.payload
   WHERE excluded.event_seq > quota_reading_latest.event_seq;
  END LOOP;
 END IF;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 PERFORM set_config('fleet.deleted', coalesce(prev_del, ''), true);
 RETURN NULL;
EXCEPTION WHEN OTHERS THEN
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 PERFORM set_config('fleet.deleted', coalesce(prev_del, ''), true);
 RAISE;
END;
$function$;

CREATE OR REPLACE FUNCTION public.fleet_refresh_execution_spend_ids(eids text[])
 RETURNS void
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE
 prev_scope text := current_setting('fleet.project_ids', true);
 prev_del text := current_setting('fleet.deleted', true);
BEGIN
 IF eids IS NULL OR array_length(eids, 1) IS NULL THEN
  RETURN;
 END IF;
 PERFORM set_config('fleet.project_ids', '*', true), set_config('fleet.deleted', 'on', true);
 BEGIN
  DELETE FROM execution_spend s
  WHERE s.execution_id = ANY(eids)
    AND NOT EXISTS (
     SELECT 1
     FROM execution e
     LEFT JOIN execution_totals t ON t.execution_id = e.id
     WHERE e.id = s.execution_id
       AND e.started_at IS NOT NULL
       AND e.kind NOT IN ('pipeline_run', 'pipeline_step')
       AND NOT (e.kind = 'child_agent' AND t.execution_id IS NULL)
    );

  WITH leaves AS (
   SELECT
    e.id AS execution_id,
    e.project_id,
    coalesce(e.bot_id, e.spend_bot_id) AS bot_id,
    e.review_task_id,
    e.started_at,
    e.kind,
    e.state,
    e.system_actor,
    CASE
     WHEN e.system_actor IS NOT NULL THEN 'system'
     WHEN e.experiment_id IS NOT NULL THEN 'lab'
     WHEN coalesce(e.task_id, e.review_task_id) IS NOT NULL THEN 'task'
     WHEN e.session_id IS NOT NULL THEN 'conversation'
     ELSE 'other'
    END AS purpose,
    e.profile_id,
    coalesce(t.model, e.model) AS model,
    e.host_id,
    e.account_id,
    nullif(e.data->>'connection', '') AS connection,
    coalesce(e.data->>'connection', '') || '/' || coalesce(e.data->>'tool', '') AS conn_subject,
    nullif(t.connection_cost->>'unit', '') AS conn_unit,
    CASE
     WHEN t.connection_cost IS NOT NULL AND coalesce(t.connection_cost->>'amount', CASE WHEN nullif(t.connection_cost->>'unit', '') IS NOT NULL THEN t.connection_cost->>(t.connection_cost->>'unit') END) ~ '^[-+]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][-+]?[0-9]+)?$'
     THEN coalesce(t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'unit'))::numeric
    END AS conn_amount,
    (t.connection_cost IS NOT NULL) AS has_conn_cost,
    (CASE WHEN e.kind = 'tool_run' THEN nullif(coalesce(t.model, e.model), '') IS NOT NULL ELSE t.connection_cost IS NULL END) AS by_tokens,
    fleet_free_call(e.kind::text, e.data, t.connection_cost) AS free_call,
    CASE WHEN t.connection_cost IS NOT NULL AND t.connection_cost_basis = 'measured' THEN
     CASE
      WHEN nullif(t.connection_cost->>'currency', '') ~ '^[A-Z]{3}$'
       AND coalesce(t.connection_cost->>'cost', t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'currency')) ~ '^[-+]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][-+]?[0-9]+)?$'
       THEN t.connection_cost->>'currency'
      WHEN nullif(t.connection_cost->>'unit', '') ~ '^[A-Z]{3}$'
       AND coalesce(t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'unit')) ~ '^[-+]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][-+]?[0-9]+)?$'
       THEN t.connection_cost->>'unit'
     END
    END AS direct_currency,
    CASE WHEN t.connection_cost IS NOT NULL AND t.connection_cost_basis = 'measured' THEN
     CASE
      WHEN nullif(t.connection_cost->>'currency', '') ~ '^[A-Z]{3}$'
       AND coalesce(t.connection_cost->>'cost', t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'currency')) ~ '^[-+]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][-+]?[0-9]+)?$'
       THEN coalesce(t.connection_cost->>'cost', t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'currency'))::numeric
      WHEN nullif(t.connection_cost->>'unit', '') ~ '^[A-Z]{3}$'
       AND coalesce(t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'unit')) ~ '^[-+]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][-+]?[0-9]+)?$'
       THEN coalesce(t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'unit'))::numeric
     END
    END AS direct_amount,
    (coalesce(t.billing_basis, '') = 'subscription') AS is_sub,
    CASE WHEN e.state = 'failed' THEN 1::smallint ELSE 0::smallint END AS failed_i,
    t.tokens_input,
    CASE WHEN t.tokens_input IS NOT NULL AND coalesce(t.tokens_input_basis, 'unavailable') = 'subscription' THEN 1::smallint ELSE 0::smallint END AS tin_sub_i,
    CASE WHEN t.tokens_input IS NOT NULL AND coalesce(t.tokens_input_basis, 'unavailable') = 'estimated' THEN 1::smallint ELSE 0::smallint END AS tin_est_i,
    CASE WHEN e.kind IN ('agent_run', 'child_agent') OR t.tokens_input IS NOT NULL THEN 1::smallint ELSE 0::smallint END AS tin_exp_i,
    t.tokens_output,
    CASE WHEN t.tokens_output IS NOT NULL AND coalesce(t.tokens_output_basis, 'unavailable') = 'subscription' THEN 1::smallint ELSE 0::smallint END AS tout_sub_i,
    CASE WHEN t.tokens_output IS NOT NULL AND coalesce(t.tokens_output_basis, 'unavailable') = 'estimated' THEN 1::smallint ELSE 0::smallint END AS tout_est_i,
    CASE WHEN e.kind IN ('agent_run', 'child_agent') OR t.tokens_output IS NOT NULL THEN 1::smallint ELSE 0::smallint END AS tout_exp_i,
    t.tokens_cache_read,
    t.tokens_cache_write,
    t.tokens_long,
    e.tombstoned_at
   FROM execution e
   LEFT JOIN execution_totals t ON t.execution_id = e.id
   WHERE e.id = ANY(eids)
     AND e.started_at IS NOT NULL
     AND e.kind NOT IN ('pipeline_run', 'pipeline_step')
     AND NOT (e.kind = 'child_agent' AND t.execution_id IS NULL)
  ),
  cost_items AS (
   SELECT l.execution_id, ci.*
   FROM leaves l
   CROSS JOIN LATERAL fleet_spend_items(l.kind::text, l.by_tokens, l.free_call, l.is_sub, l.direct_currency, l.direct_amount, l.conn_subject, l.conn_unit, l.conn_amount,
    l.has_conn_cost, l.model, l.started_at, l.tokens_input, l.tokens_output, l.tokens_cache_read, l.tokens_cache_write, l.tokens_long) ci
  ),
  cost_grouped AS (
   SELECT
    ci.execution_id,
    ci.currency,
    ci.cost_basis,
    sum(ci.amount)::double precision AS value,
    sum(ci.unpriced)::bigint AS unpriced,
    jsonb_agg(DISTINCT jsonb_build_object('id', ci.price_id, 'observedAt', ci.obs_ms)) FILTER (WHERE ci.price_id IS NOT NULL) AS prices
   FROM cost_items ci
   GROUP BY ci.execution_id, ci.currency, ci.cost_basis
  ),
  cost_rolled AS (
   SELECT
    cg.execution_id,
    max(cg.currency) FILTER (WHERE cg.currency IS NOT NULL) AS cost_currency,
    max(cg.cost_basis) FILTER (WHERE cg.currency IS NOT NULL) AS cost_basis,
    sum(cg.value) FILTER (WHERE cg.currency IS NOT NULL) AS cost_value,
    coalesce(sum(cg.unpriced), 0)::bigint AS cost_unpriced,
    (array_agg(cg.prices::text) FILTER (WHERE cg.currency IS NOT NULL AND cg.prices IS NOT NULL))[1] AS cost_price_refs,
    CASE WHEN count(*) FILTER (WHERE cg.currency IS NOT NULL) > 1 THEN
     jsonb_agg(jsonb_build_object('currency', cg.currency, 'basis', cg.cost_basis, 'value', cg.value, 'prices', coalesce(cg.prices, '[]'::jsonb), 'unpriced', cg.unpriced))
    END AS payload
   FROM cost_grouped cg
   GROUP BY cg.execution_id
  )
  INSERT INTO execution_spend(
   execution_id, project_id, bot_id, review_task_id, started_at, kind, state, system_actor, purpose, profile_id, model, host_id,
   account_id, connection, conn_subject, conn_unit, conn_amount, has_conn_cost, has_direct_cost, is_sub,
   failed_i, tokens_input, tin_sub_i, tin_est_i, tin_exp_i, tokens_output, tout_sub_i, tout_est_i, tout_exp_i,
   stale, priced_at, cost_currency, cost_basis, cost_value, cost_unpriced, cost_price_refs, payload, tombstoned_at
  )
  SELECT
   l.execution_id, l.project_id, l.bot_id, l.review_task_id, l.started_at, l.kind, l.state, l.system_actor, l.purpose, l.profile_id, l.model, l.host_id,
   l.account_id, l.connection, l.conn_subject, l.conn_unit, l.conn_amount, l.has_conn_cost, (l.direct_currency IS NOT NULL), l.is_sub,
   l.failed_i, l.tokens_input, l.tin_sub_i, l.tin_est_i, l.tin_exp_i, l.tokens_output, l.tout_sub_i, l.tout_est_i, l.tout_exp_i,
   false, now(), cr.cost_currency, cr.cost_basis, cr.cost_value, coalesce(cr.cost_unpriced, 0), cr.cost_price_refs, cr.payload, l.tombstoned_at
  FROM leaves l
  LEFT JOIN cost_rolled cr ON cr.execution_id = l.execution_id
  ON CONFLICT (execution_id) DO UPDATE SET
   project_id = excluded.project_id,
   bot_id = excluded.bot_id,
   review_task_id = excluded.review_task_id,
   started_at = excluded.started_at,
   kind = excluded.kind,
   state = excluded.state,
   system_actor = excluded.system_actor,
   purpose = excluded.purpose,
   profile_id = excluded.profile_id,
   model = excluded.model,
   host_id = excluded.host_id,
   account_id = excluded.account_id,
   connection = excluded.connection,
   conn_subject = excluded.conn_subject,
   conn_unit = excluded.conn_unit,
   conn_amount = excluded.conn_amount,
   has_conn_cost = excluded.has_conn_cost,
   has_direct_cost = excluded.has_direct_cost,
   is_sub = excluded.is_sub,
   failed_i = excluded.failed_i,
   tokens_input = excluded.tokens_input,
   tin_sub_i = excluded.tin_sub_i,
   tin_est_i = excluded.tin_est_i,
   tin_exp_i = excluded.tin_exp_i,
   tokens_output = excluded.tokens_output,
   tout_sub_i = excluded.tout_sub_i,
   tout_est_i = excluded.tout_est_i,
   tout_exp_i = excluded.tout_exp_i,
   stale = false,
   priced_at = excluded.priced_at,
   cost_currency = excluded.cost_currency,
   cost_basis = excluded.cost_basis,
   cost_value = excluded.cost_value,
   cost_unpriced = excluded.cost_unpriced,
   cost_price_refs = excluded.cost_price_refs,
   payload = excluded.payload,
   tombstoned_at = excluded.tombstoned_at;
 EXCEPTION WHEN OTHERS THEN
  PERFORM set_config('fleet.project_ids', coalesce(prev_scope, ''), true), set_config('fleet.deleted', coalesce(prev_del, ''), true);
  RAISE;
 END;
 PERFORM set_config('fleet.project_ids', coalesce(prev_scope, ''), true), set_config('fleet.deleted', coalesce(prev_del, ''), true);
END $function$;
REVOKE ALL ON FUNCTION fleet_refresh_execution_spend_ids(eids text[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fleet_refresh_execution_spend_ids(eids text[]) TO fleet_app;

CREATE OR REPLACE FUNCTION public.fleet_resource_summary_change()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$ DECLARE k text; BEGIN
 k := 'resource_summary';
 INSERT INTO change(kind,id,project_id,op) VALUES(k,NEW.project_id,NEW.project_id,'U');
 PERFORM fleet_enqueue_wake('fleet_change','');
 RETURN NULL;
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_run_activity(event_type text, delta boolean, payload jsonb)
 RETURNS boolean
 LANGUAGE sql
 IMMUTABLE
AS $function$
 SELECT coalesce(payload->'data' ? 'fleetNormalized', false)
   AND coalesce(event_type, '') NOT IN ('protocol.write', 'limit_reading', 'steer.result', 'resource.observation')
   AND (NOT coalesce(delta, false)
     OR (event_type = 'acp.update'
       AND payload->'data'->'update'->>'sessionUpdate' IN ('agent_thought_chunk', 'agent_message_chunk'))
     OR (payload->'data'->'fleetNormalized' ? 'deltaOf'));
$function$;

CREATE OR REPLACE FUNCTION public.fleet_session_director_immutable()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$ BEGIN
 IF OLD.directed_by IS NOT NULL AND OLD.directed_by IS DISTINCT FROM NEW.directed_by THEN
  RAISE EXCEPTION 'session director is immutable';
 END IF;
 RETURN NEW;
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_session_hidden_lineage_count(sid text)
 RETURNS bigint
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE
 prev text := current_setting('fleet.project_ids', true);
 vis_n bigint := 0;
 all_n bigint := 0;
 pass_n int;
 cur_n bigint;
BEGIN
 IF coalesce(sid, '') = '' OR NOT EXISTS (SELECT 1 FROM session WHERE id = sid) THEN
  RETURN 0;
 END IF;
 BEGIN
  FOR pass_n IN 0..1 LOOP
   IF pass_n = 1 THEN
    PERFORM set_config('fleet.project_ids', '*', true);
   END IF;
   -- The lineage the page shows, so both passes count the same rows and use its indexed lookups.
   SELECT jsonb_array_length(l.spawned_tasks)
        + (SELECT count(*)
           FROM unnest(l.scopes, l.leaf_ids) d(scope, id)
           JOIN execution e ON e.id = d.id
           LEFT JOIN execution_totals t ON t.execution_id = e.id
           WHERE d.scope = 'delegated'
             AND e.kind NOT IN ('pipeline_run', 'pipeline_step')
             AND NOT (e.kind = 'child_agent' AND t.execution_id IS NULL))
   INTO cur_n
   FROM fleet_session_resource_lineage(sid, false) l;
   IF pass_n = 0 THEN
    vis_n := coalesce(cur_n, 0);
   ELSE
    all_n := coalesce(cur_n, 0);
   END IF;
  END LOOP;
 EXCEPTION WHEN OTHERS THEN
  PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
  RAISE;
 END;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN greatest(0::bigint, all_n - vis_n);
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_session_resource_lineage(row_id text, total_only boolean)
 RETURNS TABLE(scopes text[], scope_keys text[], leaf_ids text[], spawned_tasks jsonb)
 LANGUAGE sql
 STABLE
AS $function$
WITH RECURSIVE
 own_roots AS MATERIALIZED (
  SELECT e.id, e.session_id FROM execution e
  WHERE e.session_id = $1 AND e.kind <> 'child_agent' AND e.delegation IS NULL
 ),
 own_execs AS (
  SELECT id, session_id FROM own_roots
  UNION
  SELECT e.id, e.session_id FROM own_roots p JOIN execution e ON e.parent_execution_id = p.id
  WHERE e.kind = 'tool_run' AND e.delegation IS NULL
 ),
 delegated_sessions AS (
  SELECT s.id FROM own_execs p JOIN session s ON s.parent_execution_id = p.id
  UNION
  SELECT s.id FROM own_execs p JOIN session s ON s.created_by_execution_id = p.id WHERE nullif(s.task_id, '') IS NULL
  UNION
  SELECT s.id FROM (SELECT $1 AS session_id) p JOIN session s ON s.created_by_session_id = p.session_id
  WHERE nullif(s.task_id, '') IS NULL
 ),
 del_seed AS (
  SELECT e.id, e.session_id, (e.delegation IS NOT NULL) AS follow_session
  FROM own_execs p JOIN execution e ON e.parent_execution_id = p.id
  WHERE e.kind = 'child_agent' OR e.delegation IS NOT NULL
  UNION
  SELECT e.id, e.session_id, true
  FROM own_execs p JOIN execution e ON e.delegation->>'parentExecutionId' = p.id WHERE e.delegation IS NOT NULL
  UNION
  SELECT e.id, e.session_id, true
  FROM (SELECT $1 AS session_id) p JOIN execution e ON e.delegation->>'parentSessionId' = p.session_id WHERE e.delegation IS NOT NULL
  UNION
  SELECT e.id, e.session_id, true FROM delegated_sessions s JOIN execution e ON e.session_id = s.id WHERE e.session_id <> $1
 ),
 del_tree AS (
  SELECT id, session_id, follow_session FROM del_seed
  UNION
  SELECT e.id, e.session_id, (dt.follow_session OR e.delegation IS NOT NULL)
  FROM del_tree dt
  CROSS JOIN LATERAL (
   SELECT id, session_id, delegation FROM execution WHERE parent_execution_id = dt.id
   UNION ALL
   SELECT id, session_id, delegation FROM execution WHERE delegation IS NOT NULL AND delegation->>'parentExecutionId' = dt.id
   UNION ALL
   SELECT e.id, e.session_id, e.delegation FROM execution e
   WHERE dt.follow_session AND e.session_id = dt.session_id AND e.task_id IS NULL AND e.session_id <> $1
  ) e
 ),
 -- LATERAL ... OFFSET 0: one index lookup per id. The id lists carry no row estimates, and a plain join read the whole
 -- task table and compared every task with every spawned one.
 spawned_task_roots AS MATERIALIZED (
  SELECT t.id FROM (SELECT id FROM own_execs UNION SELECT id FROM del_tree) e
  CROSS JOIN LATERAL (SELECT id FROM task WHERE created_by_execution_id = e.id OFFSET 0) t
  UNION
  SELECT t.id FROM (SELECT $1 UNION SELECT session_id FROM del_tree WHERE session_id IS NOT NULL) s(session_id)
  CROSS JOIN LATERAL (SELECT id FROM task WHERE created_by_session_id = s.session_id OFFSET 0) t
 ),
 spawned_tasks AS (
  SELECT t.id, t.code, t.title, t.state, t.project_id, t.seq
  FROM spawned_task_roots x
  CROSS JOIN LATERAL (SELECT id, code, title, state::text AS state, project_id, seq FROM task WHERE id = x.id OFFSET 0) t
  WHERE t.id IS DISTINCT FROM (SELECT nullif(task_id, '') FROM session WHERE id = $1)
 ),
 spawned_task_ids AS MATERIALIZED (SELECT id FROM spawned_tasks),
 spawned_sessions AS MATERIALIZED (
  SELECT st.id AS task_id, d.id AS session_id
  FROM spawned_task_ids st
  JOIN session d ON d.task_id = st.id
 ),
 spawned_runs AS MATERIALIZED (
  -- By key for each row, as spawned_task_roots: a plain join walked the runs of every task.
  SELECT st.id AS task_id, e.id
  FROM spawned_task_ids st
  CROSS JOIN LATERAL (SELECT id FROM execution WHERE task_id = st.id OFFSET 0) e
  UNION
  SELECT ss.task_id, e.id
  FROM spawned_sessions ss
  CROSS JOIN LATERAL (SELECT id, task_id FROM execution WHERE session_id = ss.session_id OFFSET 0) e
  WHERE e.task_id IS NULL
 ),
 spawned_execs AS (
  SELECT task_id, id AS exec_id FROM spawned_runs
  UNION
  SELECT sr.task_id, e.id AS exec_id
  FROM spawned_runs sr
  CROSS JOIN LATERAL (SELECT id, kind FROM execution WHERE parent_execution_id = sr.id OFFSET 0) e
  WHERE e.kind = 'tool_run'
 ),
 classified AS (
  SELECT 'spawned_task'::text AS scope, task_id AS scope_key, exec_id AS leaf_id FROM spawned_execs
  UNION
  -- Set differences, not NOT EXISTS: the lists carry no row estimates, and under row security an anti join over them
  -- was planned as a nested loop (9k own runs x 15k spawned: 45 s, the whole read timed out).
  SELECT 'delegated'::text AS scope, ''::text AS scope_key, id AS leaf_id
  FROM (SELECT id FROM del_tree EXCEPT SELECT exec_id FROM spawned_execs) delegated
  UNION
  SELECT 'own'::text AS scope, ''::text AS scope_key, id AS leaf_id
  FROM (SELECT id FROM own_execs EXCEPT SELECT exec_id FROM spawned_execs EXCEPT SELECT id FROM del_tree) own
 ),
 scoped_leaves AS (
  SELECT scope, scope_key, leaf_id FROM classified WHERE NOT $2
  UNION
  SELECT 'spawned'::text AS scope, ''::text AS scope_key, exec_id AS leaf_id FROM spawned_execs WHERE NOT $2
  UNION
  SELECT 'total'::text AS scope, ''::text AS scope_key, leaf_id FROM (
   SELECT id AS leaf_id FROM own_execs UNION SELECT id FROM del_tree UNION SELECT exec_id FROM spawned_execs
  ) total
 )
SELECT
 coalesce((SELECT array_agg(scope ORDER BY scope, scope_key, leaf_id) FROM scoped_leaves), '{}')::text[] AS scopes,
 coalesce((SELECT array_agg(scope_key ORDER BY scope, scope_key, leaf_id) FROM scoped_leaves), '{}')::text[] AS scope_keys,
 coalesce((SELECT array_agg(leaf_id ORDER BY scope, scope_key, leaf_id) FROM scoped_leaves), '{}')::text[] AS leaf_ids,
 coalesce((SELECT jsonb_agg(jsonb_build_object('taskId', id, 'code', code, 'title', title, 'state', state, 'projectId', project_id) ORDER BY seq ASC, id ASC) FROM spawned_tasks WHERE NOT $2), '[]')::jsonb AS spawned_tasks
$function$;

CREATE OR REPLACE FUNCTION public.fleet_session_summary_event()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE prev text := current_setting('fleet.project_ids', true);
BEGIN
 PERFORM set_config('fleet.project_ids', '*', true);
 INSERT INTO session_summary (session_id, activity_at)
 SELECT n.session_id, max(n.updated_at) FROM new_rows n
 WHERE n.session_id IS NOT NULL AND NOT n.delta AND EXISTS (SELECT 1 FROM session s WHERE s.id = n.session_id)
 GROUP BY n.session_id
 ON CONFLICT (session_id) DO UPDATE SET activity_at = greatest(session_summary.activity_at, excluded.activity_at);
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN NULL;
EXCEPTION WHEN OTHERS THEN
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true); RAISE;
END;
$function$;

CREATE OR REPLACE FUNCTION public.fleet_session_summary_execution()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE prev text := current_setting('fleet.project_ids', true); r record; sid text;
BEGIN
 PERFORM set_config('fleet.project_ids', '*', true);
 IF TG_OP = 'UPDATE' AND OLD.session_id IS DISTINCT FROM NEW.session_id THEN
  -- A run moved between sessions: both are counted again.
  IF OLD.session_id IS NOT NULL THEN PERFORM fleet_session_summary_recount(OLD.session_id); END IF;
  IF NEW.session_id IS NOT NULL THEN PERFORM fleet_session_summary_recount(NEW.session_id); END IF;
  PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
  RETURN NULL;
 END IF;
 IF TG_OP = 'DELETE' THEN sid := OLD.session_id; ELSE sid := NEW.session_id; END IF;
 IF sid IS NOT NULL THEN
  INSERT INTO session_summary (session_id) SELECT sid WHERE EXISTS (SELECT 1 FROM session WHERE id = sid) ON CONFLICT (session_id) DO NOTHING;
  IF TG_OP = 'INSERT' THEN
   UPDATE session_summary SET executions = executions + 1,
    activity_at = greatest(activity_at, NEW.started_at, NEW.ended_at) WHERE session_id = sid;
  ELSIF TG_OP = 'UPDATE' THEN
   UPDATE session_summary SET activity_at = greatest(activity_at, NEW.started_at, NEW.ended_at) WHERE session_id = sid;
  ELSE
   UPDATE session_summary SET executions = (SELECT count(*) FROM execution e WHERE e.session_id = sid) WHERE session_id = sid;
  END IF;
  IF (TG_OP = 'DELETE' AND OLD.kind = 'agent_run') OR (TG_OP <> 'DELETE' AND NEW.kind = 'agent_run') THEN
   SELECT e.id, e.state::text AS state, e.harness INTO r FROM execution e WHERE e.session_id = sid AND e.kind = 'agent_run' ORDER BY e.seq DESC LIMIT 1;
   UPDATE session_summary SET state = coalesce(r.state, 'idle'), state_execution_id = r.id, harness = r.harness WHERE session_id = sid;
  END IF;
 END IF;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN NULL;
EXCEPTION WHEN OTHERS THEN
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true); RAISE;
END;
$function$;

CREATE OR REPLACE FUNCTION public.fleet_session_summary_message()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE prev text := current_setting('fleet.project_ids', true);
BEGIN
 PERFORM set_config('fleet.project_ids', '*', true);
 INSERT INTO session_summary (session_id, activity_at)
 SELECT n.session_id, max(n.updated_at) FROM new_rows n
 WHERE n.session_id IS NOT NULL AND EXISTS (SELECT 1 FROM session s WHERE s.id = n.session_id)
 GROUP BY n.session_id
 ON CONFLICT (session_id) DO UPDATE SET activity_at = greatest(session_summary.activity_at, excluded.activity_at);
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN NULL;
EXCEPTION WHEN OTHERS THEN
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true); RAISE;
END;
$function$;

CREATE OR REPLACE FUNCTION public.fleet_session_summary_question()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE prev text := current_setting('fleet.project_ids', true); sid text;
BEGIN
 PERFORM set_config('fleet.project_ids', '*', true);
 FOREACH sid IN ARRAY ARRAY[CASE WHEN TG_OP <> 'INSERT' THEN OLD.session_id END, CASE WHEN TG_OP <> 'DELETE' THEN NEW.session_id END] LOOP
  IF sid IS NOT NULL THEN
   INSERT INTO session_summary (session_id) SELECT sid WHERE EXISTS (SELECT 1 FROM session WHERE id = sid) ON CONFLICT (session_id) DO NOTHING;
   UPDATE session_summary SET open_questions = (SELECT count(*) FROM question q WHERE q.session_id = sid AND q.state = 'open') WHERE session_id = sid;
  END IF;
 END LOOP;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN NULL;
EXCEPTION WHEN OTHERS THEN
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true); RAISE;
END;
$function$;

CREATE OR REPLACE FUNCTION public.fleet_session_summary_recount(sid text)
 RETURNS void
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE prev text := current_setting('fleet.project_ids', true);
BEGIN
 PERFORM set_config('fleet.project_ids', '*', true);
 INSERT INTO session_summary (session_id, state, state_execution_id, harness, activity_at, executions, open_questions)
 SELECT d.id, coalesce(r.state::text, 'idle'), r.id, r.harness,
  greatest(d.updated_at, ex.last_at, (SELECT max(m.updated_at) FROM message m WHERE m.session_id = d.id),
   (SELECT max(v.updated_at) FROM event v WHERE v.session_id = d.id AND NOT v.delta)),
  coalesce(ex.n, 0), (SELECT count(*) FROM question q WHERE q.session_id = d.id AND q.state = 'open')
 FROM session d
 LEFT JOIN LATERAL (SELECT e.id, e.state, e.harness FROM execution e WHERE e.session_id = d.id AND e.kind = 'agent_run' ORDER BY e.seq DESC LIMIT 1) r ON true
 LEFT JOIN LATERAL (SELECT count(*) AS n, max(greatest(e.started_at, e.ended_at)) AS last_at FROM execution e WHERE e.session_id = d.id) ex ON true
 WHERE d.id = sid
 ON CONFLICT (session_id) DO UPDATE SET state = excluded.state, state_execution_id = excluded.state_execution_id, harness = excluded.harness,
  activity_at = excluded.activity_at, executions = excluded.executions, open_questions = excluded.open_questions;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
EXCEPTION WHEN OTHERS THEN
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true); RAISE;
END;
$function$;

CREATE OR REPLACE FUNCTION public.fleet_session_summary_session()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
BEGIN
 -- A new session is counted in full: its runs may have been written before it in the same transaction.
 IF TG_OP = 'INSERT' THEN PERFORM fleet_session_summary_recount(NEW.id); RETURN NULL; END IF;
 INSERT INTO session_summary (session_id, activity_at) VALUES (NEW.id, NEW.updated_at)
 ON CONFLICT (session_id) DO UPDATE SET activity_at = greatest(session_summary.activity_at, excluded.activity_at);
 RETURN NULL;
END;
$function$;

CREATE OR REPLACE FUNCTION public.fleet_show_deleted()
 RETURNS boolean
 LANGUAGE sql
 STABLE
AS $function$ SELECT coalesce(current_setting('fleet.deleted', true), '') = 'on' $function$;

CREATE OR REPLACE FUNCTION public.fleet_spend_execution_changed(o execution, n execution)
 RETURNS boolean
 LANGUAGE sql
 IMMUTABLE
AS $function$
 SELECT (o.kind, o.state, o.project_id, o.task_id, o.session_id, o.bot_id, o.experiment_id, o.system_actor, o.profile_id, o.model, o.host_id, o.account_id, o.harness, o.started_at, o.tombstoned_at, o.data->>'connection', o.data->>'tool')
    IS DISTINCT FROM
    (n.kind, n.state, n.project_id, n.task_id, n.session_id, n.bot_id, n.experiment_id, n.system_actor, n.profile_id, n.model, n.host_id, n.account_id, n.harness, n.started_at, n.tombstoned_at, n.data->>'connection', n.data->>'tool')
$function$;

CREATE OR REPLACE FUNCTION public.fleet_spend_items(p_kind text, by_tokens boolean, free_call boolean, is_sub boolean, direct_currency text, direct_amount numeric, conn_subject text, conn_unit text, conn_amount numeric, has_conn_cost boolean, p_model text, p_at timestamp with time zone, tin bigint, tout bigint, cache_read bigint, cache_write bigint, tokens_long jsonb)
 RETURNS TABLE(subject text, unit text, rate numeric, currency text, cost_basis text, amount numeric, price_id text, obs_ms bigint, unpriced bigint)
 LANGUAGE sql
 STABLE
AS $function$
 -- What one run or call cost: the one place that turns usage into money (docs/designs/fleet-analytics.md, Price table).
 -- unpriced marks a part without a known price, so the sum is a lower bound.
 WITH used AS (
  SELECT v.unit, v.tokens, CASE WHEN p_kind = 'tool_run' THEN CASE WHEN x.short OR v.unit = 'cache_write_tokens' AND p_model LIKE 'claude-%' THEN 0 ELSE v.tokens END
    WHEN tokens_long IS NOT NULL THEN coalesce((tokens_long->>v.unit)::bigint, 0) WHEN x.short OR fleet_long_context(p_model) IS NULL THEN 0 END AS long
   , CASE WHEN p_kind = 'tool_run' THEN coalesce((SELECT sum(k.value::bigint) FROM jsonb_each_text(tokens_long) k WHERE k.key ~ ('^[a-z]+_' || v.unit || '$')), 0) ELSE 0 END AS named
  FROM (SELECT coalesce(fleet_long_tokens(p_model, true, tin, tout, cache_read, cache_write), '{}') = '{}' AS short OFFSET 0) x
  CROSS JOIN (VALUES ('input_tokens', tin), ('output_tokens', tout), ('cache_read_tokens', cache_read), ('cache_write_tokens', cache_write)) v(unit, tokens)
  WHERE by_tokens AND v.tokens > 0
 ), parts AS (
  -- units: the price units that fit, the most exact one first. A call names its tokens by kind in tokens_long.
  -- An API call's cache write is kept for 5 minutes, unless the call asked for more; the harness's is kept for an hour
  SELECT p_model AS subject, CASE WHEN p_kind = 'tool_run' AND u.unit = 'cache_write_tokens' THEN ARRAY['5m_' || u.unit, u.unit] ELSE ARRAY[u.unit] END AS units,
   u.tokens - greatest(coalesce(u.long, 0), u.named) AS n FROM used u
  UNION ALL SELECT p_model, ARRAY['long_' || u.unit, u.unit], CASE WHEN u.long > 0 THEN u.long - u.named ELSE u.long END FROM used u
  UNION ALL SELECT p_model, CASE WHEN u.long > 0 THEN ARRAY[split_part(k.key, '_', 1) || '_long_' || u.unit, 'long_' || u.unit] ELSE '{}' END || ARRAY[k.key, u.unit], k.value::bigint
   FROM used u, jsonb_each_text(tokens_long) k WHERE u.named > 0 AND k.key ~ ('^[a-z]+_' || u.unit || '$')
  UNION ALL SELECT conn_subject, ARRAY[conn_unit], conn_amount WHERE NOT by_tokens AND NOT free_call AND direct_currency IS NULL
 )
 SELECT coalesce(p.subject, x.subject), coalesce(p.unit, x.units[1]), p.price, p.currency, CASE WHEN p.id IS NOT NULL THEN CASE WHEN is_sub THEN 'subscription' ELSE 'estimated' END END,
  p.price * x.n, p.id, (extract(epoch FROM p.observed_at) * 1000)::bigint, (p.id IS NULL)::int::bigint
 FROM parts x LEFT JOIN LATERAL (
  SELECT f.* FROM unnest(x.units) WITH ORDINALITY o(unit, choice) CROSS JOIN LATERAL fleet_price(x.subject, o.unit, p_at) f
  WHERE x.n IS NOT NULL ORDER BY o.choice LIMIT 1
 ) p ON true
 WHERE x.n > 0 OR NOT by_tokens
 UNION ALL
 SELECT conn_subject, direct_currency, NULL, direct_currency, CASE WHEN is_sub THEN 'subscription' ELSE 'measured' END, direct_amount, NULL, NULL, 0
 WHERE NOT by_tokens AND direct_currency IS NOT NULL
 UNION ALL
 -- Not recorded: whether requests were long, which kind the tokens were, or how long the cache was kept, where that has a rate of its own.
 -- Google names all tokens of the picture; the rest has no kind and is charged at the rate for text and thinking, the only
 -- other output rate, which is how it is priced above.
 SELECT p_model, 'at least', NULL, NULL, NULL, NULL, NULL, NULL, 1
 WHERE EXISTS (SELECT 1 FROM (VALUES (p_model), (nullif(fleet_model_undated(p_model), p_model))) m(subject) CROSS JOIN LATERAL (
   SELECT e.unit, split_part(e.unit, '_', 1) AS kind FROM price_entry e
   WHERE e.subject = m.subject AND e.unit NOT IN ('input_tokens', 'output_tokens', 'cache_read_tokens', 'cache_write_tokens') AND e.effective_from <= greatest(p_at, e.observed_at) OFFSET 0) p JOIN used u
  ON p.unit IN (p.kind || '_' || u.unit, p.kind || '_long_' || u.unit) AND CASE p.kind WHEN 'long' THEN u.long IS NULL AND p.unit = 'long_' || u.unit
   WHEN '5m' THEN p_kind = 'tool_run' AND p.unit = '5m_' || u.unit WHEN '12h' THEN true ELSE u.tokens > u.named AND p.kind IN ('text', 'image', 'audio', 'video')
    AND NOT (u.unit = 'output_tokens' AND coalesce(tokens_long ? 'image_output_tokens', false)) END)
 UNION ALL
 SELECT p_model, 'no usage', NULL, NULL, NULL, NULL, NULL, NULL, 1
 WHERE p_kind IN ('agent_run', 'child_agent') AND NOT has_conn_cost AND coalesce(tin, tout, cache_read, cache_write) IS NULL
$function$;

CREATE OR REPLACE FUNCTION public.fleet_spend_totals_changed(o execution_totals, n execution_totals)
 RETURNS boolean
 LANGUAGE sql
 IMMUTABLE
AS $function$
 SELECT (to_jsonb(o) - ARRAY['execution_id','computed_at','rate_limit_last','rate_limit_last_basis'])
    IS DISTINCT FROM
    (to_jsonb(n) - ARRAY['execution_id','computed_at','rate_limit_last','rate_limit_last_basis'])
$function$;

CREATE OR REPLACE FUNCTION public.fleet_task_derived(p_task text)
 RETURNS void
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$ DECLARE prev text := current_setting('fleet.project_ids', true); BEGIN IF p_task IS NULL THEN RETURN; END IF; PERFORM set_config('fleet.project_ids', '*', true); PERFORM task_derived_recompute(p_task); PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true); END $function$;

CREATE OR REPLACE FUNCTION public.fleet_task_derived_touch()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$ DECLARE a text; b text; BEGIN IF TG_TABLE_NAME = 'task' THEN PERFORM fleet_task_derived(NEW.id); RETURN NULL; END IF; IF TG_OP <> 'INSERT' THEN a := OLD.task_id; END IF; IF TG_OP <> 'DELETE' THEN b := NEW.task_id; END IF; IF a IS NOT NULL AND b IS NOT NULL AND a <> b THEN PERFORM fleet_task_derived(least(a, b)); PERFORM fleet_task_derived(greatest(a, b)); ELSE PERFORM fleet_task_derived(coalesce(b, a)); END IF; RETURN NULL; END $function$;

CREATE OR REPLACE FUNCTION public.fleet_task_hidden_lineage_count(tid text)
 RETURNS bigint
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE
 prev text := current_setting('fleet.project_ids', true);
 vis_n bigint := 0;
 all_n bigint := 0;
 pass_n int;
 cur_n bigint;
BEGIN
 IF coalesce(tid, '') = '' OR NOT EXISTS (SELECT 1 FROM task WHERE id = tid) THEN
  RETURN 0;
 END IF;
 BEGIN
  FOR pass_n IN 0..1 LOOP
   IF pass_n = 1 THEN
    PERFORM set_config('fleet.project_ids', '*', true);
   END IF;
   -- The lineage the page shows, so both passes count the same rows and use its indexed lookups.
   SELECT jsonb_array_length(l.spawned_tasks)
        + (SELECT count(*)
           FROM unnest(l.scopes, l.leaf_ids) d(scope, id)
           JOIN execution e ON e.id = d.id
           LEFT JOIN execution_totals t ON t.execution_id = e.id
           WHERE d.scope = 'delegated'
             AND e.kind NOT IN ('pipeline_run', 'pipeline_step')
             AND NOT (e.kind = 'child_agent' AND t.execution_id IS NULL))
   INTO cur_n
   FROM fleet_task_resource_lineage(tid, false) l;
   IF pass_n = 0 THEN
    vis_n := coalesce(cur_n, 0);
   ELSE
    all_n := coalesce(cur_n, 0);
   END IF;
  END LOOP;
 EXCEPTION WHEN OTHERS THEN
  PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
  RAISE;
 END;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN greatest(0::bigint, all_n - vis_n);
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_task_resource_lineage(row_id text, total_only boolean)
 RETURNS TABLE(scopes text[], scope_keys text[], leaf_ids text[], spawned_tasks jsonb)
 LANGUAGE sql
 STABLE
AS $function$
WITH RECURSIVE
 candidate_sessions AS (
  SELECT DISTINCT session_id FROM execution WHERE task_id = $1 AND session_id IS NOT NULL
 ),
 first_task AS (
  SELECT DISTINCT ON (e.session_id) e.session_id, e.task_id
  FROM execution e
  WHERE e.task_id IS NOT NULL AND e.session_id IN (SELECT session_id FROM candidate_sessions)
  ORDER BY e.session_id, e.seq
 ),
 direct_sessions AS (
  SELECT id AS session_id FROM session WHERE task_id = $1 AND parent_execution_id IS NULL
  UNION
  SELECT s.id FROM first_task f JOIN session s ON s.id = f.session_id
  WHERE f.task_id = $1 AND nullif(s.task_id, '') IS NULL AND s.parent_execution_id IS NULL
 ),
 own_roots AS MATERIALIZED (
  SELECT e.id, e.session_id FROM execution e
  WHERE e.task_id = $1 AND e.kind <> 'child_agent' AND e.delegation IS NULL
  UNION
  SELECT e.id, e.session_id FROM direct_sessions s JOIN execution e ON e.session_id = s.session_id
  WHERE e.task_id IS NULL AND e.kind <> 'child_agent' AND e.delegation IS NULL
 ),
 own_execs AS (
  SELECT id, session_id FROM own_roots
  UNION
  SELECT e.id, e.session_id FROM own_roots p JOIN execution e ON e.parent_execution_id = p.id
  WHERE e.kind = 'tool_run' AND e.delegation IS NULL
 ),
 delegated_sessions AS (
  SELECT id FROM session WHERE parent_execution_id = ANY(ARRAY(SELECT id FROM own_execs))
  UNION
  SELECT id FROM session WHERE created_by_execution_id = ANY(ARRAY(SELECT id FROM own_execs))
  AND nullif(task_id, '') IS NULL
  UNION
  SELECT id FROM session WHERE created_by_session_id = ANY(ARRAY(SELECT session_id FROM direct_sessions))
  AND nullif(task_id, '') IS NULL
 ),
 del_seed AS (
  -- Resolve children by parent before filtering. An unrestricted join can
  -- scan the broad runner and delegation indexes for every requested task.
  SELECT e.id, e.session_id, e.has_delegation AS follow_session
  FROM own_execs p
  CROSS JOIN LATERAL (
   SELECT id, session_id, kind, delegation IS NOT NULL AS has_delegation
   FROM execution
   WHERE parent_execution_id = p.id
   OFFSET 0
  ) e
  WHERE e.kind = 'child_agent' OR e.has_delegation
  UNION
  SELECT e.id, e.session_id, true
  FROM own_execs p JOIN execution e ON e.delegation->>'parentExecutionId' = p.id WHERE e.delegation IS NOT NULL
  UNION
  SELECT e.id, e.session_id, true
  FROM (SELECT session_id FROM direct_sessions) p JOIN execution e ON e.delegation->>'parentSessionId' = p.session_id WHERE e.delegation IS NOT NULL
  UNION
  SELECT e.id, e.session_id, true FROM delegated_sessions s JOIN execution e ON e.session_id = s.id
  UNION
  SELECT e.id, e.session_id, false
  FROM execution e JOIN task t ON t.id = e.review_task_id AND t.project_id IS NOT DISTINCT FROM e.project_id
  WHERE e.review_task_id = $1
  UNION
  -- A pipeline that an outside agent started for the task. The call's record names the task, the run does not; the record's
  -- History entry has the index from the task to it. The id is cut out in its own step: under row security a condition with
  -- substr() reaches no index, so each call would read the whole execution table.
  SELECT e.id, e.session_id, false
  FROM (SELECT substr(subject, 11) AS call_id FROM activity WHERE task_id = $1 AND subject LIKE 'execution:call:hub:%' OFFSET 0) a
  CROSS JOIN LATERAL (SELECT id, session_id, kind FROM execution WHERE parent_execution_id = a.call_id OFFSET 0) e
  WHERE e.kind = 'pipeline_run'
 ),
 del_tree AS (
  SELECT id, session_id, follow_session FROM del_seed
  UNION
  SELECT e.id, e.session_id, (dt.follow_session OR e.delegation IS NOT NULL)
  FROM del_tree dt
  CROSS JOIN LATERAL (
   SELECT id, session_id, delegation FROM execution WHERE parent_execution_id = dt.id
   UNION ALL
   SELECT id, session_id, delegation FROM execution WHERE delegation IS NOT NULL AND delegation->>'parentExecutionId' = dt.id
   UNION ALL
   SELECT e.id, e.session_id, e.delegation FROM execution e
   WHERE dt.follow_session AND e.session_id = dt.session_id AND e.task_id IS NULL AND e.session_id NOT IN (SELECT session_id FROM direct_sessions)
  ) e
 ),
 spawned_tasks AS (
  -- Resolve both creator keys once; a task matching both links still contributes one row.
  SELECT id, code, title, state::text AS state, project_id, seq
  FROM task
  WHERE id <> $1 AND (
   created_by_execution_id = ANY(ARRAY(SELECT id FROM own_execs UNION SELECT id FROM del_tree))
   OR created_by_session_id = ANY(ARRAY(
    SELECT session_id FROM direct_sessions
    UNION SELECT session_id FROM own_execs WHERE session_id IS NOT NULL
    UNION SELECT session_id FROM del_tree WHERE session_id IS NOT NULL))
  )
 ),
 spawned_task_ids AS MATERIALIZED (SELECT id FROM spawned_tasks),
 spawned_sessions AS MATERIALIZED (
  SELECT st.id AS task_id, d.id AS session_id
  FROM spawned_task_ids st
  JOIN session d ON d.task_id = st.id
 ),
 spawned_runs AS MATERIALIZED (
  -- By key for each row, as del_seed: a plain join reads the whole execution table once per branch.
  SELECT st.id AS task_id, e.id
  FROM spawned_task_ids st
  CROSS JOIN LATERAL (SELECT id FROM execution WHERE task_id = st.id OFFSET 0) e
  UNION
  SELECT ss.task_id, e.id
  FROM spawned_sessions ss
  CROSS JOIN LATERAL (SELECT id, task_id FROM execution WHERE session_id = ss.session_id OFFSET 0) e
  WHERE e.task_id IS NULL
 ),
 spawned_execs AS (
  SELECT task_id, id AS exec_id FROM spawned_runs
  UNION
  SELECT sr.task_id, e.id AS exec_id
  FROM spawned_runs sr
  CROSS JOIN LATERAL (SELECT id, kind FROM execution WHERE parent_execution_id = sr.id OFFSET 0) e
  WHERE e.kind = 'tool_run'
 ),
 classified AS (
  SELECT 'spawned_task'::text AS scope, task_id AS scope_key, exec_id AS leaf_id FROM spawned_execs
  UNION
  SELECT 'delegated'::text AS scope, ''::text AS scope_key, id AS leaf_id
  FROM del_tree
  WHERE NOT EXISTS (SELECT 1 FROM spawned_execs s WHERE s.exec_id = del_tree.id)
  UNION
  SELECT 'own'::text AS scope, ''::text AS scope_key, id AS leaf_id
  FROM own_execs
  WHERE NOT EXISTS (SELECT 1 FROM spawned_execs s WHERE s.exec_id = own_execs.id) AND NOT EXISTS (SELECT 1 FROM del_tree t WHERE t.id = own_execs.id)
 ),
 scoped_leaves AS (
  SELECT scope, scope_key, leaf_id FROM classified WHERE NOT $2
  UNION
  SELECT 'spawned'::text AS scope, ''::text AS scope_key, exec_id AS leaf_id FROM spawned_execs WHERE NOT $2
  UNION
  SELECT 'total'::text AS scope, ''::text AS scope_key, leaf_id FROM (
   SELECT id AS leaf_id FROM own_execs UNION SELECT id FROM del_tree UNION SELECT exec_id FROM spawned_execs
  ) total
 )
SELECT
 coalesce((SELECT array_agg(scope ORDER BY scope, scope_key, leaf_id) FROM scoped_leaves), '{}')::text[] AS scopes,
 coalesce((SELECT array_agg(scope_key ORDER BY scope, scope_key, leaf_id) FROM scoped_leaves), '{}')::text[] AS scope_keys,
 coalesce((SELECT array_agg(leaf_id ORDER BY scope, scope_key, leaf_id) FROM scoped_leaves), '{}')::text[] AS leaf_ids,
 coalesce((SELECT jsonb_agg(jsonb_build_object('taskId', id, 'code', code, 'title', title, 'state', state, 'projectId', project_id) ORDER BY seq ASC, id ASC) FROM spawned_tasks WHERE NOT $2), '[]')::jsonb AS spawned_tasks
$function$;

CREATE OR REPLACE FUNCTION public.fleet_task_span()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE task text; n text; since timestamptz := now(); a jsonb; at bigint := (extract(epoch FROM now()) * 1000000)::bigint; ended boolean := false; old_scope text;
BEGIN
 IF TG_TABLE_NAME = 'task_delivery_result' THEN
  IF TG_OP = 'UPDATE' THEN
   IF NEW.proof->>'stage' IS NOT DISTINCT FROM OLD.proof->>'stage' THEN RETURN NULL; END IF;
  END IF;
  task := NEW.task_id;
  n := 'task.delivery.' || coalesce(nullif(NEW.proof->>'stage', ''), 'unknown');
  a := jsonb_build_object('fleet.pr', NEW.proof->>'number', 'fleet.merged_at', NEW.proof->>'mergedAt', 'fleet.release', NEW.proof->>'release');
 ELSIF TG_OP = 'INSERT' THEN
  task := NEW.id;
  n := 'task.created';
  a := jsonb_build_object('fleet.next_state', NEW.state, 'fleet.next_wait_reason', NEW.wait_reason);
 ELSE
  IF (NEW.state, NEW.pause_reason, NEW.wait_reason) IS NOT DISTINCT FROM (OLD.state, OLD.pause_reason, OLD.wait_reason) THEN RETURN NULL; END IF;
  task := NEW.id;
  n := 'task.' || OLD.state;
  since := OLD.state_at;
  a := jsonb_build_object('fleet.wait_reason', OLD.wait_reason, 'fleet.pause_reason', OLD.pause_reason, 'fleet.held_by', OLD.held_by,
   'fleet.waited_on', CASE OLD.wait_reason
     WHEN 'question' THEN (SELECT string_agg(concat_ws(' for ', q.code, q.addressed_to), ', ' ORDER BY q.seq) FROM question q WHERE q.task_id = NEW.id AND (q.state = 'open' OR q.updated_at >= OLD.state_at))
     WHEN 'dependency' THEN (SELECT string_agg(t.code, ', ' ORDER BY t.code) FROM task_dependency d JOIN task t ON t.id = d.depends_on_task_id WHERE d.task_id = NEW.id AND d.kind = 'blocks')
    END,
   'fleet.next_state', NEW.state, 'fleet.next_wait_reason', NEW.wait_reason);
 END IF;
 IF TG_TABLE_NAME = 'task' AND TG_OP = 'UPDATE' THEN
  ended := NEW.state IN ('completed', 'failed', 'cancelled') AND NEW.state <> OLD.state;
 END IF;
 -- The insert is written here, not through fleet_enqueue_wake: an older release puts back its own copy of that function,
 -- which refuses this channel, and every task write would fail.
 old_scope := current_setting('fleet.project_ids', true);
 PERFORM set_config('fleet.project_ids', '*', true);
 INSERT INTO wake_outbox(channel, payload) VALUES ('fleet_task_span', jsonb_build_object('name', n, 'task', task, 'project', NEW.project_id, 'start', (extract(epoch FROM since) * 1000000)::bigint, 'end', at, 'attrs', jsonb_strip_nulls(a))::text);
 -- An end state never ends, so it has its own instant span.
 IF ended THEN
  INSERT INTO wake_outbox(channel, payload) VALUES ('fleet_task_span', jsonb_build_object('name', 'task.' || NEW.state, 'task', task, 'project', NEW.project_id, 'start', at, 'end', at)::text);
 END IF;
 PERFORM set_config('fleet.project_ids', coalesce(old_scope, ''), true);
 RETURN NULL;
EXCEPTION WHEN OTHERS THEN
 -- Telemetry never stops a task write: the span is lost and the subtransaction puts fleet.project_ids back.
 RAISE WARNING 'fleet_task_span: span lost: %', SQLERRM;
 RETURN NULL;
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_task_spend_change()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
 -- The change policy checks the execution's current visibility at read time.
 INSERT INTO change (kind, id, project_id, op, holder)
 SELECT 'task-spend', e.id, e.project_id, 'U',
  CASE WHEN e.project_id IS NULL THEN e.directed_by END
 FROM execution e
 WHERE e.id = NEW.execution_id AND e.tombstoned_at IS NULL;
 IF FOUND THEN
  PERFORM fleet_enqueue_wake('fleet_change', '');
 END IF;
 RETURN NULL;
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_task_state_at()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$ BEGIN IF (NEW.state, NEW.pause_reason, NEW.wait_reason) IS DISTINCT FROM (OLD.state, OLD.pause_reason, OLD.wait_reason) THEN NEW.state_at := now(); END IF; RETURN NEW; END $function$;

CREATE OR REPLACE FUNCTION public.fleet_token_count(v jsonb)
 RETURNS bigint
 LANGUAGE sql
 IMMUTABLE
AS $function$
 SELECT CASE WHEN jsonb_typeof(v)='number' AND v::text ~ '^[0-9]{1,18}$' THEN v::text::bigint END
$function$;

CREATE OR REPLACE FUNCTION public.fleet_tool_call_day(at timestamp with time zone)
 RETURNS boolean
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
 day_utc date := (at AT TIME ZONE 'UTC')::date;
 today date := (now() AT TIME ZONE 'UTC')::date;
 partition_name text := 'tool_call_telemetry_' || to_char(day_utc, 'YYYYMMDD');
BEGIN
 IF current_setting('fleet.project_ids', true) IS DISTINCT FROM '*' THEN
  RAISE EXCEPTION 'tool telemetry maintenance requires system scope';
 END IF;
 IF day_utc IS NULL OR day_utc < today - 13 OR day_utc > today + 1 THEN
  RETURN false;
 END IF;
 IF to_regclass('public.' || partition_name) IS NULL THEN
  PERFORM pg_advisory_xact_lock(hashtextextended('fleet.tool_call_partitions', 0));
  IF to_regclass('public.' || partition_name) IS NULL THEN
   EXECUTE format('CREATE TABLE public.%I PARTITION OF public.tool_call_telemetry FOR VALUES FROM (%L) TO (%L)',
    partition_name, day_utc::text || ' 00:00:00+00', (day_utc + 1)::text || ' 00:00:00+00');
   EXECUTE format('ALTER TABLE public.%I ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY', partition_name);
  END IF;
 END IF;
 RETURN true;
END
$function$;
REVOKE ALL ON FUNCTION fleet_tool_call_day(at timestamp with time zone) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fleet_tool_call_day(at timestamp with time zone) TO fleet_app;

CREATE OR REPLACE FUNCTION public.fleet_tool_call_prune()
 RETURNS void
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
 old_partition text;
 oldest text := 'tool_call_telemetry_' || to_char((now() AT TIME ZONE 'UTC')::date - 13, 'YYYYMMDD');
BEGIN
 IF current_setting('fleet.project_ids', true) IS DISTINCT FROM '*' THEN
  RAISE EXCEPTION 'tool telemetry maintenance requires system scope';
 END IF;
 PERFORM pg_advisory_xact_lock(hashtextextended('fleet.tool_call_partitions', 0));
 FOR old_partition IN
  SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid=i.inhrelid
  WHERE i.inhparent='public.tool_call_telemetry'::regclass AND c.relnamespace='public'::regnamespace
   AND c.relname ~ '^tool_call_telemetry_[0-9]{8}$' AND c.relname < oldest
 LOOP
  EXECUTE format('DROP TABLE public.%I', old_partition);
 END LOOP;
END
$function$;
REVOKE ALL ON FUNCTION fleet_tool_call_prune() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fleet_tool_call_prune() TO fleet_app;

CREATE OR REPLACE FUNCTION public.fleet_usage_counts(u jsonb)
 RETURNS TABLE(input_tokens bigint, output_tokens bigint, cache_read_tokens bigint, cache_write_tokens bigint, reasoning_tokens bigint)
 LANGUAGE sql
 IMMUTABLE
AS $function$
 WITH counts AS (
  SELECT fleet_token_count(coalesce(u->'input_tokens',u->'inputTokens')) AS input,
   fleet_token_count(coalesce(u->'output_tokens',u->'outputTokens')) AS output,
   fleet_token_count(coalesce(u->'cache_read_input_tokens',u->'cached_input_tokens',u->'cachedInputTokens',u->'cachedReadTokens',u->'cache_read_tokens')) AS cache_read,
   fleet_token_count(coalesce(u->'cache_creation_input_tokens',u->'cacheWriteInputTokens',u->'cachedWriteTokens',u->'cache_write_tokens')) AS cache_write,
   fleet_token_count(coalesce(u->'reasoning_output_tokens',u->'reasoningOutputTokens',u->'thought_tokens',u->'thoughtTokens',u->'output_tokens_details'->'reasoning_tokens')) AS reasoning
 )
 SELECT CASE WHEN (u ? 'cached_input_tokens' OR u ? 'cachedInputTokens') AND input IS NOT NULL
             THEN greatest(0, input - coalesce(cache_read,0)) ELSE input END,
  output, cache_read, cache_write, reasoning FROM counts
$function$;

CREATE OR REPLACE FUNCTION public.fleet_visible(p_project text)
 RETURNS boolean
 LANGUAGE sql
 STABLE PARALLEL SAFE
AS $function$
 SELECT current_setting('fleet.project_ids', true) = '*' OR coalesce(p_project, '') = ANY (string_to_array(current_setting('fleet.project_ids', true), ','))
$function$;

CREATE OR REPLACE FUNCTION public.fleet_window_leaf_count(win_from timestamp with time zone, win_to timestamp with time zone)
 RETURNS bigint
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE
 prev text := current_setting('fleet.project_ids', true);
 total_n bigint := 0;
BEGIN
 IF win_from IS NULL OR win_to IS NULL OR NOT (win_from < win_to) THEN
  RETURN 0;
 END IF;
 PERFORM set_config('fleet.project_ids', '*', true);
 BEGIN
  SELECT (SELECT count(*) FROM execution_spend WHERE started_at >= win_from AND started_at < win_to)
       + (SELECT count(*) FROM tool_call_receipt WHERE started_at >= win_from AND started_at < win_to)
  INTO total_n;
 EXCEPTION WHEN OTHERS THEN
  PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
  RAISE;
 END;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN coalesce(total_n, 0);
END $function$;

CREATE OR REPLACE FUNCTION public.fleet_write_model(eid text)
 RETURNS void
 LANGUAGE sql
AS $function$
 UPDATE execution_totals SET model=(SELECT payload->'data'->>'model' FROM event WHERE NOT delta AND execution_id=eid
  AND jsonb_typeof(payload->'data'->'model')='string' ORDER BY seq DESC LIMIT 1) WHERE execution_id=eid
$function$;

CREATE OR REPLACE FUNCTION public.fleet_write_native_observations(eid text)
 RETURNS void
 LANGUAGE sql
AS $function$
 WITH doc_evs AS MATERIALIZED (
  SELECT payload AS data, seq
  FROM event
  WHERE NOT delta AND execution_id=eid
   AND NOT (coalesce(type, '')='usage.observation' AND archive_sha256 IS NOT NULL
    AND coalesce(payload#>>'{data,fleetNormalized,lifecycle}', '')='usage.observation')
 ),
 evs AS (
  SELECT data->'data'->'fleetNormalized'->>'lifecycle' AS lc, data->'data'->'fleetNormalized'->'nativeUsage' AS u, seq
  FROM doc_evs WHERE jsonb_typeof(data->'data'->'fleetNormalized'->'nativeUsage')='object'
 ),
 calls AS (SELECT u->'last' AS u FROM evs WHERE lc='usage.observation' AND jsonb_typeof(u->'last')='object'),
 hourly AS (SELECT * FROM usage_observation_hour WHERE execution_id=eid),
 rep AS (
  SELECT CASE WHEN jsonb_typeof(u->'last')='object' THEN u->'last' ELSE u END AS u FROM evs
  WHERE lc IN ('result','turn.completed') AND NOT EXISTS (SELECT 1 FROM calls) AND NOT EXISTS (SELECT 1 FROM hourly) ORDER BY seq DESC LIMIT 1
 ),
 inc_native AS (
  SELECT CASE WHEN jsonb_typeof(u->'last')='object' THEN u->'last' ELSE u END AS u FROM evs
  WHERE coalesce(lc,'') NOT IN ('usage.observation','result','turn.completed')
   AND NOT EXISTS (SELECT 1 FROM calls) AND NOT EXISTS (SELECT 1 FROM hourly) AND NOT EXISTS (SELECT 1 FROM rep)
 ),
 inc_assistant AS (
  SELECT DISTINCT ON (mid) mu AS u FROM (
   SELECT
    coalesce(d.data->'data'->'fleetNormalized'->'message'->>'id', d.data->'data'->'message'->>'id', d.seq::text) AS mid,
    coalesce(d.data->'data'->'fleetNormalized'->'message'->'usage', d.data->'data'->'message'->'usage') AS mu,
    d.seq
   FROM doc_evs d
   WHERE NOT EXISTS (SELECT 1 FROM calls) AND NOT EXISTS (SELECT 1 FROM hourly) AND NOT EXISTS (SELECT 1 FROM rep)
    AND coalesce(d.data->'data'->'fleetNormalized'->>'lifecycle', d.data->'data'->>'type')='assistant'
    AND jsonb_typeof(d.data->'data'->'fleetNormalized'->'nativeUsage') IS DISTINCT FROM 'object'
  ) m WHERE jsonb_typeof(mu)='object' ORDER BY mid, seq DESC
 ),
 rows AS (
  SELECT reasoning_tokens AS reasoning
  FROM (SELECT u FROM calls UNION ALL SELECT u FROM rep UNION ALL SELECT u FROM inc_native UNION ALL SELECT u FROM inc_assistant) x
  CROSS JOIN LATERAL fleet_usage_counts(x.u)
  UNION ALL SELECT reasoning_tokens FROM hourly
 ), n AS (
  SELECT CASE WHEN count(*)=count(reasoning) THEN sum(reasoning) END AS reasoning FROM rows
 )
 UPDATE execution_totals SET tokens_reasoning=n.reasoning,
  tokens_reasoning_basis=CASE WHEN n.reasoning IS NULL THEN 'unavailable' ELSE 'measured' END
 FROM n WHERE execution_id=eid;
 WITH report AS (
  SELECT fleet_token_count(coalesce(payload#>'{data,fleetNormalized,native,duration_api_ms}',payload#>'{data,duration_api_ms}',payload#>'{data,native,duration_api_ms}')) AS ms
  FROM event WHERE NOT delta AND execution_id=eid
   AND coalesce(payload#>>'{data,fleetNormalized,lifecycle}',type)='result'
  ORDER BY seq DESC LIMIT 1
 ) UPDATE execution_totals SET api_ms=report.ms,
  api_ms_basis=CASE WHEN report.ms IS NULL THEN 'unavailable' ELSE 'measured' END
 FROM report WHERE execution_id=eid
$function$;

CREATE OR REPLACE FUNCTION public.fleet_write_tokens(eid text)
 RETURNS void
 LANGUAGE sql
AS $function$
 WITH doc_evs AS MATERIALIZED (
  SELECT payload AS data, seq
  FROM event
  WHERE NOT delta AND execution_id=eid
   AND NOT (coalesce(type, '')='usage.observation' AND archive_sha256 IS NOT NULL
    AND coalesce(payload#>>'{data,fleetNormalized,lifecycle}', '')='usage.observation')
 ),
 model AS (
  SELECT coalesce(t.model, e.model) AS model FROM execution e LEFT JOIN execution_totals t ON t.execution_id=e.id WHERE e.id=eid
 ),
 evs AS (
  SELECT data->'data'->'fleetNormalized'->>'lifecycle' AS lc, data->'data'->'fleetNormalized'->'nativeUsage' AS u, seq
  FROM doc_evs WHERE jsonb_typeof(data->'data'->'fleetNormalized'->'nativeUsage')='object'
 ),
 calls AS (SELECT u->'last' AS u FROM evs WHERE lc='usage.observation' AND jsonb_typeof(u->'last')='object'),
 hourly AS (SELECT * FROM usage_observation_hour WHERE execution_id=eid),
 rep AS (
  SELECT CASE WHEN jsonb_typeof(u->'last')='object' THEN u->'last' ELSE u END AS u FROM evs
  WHERE lc IN ('result','turn.completed') AND NOT EXISTS (SELECT 1 FROM calls) AND NOT EXISTS (SELECT 1 FROM hourly) ORDER BY seq DESC LIMIT 1
 ),
 inc_native AS (
  SELECT CASE WHEN jsonb_typeof(u->'last')='object' THEN u->'last' ELSE u END AS u FROM evs
  WHERE coalesce(lc,'') NOT IN ('usage.observation','result','turn.completed')
   AND NOT EXISTS (SELECT 1 FROM calls) AND NOT EXISTS (SELECT 1 FROM hourly) AND NOT EXISTS (SELECT 1 FROM rep)
 ),
 inc_assistant AS (
  SELECT DISTINCT ON (mid) mu AS u FROM (
   SELECT
    coalesce(d.data->'data'->'fleetNormalized'->'message'->>'id', d.data->'data'->'message'->>'id', d.seq::text) AS mid,
    coalesce(d.data->'data'->'fleetNormalized'->'message'->'usage', d.data->'data'->'message'->'usage') AS mu,
    d.seq
   FROM doc_evs d
   WHERE NOT EXISTS (SELECT 1 FROM calls) AND NOT EXISTS (SELECT 1 FROM hourly) AND NOT EXISTS (SELECT 1 FROM rep)
    AND coalesce(d.data->'data'->'fleetNormalized'->>'lifecycle', d.data->'data'->>'type')='assistant'
    AND jsonb_typeof(d.data->'data'->'fleetNormalized'->'nativeUsage') IS DISTINCT FROM 'object'
  ) m WHERE jsonb_typeof(mu)='object' ORDER BY mid, seq DESC
 ),
 rows AS (
  SELECT c.input_tokens, c.output_tokens, c.cache_read_tokens, c.cache_write_tokens,
   fleet_long_tokens(m.model, x.request, c.input_tokens, c.output_tokens, c.cache_read_tokens, c.cache_write_tokens) AS long
  FROM (SELECT u, true AS request FROM calls UNION ALL SELECT u, false FROM rep UNION ALL SELECT u, false FROM inc_native UNION ALL SELECT u, true FROM inc_assistant) x
  CROSS JOIN LATERAL fleet_usage_counts(x.u) c CROSS JOIN model m
  UNION ALL SELECT input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
   coalesce(long_tokens, fleet_long_tokens(m.model, false, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens)) FROM hourly CROSS JOIN model m
 ),
 n AS (
  SELECT sum(input_tokens) AS input, sum(output_tokens) AS output,
   sum(cache_read_tokens) AS cache_read, sum(cache_write_tokens) AS cache_write,
   fleet_long_sum(array_agg(long)) AS long
  FROM rows
 )
 UPDATE execution_totals SET
  tokens_input=CASE WHEN coalesce(n.input,n.output,n.cache_read,n.cache_write) IS NOT NULL THEN n.input ELSE execution_totals.tokens_input END,
  tokens_input_basis=CASE WHEN coalesce(n.input,n.output,n.cache_read,n.cache_write) IS NOT NULL THEN CASE WHEN n.input IS NULL THEN 'unavailable' ELSE 'measured' END ELSE execution_totals.tokens_input_basis END,
  tokens_output=CASE WHEN coalesce(n.input,n.output,n.cache_read,n.cache_write) IS NOT NULL THEN n.output ELSE execution_totals.tokens_output END,
  tokens_output_basis=CASE WHEN coalesce(n.input,n.output,n.cache_read,n.cache_write) IS NOT NULL THEN CASE WHEN n.output IS NULL THEN 'unavailable' ELSE 'measured' END ELSE execution_totals.tokens_output_basis END,
  tokens_cache_read=CASE WHEN coalesce(n.input,n.output,n.cache_read,n.cache_write) IS NOT NULL THEN n.cache_read ELSE execution_totals.tokens_cache_read END,
  tokens_cache_read_basis=CASE WHEN coalesce(n.input,n.output,n.cache_read,n.cache_write) IS NOT NULL THEN CASE WHEN n.cache_read IS NULL THEN 'unavailable' ELSE 'measured' END ELSE execution_totals.tokens_cache_read_basis END,
  tokens_cache_write=CASE WHEN coalesce(n.input,n.output,n.cache_read,n.cache_write) IS NOT NULL THEN n.cache_write ELSE execution_totals.tokens_cache_write END,
  tokens_cache_write_basis=CASE WHEN coalesce(n.input,n.output,n.cache_read,n.cache_write) IS NOT NULL THEN CASE WHEN n.cache_write IS NULL THEN 'unavailable' ELSE 'measured' END ELSE execution_totals.tokens_cache_write_basis END,
  tokens_long=CASE WHEN coalesce(n.input,n.output,n.cache_read,n.cache_write) IS NOT NULL THEN n.long ELSE execution_totals.tokens_long END
 FROM n WHERE execution_id=eid
$function$;

CREATE OR REPLACE FUNCTION public.host_offline_facts(p_host text)
 RETURNS TABLE(last_seen timestamp with time zone, name text)
 LANGUAGE plpgsql
 SET search_path TO 'public'
AS $function$
DECLARE prev text := current_setting('fleet.project_ids', true);
BEGIN
 -- A host record and heartbeat have no project: read them whatever the caller's scope, as hosts_list does.
 PERFORM set_config('fleet.project_ids', '*', true);
 RETURN QUERY SELECT (SELECT o.last_seen_at FROM host_observation o WHERE o.id=p_host),
  coalesce((SELECT h.payload->>'name' FROM host h WHERE h.host_id=p_host AND h.tombstoned_at IS NULL), '')::text;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
END
$function$;

CREATE OR REPLACE FUNCTION public.inventory_session_native_ids(payload jsonb)
 RETURNS SETOF text
 LANGUAGE sql
 IMMUTABLE
AS $function$
  SELECT native_id
  FROM (
    SELECT payload->>'nativeSessionId' AS native_id
    UNION SELECT payload->>'forkNativeSessionId'
    UNION SELECT n.value->>'nativeSessionId'
      FROM jsonb_each(CASE WHEN jsonb_typeof(payload->'nativeSessions') = 'object'
                           THEN payload->'nativeSessions' ELSE '{}'::jsonb END) n
  ) ids
  WHERE native_id IS NOT NULL
$function$;

CREATE OR REPLACE FUNCTION public.inventory_transcript_ref_sync()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'pg_catalog', 'public', 'pg_temp'
AS $function$
BEGIN
  IF TG_TABLE_NAME = 'execution' THEN
    IF TG_OP = 'UPDATE' THEN
      IF (NEW.data->>'nativeSessionId') IS NOT DISTINCT FROM (OLD.data->>'nativeSessionId') THEN
        RETURN NULL;
      END IF;
      DELETE FROM inventory_transcript_ref WHERE execution_id = NEW.id;
    END IF;
    IF NEW.data->>'nativeSessionId' IS NOT NULL THEN
      INSERT INTO inventory_transcript_ref (execution_id, native_id)
      VALUES (NEW.id, NEW.data->>'nativeSessionId');
    END IF;
  ELSE
    IF TG_OP = 'UPDATE' THEN
      IF (NEW.payload->'nativeSessionId') IS NOT DISTINCT FROM (OLD.payload->'nativeSessionId')
         AND (NEW.payload->'forkNativeSessionId') IS NOT DISTINCT FROM (OLD.payload->'forkNativeSessionId')
         AND (NEW.payload->'nativeSessions') IS NOT DISTINCT FROM (OLD.payload->'nativeSessions') THEN
        RETURN NULL;
      END IF;
      DELETE FROM inventory_transcript_ref WHERE session_id = NEW.id;
    END IF;
    INSERT INTO inventory_transcript_ref (session_id, native_id)
    SELECT NEW.id, native_id FROM inventory_session_native_ids(NEW.payload) AS native_id;
  END IF;
  RETURN NULL;
END
$function$;
REVOKE ALL ON FUNCTION inventory_transcript_ref_sync() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.migration_save_changes(source regclass)
 RETURNS void
 LANGUAGE plpgsql
AS $function$
-- From here to the end of the migration, every row of source that a statement changes or deletes is saved first, in the
-- same transaction (migrations/README.md, "Existing data"). A foreign key with an action carries a change on to
-- the referencing tables, so their rows are saved too.
DECLARE r record;
BEGIN
 FOR r IN
  WITH RECURSIVE touched(id) AS (
   SELECT source::oid
   UNION
   SELECT c.conrelid FROM touched t JOIN pg_constraint c ON c.confrelid = t.id AND c.contype = 'f'
   WHERE c.confdeltype IN ('c', 'n', 'd') OR c.confupdtype IN ('c', 'n', 'd'))
  SELECT id::regclass AS name, migration_save_key(id) AS key FROM touched
 LOOP
  EXECUTE format('CREATE OR REPLACE TRIGGER migration_save_update AFTER UPDATE ON %s REFERENCING OLD TABLE AS old_rows
   FOR EACH STATEMENT EXECUTE FUNCTION migration_save_old_rows(%s)', r.name, r.key);
  EXECUTE format('CREATE OR REPLACE TRIGGER migration_save_delete AFTER DELETE ON %s REFERENCING OLD TABLE AS old_rows
   FOR EACH STATEMENT EXECUTE FUNCTION migration_save_old_rows(%s)', r.name, r.key);
 END LOOP;
END $function$;
REVOKE ALL ON FUNCTION migration_save_changes(source regclass) FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.migration_save_finish()
 RETURNS void
 LANGUAGE plpgsql
AS $function$
DECLARE r record;
BEGIN
 FOR r IN SELECT tgname, tgrelid::regclass AS source FROM pg_trigger WHERE tgfoid = 'migration_save_old_rows()'::regprocedure LOOP
  -- A trigger cannot be dropped while its table waits for a deferred check.
  SET CONSTRAINTS ALL IMMEDIATE;
  EXECUTE format('DROP TRIGGER %I ON %s', r.tgname, r.source);
 END LOOP;
END $function$;
REVOKE ALL ON FUNCTION migration_save_finish() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.migration_save_key(source oid)
 RETURNS text
 LANGUAGE plpgsql
 STABLE
AS $function$
-- The primary key columns of source as quoted literals: they name a saved row.
DECLARE key text;
BEGIN
 SELECT string_agg(quote_literal(a.attname), ', ' ORDER BY a.attnum) INTO key
 FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY (i.indkey)
 WHERE i.indrelid = source AND i.indisprimary;
 IF key IS NULL THEN
  RAISE EXCEPTION '% has no primary key, so its rows cannot be saved: declare a full copy', source::regclass;
 END IF;
 RETURN key;
END $function$;
REVOKE ALL ON FUNCTION migration_save_key(source oid) FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.migration_save_old_rows()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
-- A row changed twice keeps its first copy: the value before the migration.
BEGIN
 INSERT INTO fleet_saved.migration_row(migration, table_name, row_key, old_row)
 SELECT current_setting('fleet.migration'), TG_TABLE_NAME, (SELECT jsonb_object_agg(k, s.j->k) FROM unnest(TG_ARGV) k), s.j
 FROM (SELECT to_jsonb(migration_old) AS j FROM old_rows migration_old) s
 ON CONFLICT DO NOTHING;
 RETURN NULL;
END $function$;
REVOKE ALL ON FUNCTION migration_save_old_rows() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.migration_save_table(source regclass)
 RETURNS void
 LANGUAGE plpgsql
AS $function$
-- Saves every row of source now, for a statement that no row trigger sees: DROP TABLE, DROP COLUMN, a new column type.
-- Forced row-level security would hide rows from the owner here, and some policies do not read fleet.project_ids.
DECLARE forced boolean;
BEGIN
 SELECT relforcerowsecurity INTO forced FROM pg_class WHERE oid = source;
 IF forced THEN
  SET CONSTRAINTS ALL IMMEDIATE;
  EXECUTE format('ALTER TABLE %s NO FORCE ROW LEVEL SECURITY', source);
 END IF;
 EXECUTE format('INSERT INTO fleet_saved.migration_row(migration, table_name, row_key, old_row)
  SELECT current_setting(''fleet.migration''), %L, (SELECT jsonb_object_agg(k, s.j->k) FROM unnest(ARRAY[%s]) k), s.j
  FROM (SELECT to_jsonb(migration_old) AS j FROM %s migration_old) s
  ON CONFLICT DO NOTHING', (SELECT relname FROM pg_class WHERE oid = source), migration_save_key(source), source);
 IF forced THEN
  EXECUTE format('ALTER TABLE %s FORCE ROW LEVEL SECURITY', source);
 END IF;
END $function$;
REVOKE ALL ON FUNCTION migration_save_table(source regclass) FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.migration_saved_row_prune()
 RETURNS bigint
 LANGUAGE sql
 SECURITY DEFINER
 SET search_path TO 'pg_catalog', 'public'
AS $function$
 WITH gone AS (DELETE FROM fleet_saved.migration_row WHERE saved_at < now() - interval '7 days' RETURNING 1)
 SELECT count(*) FROM gone
$function$;
REVOKE ALL ON FUNCTION migration_saved_row_prune() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION migration_saved_row_prune() TO fleet_app;

CREATE OR REPLACE FUNCTION public.pipeline_request_lookup_sync()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'pg_catalog', 'public', 'pg_temp'
AS $function$
BEGIN
  IF NEW.kind = 'pipeline_run' AND NEW.data ? 'pipelineId' AND NEW.data->>'requestId' IS NOT NULL THEN
    INSERT INTO pipeline_request_lookup (run_id, request_id) VALUES (NEW.id, NEW.data->>'requestId')
    ON CONFLICT (run_id) DO UPDATE SET request_id = excluded.request_id;
  ELSE
    DELETE FROM pipeline_request_lookup WHERE run_id = NEW.id;
  END IF;
  RETURN NULL;
END
$function$;
REVOKE ALL ON FUNCTION pipeline_request_lookup_sync() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.problem_assigned_runs(p problem)
 RETURNS SETOF execution
 LANGUAGE sql
 STABLE
 SET plan_cache_mode TO 'force_generic_plan'
AS $function$
 -- The direct delivery and the active turns of the Problem's own conversation.
 SELECT e.* FROM execution e WHERE e.id = p.given_to
 UNION ALL
 SELECT e.* FROM session s
  CROSS JOIN LATERAL (SELECT x.* FROM execution x WHERE x.session_id = s.id OFFSET 0) e
 WHERE s.bot_id = p.owner_bot_id AND s.subject = 'problem:' || p.id
  AND e.id IS DISTINCT FROM p.given_to AND e.kind = 'agent_run'
  AND NOT e.data ?| ARRAY['wakeProblems', 'settledProblems']
  AND e.state IN ('preparing', 'running', 'waiting')
$function$;

CREATE OR REPLACE FUNCTION public.problem_holder(p problem)
 RETURNS text
 LANGUAGE plpgsql
 STABLE
 SET plan_cache_mode TO 'force_generic_plan'
AS $function$
-- Who has an open Problem now, the one answer for every reader (question_holder for a question): run, a live run that was given it;
-- coordinator, it is on his list; bot, a wake for its owner bot is pending; wait, something ends its wait (problem_waits_for); NULL,
-- nobody. A snooze or a watch is in the row itself and does not change the answer.
DECLARE prev text := current_setting('fleet.project_ids', true); live boolean;
BEGIN
 IF p.state <> 'open' OR p.tombstoned_at IS NOT NULL THEN RETURN NULL; END IF;
 PERFORM set_config('fleet.project_ids', '*', true);
 SELECT EXISTS (SELECT 1 FROM problem_assigned_runs(p) e WHERE run_alive(e)) INTO live;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN CASE WHEN live THEN 'run' WHEN problem_waiting_since(p) IS NOT NULL THEN 'coordinator'
  WHEN p.wake_reason IS NOT NULL AND p.owner_bot_id IS NOT NULL THEN 'bot' WHEN problem_waits_for(p) IS NOT NULL THEN 'wait' END;
END
$function$;

CREATE OR REPLACE FUNCTION public.problem_lost_run(p problem)
 RETURNS text
 LANGUAGE plpgsql
 STABLE
 SET plan_cache_mode TO 'force_generic_plan'
AS $function$
-- The runs that a Problem waits for (its work names them) and that the coordinator has to look at, NULL for none: the host was
-- lost (also after Fleet gave the run up), or no host has the start after 30 minutes. The Problem stays its bot's, and the result still reaches the bot.
DECLARE prev text := current_setting('fleet.project_ids', true); found text;
BEGIN
 IF p.work = '' THEN RETURN NULL; END IF;
 PERFORM set_config('fleet.project_ids', '*', true);
 SELECT string_agg(DISTINCT e.id, ', ') INTO found FROM problem_runs(p) e
  WHERE e.tombstoned_at IS NULL AND (e.observation = 'unconfirmed' OR e.state = 'preparing' AND NOT run_alive(e)
   AND coalesce(to_timestamp((e.data->>'createdAt')::float8 / 1000), e.started_at, e.updated_at) < now() - interval '30 minutes');
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN found;
END
$function$;

CREATE OR REPLACE FUNCTION public.problem_paused_task(p problem)
 RETURNS text
 LANGUAGE plpgsql
 STABLE
 SET plan_cache_mode TO 'force_generic_plan'
AS $function$
-- The paused task at which a Problem rests, by code, NULL for none: no bot continues it, so the coordinator does. It is
-- named in work or is the task that the Problem is about; nothing wakes the bot and nothing else is under way.
DECLARE prev text := current_setting('fleet.project_ids', true); found text;
BEGIN
 IF p.state <> 'open' OR p.wake_reason IS NOT NULL OR p.stall_stage IS NOT NULL OR problem_waits_for(p) IS NOT NULL THEN RETURN NULL; END IF;
 PERFORM set_config('fleet.project_ids', '*', true);
 SELECT string_agg(coalesce(t.code, t.id), ', ' ORDER BY t.code) INTO found FROM task t
  WHERE t.id = ANY (ARRAY(SELECT p.data->>'taskId' UNION ALL SELECT w.entity_id FROM entity_code w WHERE w.type = 'T'
    AND w.code = ANY (ARRAY(SELECT upper(m[1]) FROM regexp_matches(p.work, '\mT-[A-Z0-9]+-[0-9]+\M', 'gi') m))))
   AND t.state = 'paused' AND t.tombstoned_at IS NULL;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN found;
END
$function$;

CREATE OR REPLACE FUNCTION public.problem_runs(p problem)
 RETURNS SETOF execution
 LANGUAGE plpgsql
 STABLE
 SET plan_cache_mode TO 'force_generic_plan'
AS $function$
-- The runs that a Problem's work names by id and that its bot started. Here and nowhere else, because work is a value here:
-- in a query over problem the row policies keep the lookup from the key, and it reads the whole execution table.
DECLARE prev text := current_setting('fleet.project_ids', true);
BEGIN
 PERFORM set_config('fleet.project_ids', '*', true);
 RETURN QUERY SELECT e.* FROM execution e
  WHERE e.id = ANY (ARRAY(SELECT lower(m[1]) FROM regexp_matches(p.work, '\m([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\M', 'gi') m))
   AND bot_started_run(p.owner_bot_id, e);
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
END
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

CREATE OR REPLACE FUNCTION public.problem_wait_ended(p problem)
 RETURNS TABLE(label text, ended_at timestamp with time zone)
 LANGUAGE plpgsql
 STABLE
 SET plan_cache_mode TO 'force_generic_plan'
AS $function$
-- The task or question that a held Problem waited for and that ended last since the hold: what it was, how and when it ended.
-- No row while the Problem still waits for something. The task that the Problem is about is no wait.
DECLARE prev text := current_setting('fleet.project_ids', true);
BEGIN
 IF p.held_at IS NULL OR p.work = '' AND p.question_id IS NULL OR problem_waits_for(p) IS NOT NULL THEN RETURN; END IF;
 PERFORM set_config('fleet.project_ids', '*', true);
 RETURN QUERY SELECT e.code || ' (' || e.how || ')', e.at FROM (
   SELECT c.code, t.state::text AS how, t.state_at AS at FROM entity_code c JOIN task t ON t.id = c.entity_id
   WHERE c.code = ANY (ARRAY(SELECT upper(m[1]) FROM regexp_matches(p.work, '\mT-[A-Z0-9]+-[0-9]+\M', 'gi') m)) AND c.type = 'T'
    AND c.entity_id IS DISTINCT FROM p.data->>'taskId' AND t.state IN ('completed', 'failed', 'cancelled') AND t.tombstoned_at IS NULL
   UNION ALL
   SELECT coalesce(q.code, q.id), q.state::text, coalesce(q.answered_at, q.updated_at) FROM question q
   WHERE q.state <> 'open' AND q.tombstoned_at IS NULL AND (q.id = p.question_id
    OR q.code = ANY (ARRAY(SELECT upper(m[1]) FROM regexp_matches(p.work, '\mQ-[A-Z0-9]+-[0-9]+\M', 'gi') m)))
  ) e WHERE e.at > p.held_at ORDER BY e.at DESC LIMIT 1;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
END
$function$;

CREATE OR REPLACE FUNCTION public.problem_wait_subjects(p problem)
 RETURNS TABLE(kind text, ref text, label text, unconfirmed boolean, recipient text, question_id text)
 LANGUAGE plpgsql
 STABLE
 SET plan_cache_mode TO 'force_generic_plan'
AS $function$
BEGIN
 -- The existing wait definitions, evaluated with the caller's row policies.
 RETURN QUERY SELECT CASE
   WHEN NOT q.holds_work AND (q.class = 'information' OR q.data @> '{"ownerDeadline":true}') THEN 'notice'
   WHEN question_asks_person(q) THEN 'owner_question' ELSE 'question' END,
   coalesce(q.code, q.id), coalesce(q.code, q.id) || ' (open)', false, q.addressed_to, q.id
 FROM question q WHERE q.state = 'open' AND q.tombstoned_at IS NULL AND (q.id = p.question_id
    OR q.code = ANY (ARRAY(SELECT upper(m[1]) FROM regexp_matches(p.work, '\mQ-[A-Z0-9]+-[0-9]+\M', 'gi') m))
    OR p.source = 'task-recovery' AND q.task_id = p.data->>'taskId')
 UNION ALL
 SELECT 'task', c.code, c.code || ' (' || coalesce(t.pause_reason, t.state::text) || ')', false, NULL::text, NULL::text FROM entity_code c
  -- OFFSET 0 keeps one lookup by task ID per named code.
  CROSS JOIN LATERAL (
   SELECT pause_reason, state FROM task WHERE id = c.entity_id AND tombstoned_at IS NULL
    AND state NOT IN ('completed', 'failed', 'cancelled', 'paused') OFFSET 0
  ) t
 WHERE c.code = ANY (ARRAY(SELECT upper(m[1]) FROM regexp_matches(p.work, '\mT-[A-Z0-9]+-[0-9]+\M', 'gi') m))
  AND c.type = 'T' AND c.entity_id IS DISTINCT FROM p.data->>'taskId'
 UNION ALL
 SELECT 'run', e.id, 'run ' || e.id, false, NULL::text, NULL::text
 -- Probe the task key before evaluating liveness so a runner-history index cannot drive the scan.
 FROM (SELECT x.* FROM execution x WHERE x.task_id = p.data->>'taskId' OFFSET 0) e
 WHERE p.source = 'task-recovery' AND e.kind = 'agent_run' AND run_alive(e.*::execution)
 UNION ALL
 SELECT 'run', e.id, 'run ' || e.id, NOT run_alive(e), NULL::text, NULL::text FROM problem_runs(p) r
  CROSS JOIN LATERAL (SELECT x.* FROM execution x WHERE x.id = r.id OFFSET 0) e
 WHERE NOT run_over(e);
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
 -- One whose cause is gone waits only for its close (problemClearing).
 IF p.state <> 'open' OR p.tombstoned_at IS NOT NULL OR p.misses >= 2 THEN RETURN NULL; END IF;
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

CREATE OR REPLACE FUNCTION public.problem_waits_for(p problem)
 RETURNS text
 LANGUAGE plpgsql
 STABLE
AS $function$
BEGIN
 RETURN problem_waits_for(p, true);
END
$function$;

CREATE OR REPLACE FUNCTION public.problem_waits_for(p problem, include_notices boolean)
 RETURNS text
 LANGUAGE plpgsql
 STABLE
 SET plan_cache_mode TO 'force_generic_plan'
AS $function$
-- Routing runs over all projects; wire reads use the same subjects under the caller's row policies.
DECLARE prev text := current_setting('fleet.project_ids', true); found text;
BEGIN
 IF p.work = '' AND p.question_id IS NULL AND p.source <> 'task-recovery' THEN RETURN NULL; END IF;
 PERFORM set_config('fleet.project_ids', '*', true);
 SELECT string_agg(DISTINCT w.label, ', ' ORDER BY w.label) INTO found FROM problem_wait_subjects(p) w
 WHERE include_notices OR w.kind <> 'notice';
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN found;
END
$function$;

CREATE OR REPLACE FUNCTION public.question_asks_person(q question)
 RETURNS boolean
 LANGUAGE plpgsql
 STABLE
AS $function$
-- Whether an open question waits for a person who sees it (Home's Waiting for you): the owner answers its class and no
-- bot has it. It may name no addressee. A live subject (question_subject_live) is the reader's own condition.
BEGIN
 RETURN q.state = 'open' AND q.tombstoned_at IS NULL AND coalesce(q.addressed_to, '') NOT LIKE 'bot:%' AND coalesce(q.class IN ('owner_action', 'owner_decision'), false)
  AND (q.task_id IS NULL OR task_recovery_question_cause(q.kind::text, q.asked_by, q.data) IS NULL);
END
$function$;

CREATE OR REPLACE FUNCTION public.question_blocks_work(holds_work boolean, qid text, qtask text, qdata jsonb)
 RETURNS boolean
 LANGUAGE plpgsql
 STABLE
AS $function$
-- Whether an open question blocks work (T-FLT-1221): its flag is set and its subject is live. The one rule of recovery
-- control, the owner-deadline ladder and the task wait reason "question". question_subject_live keeps a failure-triage
-- card visible on its failed task; a failed task is terminal, so without that key the card blocks nothing there.
BEGIN
 RETURN holds_work AND question_subject_live(qid, qtask, qdata - 'taskFailureTriage');
END
$function$;

CREATE OR REPLACE FUNCTION public.question_holder(q question)
 RETURNS text
 LANGUAGE plpgsql
 STABLE
AS $function$
-- problem_holder for an open question: run, a live run was given it; coordinator, it is on his list; bot, it is addressed to a bot that takes questions; NULL, neither.
DECLARE prev text := current_setting('fleet.project_ids', true); live boolean; takes boolean;
BEGIN
 IF q.state <> 'open' OR q.tombstoned_at IS NOT NULL THEN RETURN NULL; END IF;
 PERFORM set_config('fleet.project_ids', '*', true);
 SELECT EXISTS (SELECT 1 FROM execution e WHERE e.id = q.data->>'batchRun' AND 'bot:' || e.bot_id = q.addressed_to AND run_alive(e)),
  EXISTS (SELECT 1 FROM bot b WHERE 'bot:' || b.id = q.addressed_to AND bot_takes_questions(b)) INTO live, takes;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN CASE WHEN live THEN 'run' WHEN question_waiting_since(q) IS NOT NULL THEN 'coordinator' WHEN takes THEN 'bot' END;
END
$function$;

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
      coalesce(data ?| ARRAY['rule', 'cause', 'notice', 'fplanAmendmentVersion'], false)
      OR coalesce(asked_by = 'fleet' AND data->>'escalation' = 'only-you'
        AND NOT data ?| ARRAY['closedChange', 'deliveryAuthority', 'taskFailureTriage'], false))), false)
$function$;

CREATE OR REPLACE FUNCTION public.question_subject_live(qid text, qtask text, qdata jsonb)
 RETURNS boolean
 LANGUAGE plpgsql
 STABLE
AS $function$
-- Whether an open question's subject is live (T-FLT-1223): its task is active, a failed task with failure triage,
-- or a completed anchor with a pinned fplan amendment. A linked problem must be open. The answer does not
-- depend on the reader: project scope and tombstone visibility are widened for the lookup and restored after it. No
-- exception block: an error aborts the (sub)transaction, which undoes these transaction-local settings, and a block per
-- call would open a subtransaction for every open row a list reads. The task ids are one array so that the lookup uses
-- the primary key; an OR with a subquery read the whole task table per open question (T-FLT-1199).
DECLARE prev text := current_setting('fleet.project_ids', true); prev_del text := current_setting('fleet.deleted', true); live boolean;
BEGIN
 PERFORM set_config('fleet.project_ids', '*', true), set_config('fleet.deleted', 'on', true);
 SELECT NOT EXISTS (SELECT 1 FROM problem p WHERE (p.question_id = qid OR p.id = qdata->>'problemId') AND (p.state <> 'open' OR p.tombstoned_at IS NOT NULL))
  AND NOT EXISTS (
   SELECT 1 FROM task t WHERE (t.state = 'cancelled'
    OR t.state = 'completed' AND NOT coalesce(t.id = qtask AND qdata ? 'fplanAmendmentVersion', false)
    OR t.state = 'failed' AND NOT qdata ? 'taskFailureTriage' OR t.tombstoned_at IS NOT NULL)
    AND t.id = ANY (ARRAY(SELECT qtask UNION ALL SELECT nullif(qdata->'stallKey'->>'TaskID', '')
     UNION ALL SELECT p.data->>'taskId' FROM problem p WHERE p.question_id = qid OR p.id = qdata->>'problemId'))) INTO live;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true), set_config('fleet.deleted', coalesce(prev_del, ''), true);
 RETURN live;
END
$function$;

CREATE OR REPLACE FUNCTION public.question_waiting_since(q question)
 RETURNS timestamp with time zone
 LANGUAGE plpgsql
 STABLE
AS $function$
-- The same for an open question: from when it waits for the coordinator, else NULL. His is every question that holds work,
-- is not the owner's by class and is not with a bot that takes questions (bot_takes_questions), and every question that two
-- runs of its bot left unanswered (RunQuestionsSettle).
DECLARE prev text := current_setting('fleet.project_ids', true); prev_del text := current_setting('fleet.deleted', true); since timestamptz;
BEGIN
 IF q.state <> 'open' OR q.tombstoned_at IS NOT NULL OR q.class IN ('owner_action', 'owner_decision')
  OR NOT ((q.data ? 'fplanAmendmentVersion' AND question_subject_live(q.id, q.task_id, q.data))
    OR question_blocks_work(q.holds_work OR coalesce(q.addressed_to, '') LIKE 'bot:%', q.id, q.task_id, q.data)) THEN RETURN NULL; END IF;
 IF coalesce(q.addressed_to, '') NOT LIKE 'bot:%' THEN RETURN q.asked_at; END IF;
 PERFORM set_config('fleet.project_ids', '*', true), set_config('fleet.deleted', 'on', true);
 SELECT GREATEST(q.asked_at, coalesce(b.tombstoned_at, CASE WHEN b.paused THEN b.paused_at END),
   (SELECT d.phase_at FROM problem d WHERE d.cause = 'duty:' || b.id || ':down' AND d.state = 'open'), (q.data->>'unansweredAt')::timestamptz)
  INTO since FROM (SELECT substr(q.addressed_to, 5) AS id) a LEFT JOIN bot b ON b.id = a.id
  WHERE NOT coalesce(bot_takes_questions(b), false) OR q.data->>'emptyRunBy' = a.id AND q.data ? 'unansweredAt';
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true), set_config('fleet.deleted', coalesce(prev_del, ''), true);
 RETURN since;
END
$function$;

CREATE OR REPLACE FUNCTION public.question_wire_visible(q question, exclude_problem_decisions boolean, outside_project text)
 RETURNS boolean
 LANGUAGE sql
 STABLE
AS $function$
 -- Additional question visibility for delegated operations, after question RLS.
 SELECT (NOT exclude_problem_decisions OR NOT (q.data ? 'problemDecision'))
  AND (outside_project IS NULL OR (
   q.kind <> 'secret' AND coalesce(q.project_id,
    (SELECT t.project_id FROM task t WHERE t.id=q.task_id),
    (SELECT s.project_id FROM session s WHERE s.id=q.session_id)) = outside_project))
$function$;

CREATE OR REPLACE FUNCTION public.resource_align_totals_owner()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE old_scope text := current_setting('fleet.project_ids',true);
BEGIN
 IF TG_TABLE_NAME <> 'execution' OR TG_WHEN <> 'AFTER' OR TG_OP <> 'UPDATE' THEN RAISE EXCEPTION 'invalid resource alignment context'; END IF;
 IF OLD.project_id IS NOT DISTINCT FROM NEW.project_id THEN RETURN NULL; END IF;
 PERFORM set_config('fleet.project_ids','*',true);
 UPDATE execution_totals SET project_id=NEW.project_id WHERE execution_id=NEW.id AND project_id IS DISTINCT FROM NEW.project_id;
 PERFORM set_config('fleet.project_ids',coalesce(old_scope,''),true);
 RETURN NULL;
EXCEPTION WHEN OTHERS THEN
 PERFORM set_config('fleet.project_ids',coalesce(old_scope,''),true); RAISE;
END $function$;
REVOKE ALL ON FUNCTION resource_align_totals_owner() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.resource_capture_execution()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE old_scope text := current_setting('fleet.project_ids',true); eid text; old_project text; new_project text;
BEGIN
 IF TG_TABLE_NAME <> 'execution' OR TG_WHEN <> 'AFTER' THEN RAISE EXCEPTION 'invalid resource capture context'; END IF;
 IF TG_OP='UPDATE' AND resource_execution_facts(OLD) IS NOT DISTINCT FROM resource_execution_facts(NEW) THEN RETURN NULL; END IF;
 IF TG_OP <> 'INSERT' THEN eid:=OLD.id; old_project:=OLD.project_id; END IF;
 IF TG_OP <> 'DELETE' THEN eid:=NEW.id; new_project:=NEW.project_id; END IF;
 PERFORM set_config('fleet.project_ids','*',true);
 PERFORM resource_enqueue_source(eid,old_project,new_project);
 PERFORM set_config('fleet.project_ids',coalesce(old_scope,''),true);
 RETURN NULL;
EXCEPTION WHEN OTHERS THEN
 PERFORM set_config('fleet.project_ids',coalesce(old_scope,''),true); RAISE;
END $function$;
REVOKE ALL ON FUNCTION resource_capture_execution() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.resource_capture_metadata()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE old_scope text := current_setting('fleet.project_ids',true); old_class jsonb:='{}'; new_class jsonb:='{}'; mid text;
 k text := replace(TG_TABLE_NAME, '_', '-');
BEGIN
 IF TG_TABLE_NAME NOT IN ('api_connection', 'managed_account') OR TG_WHEN <> 'AFTER' THEN RAISE EXCEPTION 'invalid metadata capture context'; END IF;
 IF TG_OP <> 'INSERT' THEN old_class:=resource_metadata_class(k, OLD.id, coalesce(to_jsonb(OLD.provider), OLD.payload->'provider')); mid:=OLD.id; END IF;
 IF TG_OP <> 'DELETE' THEN new_class:=resource_metadata_class(k, NEW.id, coalesce(to_jsonb(NEW.provider), NEW.payload->'provider')); mid:=NEW.id; END IF;
 IF old_class IS NOT DISTINCT FROM new_class THEN RETURN NULL; END IF;
 PERFORM set_config('fleet.project_ids','*',true);
 INSERT INTO resource_metadata_repair(metadata_id,old_class,new_class) VALUES(mid,old_class,new_class)
 ON CONFLICT(source_xid,metadata_id) DO UPDATE SET new_class=excluded.new_class;
 PERFORM set_config('fleet.project_ids',coalesce(old_scope,''),true);
 PERFORM fleet_enqueue_wake('fleet_work','resource-repair');
 RETURN NULL;
EXCEPTION WHEN OTHERS THEN
 PERFORM set_config('fleet.project_ids',coalesce(old_scope,''),true); RAISE;
END $function$;
REVOKE ALL ON FUNCTION resource_capture_metadata() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.resource_capture_totals()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE old_scope text := current_setting('fleet.project_ids',true); eid text; old_project text; new_project text;
BEGIN
 IF TG_TABLE_NAME <> 'execution_totals' OR TG_WHEN <> 'AFTER' THEN RAISE EXCEPTION 'invalid resource capture context'; END IF;
 IF TG_OP='UPDATE' AND (to_jsonb(OLD)-ARRAY['execution_id','computed_at','rate_limit_last','rate_limit_last_basis'])
   IS NOT DISTINCT FROM (to_jsonb(NEW)-ARRAY['execution_id','computed_at','rate_limit_last','rate_limit_last_basis']) THEN RETURN NULL; END IF;
 IF TG_OP <> 'INSERT' THEN eid:=OLD.execution_id; old_project:=OLD.project_id; END IF;
 IF TG_OP <> 'DELETE' THEN eid:=NEW.execution_id; new_project:=NEW.project_id; END IF;
 PERFORM set_config('fleet.project_ids','*',true);
 PERFORM resource_enqueue_source(eid,old_project,new_project);
 PERFORM set_config('fleet.project_ids',coalesce(old_scope,''),true);
 RETURN NULL;
EXCEPTION WHEN OTHERS THEN
 PERFORM set_config('fleet.project_ids',coalesce(old_scope,''),true); RAISE;
END $function$;
REVOKE ALL ON FUNCTION resource_capture_totals() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.resource_enqueue_source(eid text, old_project text, new_project text)
 RETURNS void
 LANGUAGE plpgsql
 SET search_path TO 'public'
AS $function$
DECLARE wid uuid; pending timestamptz;
BEGIN
 INSERT INTO resource_work(execution_id) VALUES(eid)
 ON CONFLICT ON CONSTRAINT resource_work_source_key DO UPDATE SET execution_id=excluded.execution_id
 RETURNING work_id,first_pending_at INTO wid,pending;
 INSERT INTO resource_work_scope(work_id,project_id,first_pending_at)
 SELECT wid,p,pending FROM (VALUES(old_project),(new_project)) v(p) WHERE p IS NOT NULL
 ON CONFLICT DO NOTHING;
 PERFORM fleet_enqueue_wake('fleet_work','resource-work');
END $function$;
REVOKE ALL ON FUNCTION resource_enqueue_source(eid text, old_project text, new_project text) FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.resource_execution_facts(r execution)
 RETURNS jsonb
 LANGUAGE sql
 IMMUTABLE
AS $function$
 SELECT jsonb_build_array(r.kind,r.project_id,r.state,r.account_id,r.harness,r.model,r.started_at,r.ended_at,
 CASE WHEN r.started_at IS NULL AND NOT (coalesce(r.data->>'startedAt','') ~ '^[0-9]{1,15}$') AND r.ended_at IS NULL THEN r.last_seen_at END,
 r.data->'provider',r.data->'connection',r.data->'tool',r.data->'outcome',r.data->'startedAt',r.tombstoned_at IS NOT NULL)
$function$;

CREATE OR REPLACE FUNCTION public.resource_metadata_class(p_kind text, p_id text, p_provider jsonb)
 RETURNS jsonb
 LANGUAGE sql
 IMMUTABLE
AS $function$
 SELECT jsonb_build_object('accountId', p_id, 'connectionName', CASE WHEN p_kind = 'api-connection' THEN substr(p_id, 12) END,
  'kind', p_kind, 'provider', p_provider)
$function$;

CREATE OR REPLACE FUNCTION public.resource_reasons_merge(old jsonb, delta jsonb)
 RETURNS jsonb
 LANGUAGE plpgsql
 IMMUTABLE
 SET search_path TO 'public'
AS $function$
DECLARE merged jsonb;
BEGIN
 SELECT coalesce(jsonb_object_agg(k,v),'{}'::jsonb) INTO merged FROM (
  SELECT k,sum(v) v FROM (SELECT key k,value::bigint v FROM jsonb_each_text(old) UNION ALL SELECT key,value::bigint FROM jsonb_each_text(delta)) x
  GROUP BY k HAVING sum(v)<>0) y;
 IF EXISTS(SELECT 1 FROM jsonb_each_text(merged) WHERE value::bigint<0) THEN RAISE EXCEPTION 'negative resource reason count'; END IF;
 RETURN merged;
END $function$;

CREATE OR REPLACE FUNCTION public.resource_work_pending_copy()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'public'
AS $function$
BEGIN UPDATE resource_work_scope SET first_pending_at=NEW.first_pending_at WHERE work_id=NEW.work_id; RETURN NULL; END $function$;

CREATE OR REPLACE FUNCTION public.resource_work_scope_stamp()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'public'
AS $function$
BEGIN
 IF NEW.first_pending_at IS NULL THEN SELECT first_pending_at INTO NEW.first_pending_at FROM resource_work WHERE work_id=NEW.work_id; END IF;
 RETURN NEW;
END $function$;

CREATE OR REPLACE FUNCTION public.run_alive(x execution)
 RETURNS boolean
 LANGUAGE sql
 STABLE
AS $function$
 -- The one definition of a run that is alive: it runs, it waits for its artifacts (their retry window ends that), or it is
 -- preparing with a start command that is not over, or with a quota wait whose reset is still ahead. A run that is preparing
 -- because no host takes it has no end and keeps nothing quiet, and so does one that is unconfirmed (its host was lost).
 -- The caller reads all projects.
 SELECT x.tombstoned_at IS NULL AND x.observation = 'confirmed' AND (x.state IN ('running', 'waiting') OR x.state = 'preparing' AND (
  EXISTS (SELECT 1 FROM command c WHERE c.execution_id = x.id AND c.kind = 'start' AND c.status IN ('pending', 'accepted', 'started', 'unknown'))
  OR coalesce((x.data->'dispatchQuotaWait'->>'resetAt')::float8, 0) > extract(epoch FROM now()) * 1000))
$function$;

CREATE OR REPLACE FUNCTION public.run_had_operations(run text)
 RETURNS boolean
 LANGUAGE sql
 STABLE
AS $function$
 -- Prefer the Fleet server's own listing observation. Fall back to Claude's init record.
 SELECT coalesce(
  (SELECT (payload->'data'->'mcpListed'->>server)::boolean FROM event
   WHERE execution_id = run AND type = 'process.closed' AND jsonb_typeof(payload->'data'->'mcpListed'->server) = 'boolean'
   ORDER BY event_seq DESC LIMIT 1),
  (SELECT EXISTS (SELECT 1 FROM jsonb_array_elements(payload->'data'->'mcp_servers') s
    WHERE s->>'name' = server AND s->>'status' IN ('connected', 'pending'))
   FROM event WHERE execution_id = run AND type = 'system' AND payload->'data'->>'subtype' = 'init'
    AND jsonb_typeof(payload->'data'->'mcp_servers') = 'array' ORDER BY event_seq LIMIT 1))
 FROM event h
 CROSS JOIN LATERAL (SELECT CASE WHEN h.payload->'data'->>'codeMode' = 'only' THEN 'code' ELSE 'fleet' END server) expected
 WHERE h.execution_id = run AND h.type = 'harness' AND h.payload->'data'->>'fleetTools' = 'true' LIMIT 1
$function$;

CREATE OR REPLACE FUNCTION public.run_over(x execution)
 RETURNS boolean
 LANGUAGE sql
 STABLE
AS $function$
 -- A run that brings nothing more: it ended, or its host was lost and Fleet gave it up (unknown:abandoned). A lost run can still report.
 SELECT x.tombstoned_at IS NOT NULL OR x.state NOT IN ('preparing', 'running', 'waiting') AND (x.observation = 'confirmed' OR coalesce(x.problem, '') = 'unknown:abandoned')
$function$;

CREATE OR REPLACE FUNCTION public.task_derived_drift()
 RETURNS TABLE(task_id text, present boolean, stored jsonb, expected jsonb)
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$ DECLARE prev text := current_setting('fleet.project_ids', true); BEGIN PERFORM set_config('fleet.project_ids', '*', true); RETURN QUERY SELECT t.id, d.task_id IS NOT NULL, CASE WHEN d.task_id IS NULL THEN NULL ELSE jsonb_build_object('projectId', d.project_id, 'agent', d.agent, 'host', d.host, 'startedAt', d.started_at, 'openQuestions', d.open_questions, 'executions', d.executions, 'lastAgent', d.last_agent) END, jsonb_build_object('projectId', v.project_id, 'agent', v.agent, 'host', v.host, 'startedAt', v.started_at, 'openQuestions', v.open_questions, 'executions', v.executions, 'lastAgent', v.last_agent) FROM task t CROSS JOIN LATERAL task_derived_values(t.id) v LEFT JOIN task_derived d ON d.task_id = t.id WHERE (prev = '*' OR coalesce(t.project_id, '') = ANY (string_to_array(coalesce(prev, ''), ','))) AND (d.task_id IS NULL OR (d.project_id, d.agent, d.host, d.started_at, d.open_questions, d.executions, d.last_agent) IS DISTINCT FROM (v.project_id, v.agent, v.host, v.started_at, v.open_questions, v.executions, v.last_agent)) ORDER BY t.id; PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true); END $function$;

CREATE OR REPLACE FUNCTION public.task_derived_recompute(p_task text)
 RETURNS void
 LANGUAGE plpgsql
AS $function$ DECLARE v record; BEGIN IF NOT EXISTS (SELECT 1 FROM task WHERE id = p_task) THEN RETURN; END IF; PERFORM 1 FROM task_derived WHERE task_id = p_task FOR UPDATE; IF NOT FOUND THEN INSERT INTO task_derived(task_id, project_id, agent, host, started_at, open_questions, executions, last_agent) SELECT p_task, x.* FROM task_derived_values(p_task) x ON CONFLICT (task_id) DO NOTHING; IF FOUND THEN RETURN; END IF; PERFORM 1 FROM task_derived WHERE task_id = p_task FOR UPDATE; END IF; SELECT * INTO v FROM task_derived_values(p_task); UPDATE task_derived d SET project_id = v.project_id, agent = v.agent, host = v.host, started_at = v.started_at, open_questions = v.open_questions, executions = v.executions, last_agent = v.last_agent WHERE d.task_id = p_task AND (d.project_id, d.agent, d.host, d.started_at, d.open_questions, d.executions, d.last_agent) IS DISTINCT FROM (v.project_id, v.agent, v.host, v.started_at, v.open_questions, v.executions, v.last_agent); END $function$;
REVOKE ALL ON FUNCTION task_derived_recompute(p_task text) FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.task_derived_values(p_task text)
 RETURNS TABLE(project_id text, agent text, host text, started_at timestamp with time zone, open_questions integer, executions integer, last_agent text)
 LANGUAGE sql
 STABLE
 SET search_path TO 'public'
AS $function$ SELECT (SELECT t.project_id FROM task t WHERE t.id = p_task), (SELECT e.harness FROM execution e WHERE e.task_id = p_task AND e.state IN ('preparing', 'running') ORDER BY e.seq DESC LIMIT 1), (SELECT e.host_id FROM execution e WHERE e.task_id = p_task ORDER BY e.seq DESC LIMIT 1), (SELECT min(e.started_at) FROM execution e WHERE e.task_id = p_task), (SELECT count(*)::int FROM question q WHERE q.task_id = p_task AND q.state = 'open'), (SELECT count(*)::int FROM execution e WHERE e.task_id = p_task AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL AND NOT (e.data ? 'resumeReplacedBy')), (SELECT e.harness FROM execution e WHERE e.task_id = p_task ORDER BY e.seq DESC LIMIT 1) $function$;
REVOKE ALL ON FUNCTION task_derived_values(p_task text) FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.task_has_active_linked_executions(p_task text)
 RETURNS boolean
 LANGUAGE sql
 STABLE
AS $function$
-- Keep the linked execution scope in sync with TaskCancelLinkedExecutions.
-- Resolve the JSON link before entering the parent lookup so it can use the primary key under RLS.
WITH taskless AS MATERIALIZED (
 SELECT e.session_id,e.parent_execution_id,e.delegation IS NOT NULL AS delegated,e.data->>'pipelineRunId' AS pipeline_run_id
 FROM execution e
 WHERE e.task_id IS NULL
   AND e.state IN ('preparing','running','waiting') AND e.kind IN ('pipeline_run','agent_run','host_job')
   AND NOT (e.data ? 'receiptHistoryOnly')
)
SELECT EXISTS (
 SELECT 1
 FROM execution e
 WHERE e.task_id = p_task
   AND e.state IN ('preparing','running','waiting') AND e.kind IN ('pipeline_run','agent_run','host_job')
   AND NOT (e.data ? 'receiptHistoryOnly')
 UNION ALL
 SELECT 1 FROM taskless e
 WHERE (
  EXISTS (SELECT 1 FROM session s WHERE s.id = e.session_id AND s.task_id = p_task)
  OR EXISTS (
   SELECT 1 FROM execution r LEFT JOIN session s ON s.id = r.session_id
   WHERE r.id IN (CASE WHEN e.delegated THEN e.parent_execution_id END, e.pipeline_run_id)
     AND ((e.delegated AND r.id = e.parent_execution_id) OR (r.kind = 'pipeline_run' AND r.id = e.pipeline_run_id))
     AND coalesce(r.task_id,s.task_id) = p_task
  )
 )
)::boolean
$function$;

CREATE OR REPLACE FUNCTION public.task_primary_attempt(x execution)
 RETURNS boolean
 LANGUAGE sql
 STABLE
AS $function$
 SELECT (x.parent_execution_id IS NULL OR (x.kind='agent_run' AND x.delegation IS NULL AND EXISTS (
  SELECT 1 FROM execution up WHERE up.id=x.parent_execution_id AND up.kind='agent_run' AND up.task_id IS DISTINCT FROM x.task_id
 )))
 AND NOT (x.data ? 'hostFaultOf') -- a start that failed on a host fault is an attempt of the run that went on (hostfault.go)
 AND NOT (x.state='cancelled' AND (
  coalesce(x.data->>'automaticStop','')='superseded'
  OR (coalesce(x.data->>'automaticStop','')='deadline' AND EXISTS (
   SELECT 1 FROM task_recovery r WHERE r.task_id=x.task_id AND r.generation>1 AND r.execution_id IS DISTINCT FROM x.id
  ))
 ))
$function$;

CREATE OR REPLACE FUNCTION public.task_recovery_deadline(r task_recovery)
 RETURNS timestamp with time zone
 LANGUAGE sql
 STABLE
AS $function$
 -- The deadline of a recovery with the time the task waited since clock_at: first for a host or quota to start the
 -- recovery turn, and after that turn for the delivery proof or for a person who paused the task. A deadline that passed
 -- before a wait began stays passed. Waits that overlap count once. A turn
 -- that ended before its start without an ended_at (older rows) waited until its last change. What ends a wait stores the result (TaskSetState, TaskDeliveryProofPut,
 -- TaskRecoveryAdmit); the start of the turn keeps its own time.
 SELECT q.deadline + CASE WHEN w.since < least(q.deadline, now()) THEN now() - w.since ELSE interval '0' END
 FROM (
  SELECT r.deadline + CASE WHEN e.id IS NOT NULL AND r.clock_at < r.deadline
    THEN greatest(coalesce(e.started_at, x.ended_at, now()) - r.clock_at, interval '0') ELSE interval '0' END AS deadline,
   coalesce(e.state IN ('preparing', 'running', 'waiting'), false) AS active, x.ended_at
  FROM (SELECT 1) one LEFT JOIN execution e ON e.id = r.execution_id
  LEFT JOIN LATERAL (SELECT coalesce(e.ended_at, CASE WHEN e.started_at IS NULL AND e.state IN ('succeeded', 'failed', 'cancelled')
   THEN e.updated_at END) AS ended_at) x ON true
 ) q LEFT JOIN LATERAL (
  SELECT greatest(t.state_at, r.clock_at, q.ended_at) AS since FROM task t
  WHERE t.id = r.task_id AND NOT q.active AND (t.state = 'paused'
   OR t.state = 'waiting' AND t.wait_reason = 'awaiting delivery proof (project delivery observer)'
    AND NOT EXISTS (SELECT 1 FROM task_delivery_result p WHERE p.task_id = t.id AND p.proof->>'delivered' = 'true'))
 ) w ON true
$function$;

CREATE OR REPLACE FUNCTION public.task_recovery_offer_retired(offer_id text)
 RETURNS boolean
 LANGUAGE sql
 STABLE
 SET search_path TO 'public'
AS $function$
 SELECT EXISTS (
  SELECT 1 FROM question q
  WHERE q.id = offer_id AND q.kind = 'acceptance' AND q.asked_by = 'fleet:recovery'
   AND jsonb_typeof(q.data->'delivery') IS DISTINCT FROM 'object'
   AND NOT EXISTS (
    SELECT 1 FROM agent_tool_receipt r
    WHERE (r.operation = 'task_request_acceptance'
     AND r.result->>'id' = q.id AND r.result->>'askedBy' = q.asked_by
     AND r.result->>'taskId' = q.task_id AND r.result->>'executionId' = q.execution_id
     AND r.result->>'projectId' IS NOT DISTINCT FROM q.project_id
     AND r.result->'artifactIds' = q.data->'artifactIds')
     OR (r.operation = 'problem_recover' AND r.result->>'questionId' = q.id
      AND r.result->'problem'->'data'->>'taskId' = q.task_id)
   )
 )
$function$;

CREATE OR REPLACE FUNCTION public.task_recovery_question_cause(kind text, asked_by text, data jsonb, failure text DEFAULT NULL::text, outcome text DEFAULT NULL::text, stop text DEFAULT NULL::text)
 RETURNS text
 LANGUAGE sql
 IMMUTABLE
AS $function$
 SELECT CASE
  WHEN kind = 'operator_decision' AND asked_by = 'fleet' AND data->>'idle' = 'true' THEN
   CASE
    WHEN data->>'taskRecovery' IN ('missing_result','dependency','continuation_blocked','delivery','result','reply','wake_failed','abandoned','run_failed','worker_incomplete')
     THEN data->>'taskRecovery'
    WHEN NOT (data ? 'taskRecovery') THEN
     CASE
      WHEN failure = 'unknown:abandoned' THEN 'abandoned'
      WHEN stop = 'deadline' THEN 'missing_result'
      WHEN outcome = 'failed' THEN 'worker_incomplete'
      ELSE 'run_failed'
     END
   END
 END
$function$;

CREATE OR REPLACE FUNCTION public.task_result_ready(task_id text)
 RETURNS boolean
 LANGUAGE sql
 STABLE
AS $function$
  SELECT coalesce((SELECT t.state = 'completed' AND (t.accepted_at IS NOT NULL OR NOT EXISTS (SELECT 1 FROM task_delivery_result r WHERE r.task_id = t.id))
    FROM task t WHERE t.id = task_id), false)
$function$;

CREATE OR REPLACE FUNCTION public.task_scheduled(state task_state, not_before timestamp with time zone, at timestamp with time zone)
 RETURNS boolean
 LANGUAGE sql
 STABLE
AS $function$
  SELECT state IN ('queued', 'waiting') AND coalesce(not_before > at, false)
$function$;

CREATE OR REPLACE FUNCTION public.task_site_release_retain()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    IF NEW.project_id IS NOT NULL AND lower(NEW.proof->>'repo') = 'taskqorg/fleet'
       AND NEW.proof->>'delivered' = 'true' AND NEW.proof->>'releaseCovered' = 'true'
       AND pg_input_is_valid(NEW.proof->>'number', 'bigint')
       AND NEW.proof->>'mergeSha' ~ '^[[:xdigit:]]{40}$'
       AND NEW.proof->>'headSha' ~ '^[[:xdigit:]]{40}$'
       AND NEW.proof->>'releaseTarget' ~ '^[[:xdigit:]]{40}$'
       AND NEW.proof->>'url' <> '' AND NEW.proof->>'release' <> '' THEN
        INSERT INTO task_site_release(task_id, project_id, pr_number, pr_url, merge_sha, head_sha, release_tag, release_target)
        VALUES (NEW.task_id, NEW.project_id, (NEW.proof->>'number')::bigint, NEW.proof->>'url', NEW.proof->>'mergeSha',
                NEW.proof->>'headSha', NEW.proof->>'release', NEW.proof->>'releaseTarget')
        ON CONFLICT DO NOTHING;
    END IF;
    RETURN NEW;
END
$function$;

CREATE OR REPLACE FUNCTION public.touch_updated_at()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$ BEGIN NEW.updated_at := now(); RETURN NEW; END $function$;
