-- Agent gaps (agent_gaps.go, docs/designs/fleet-telemetry.md#10-agent-gaps): classified failures of agent tool calls and gateway calls.

-- name: AgentGapPut :exec
-- One failure's class; a repeated ingest or a reclassification writes the same id again.
INSERT INTO agent_gap(id, execution_id, project_id, source, at, class, family, tool, line, rules)
VALUES (@id::text, @execution_id::text, sqlc.narg(project_id)::text, @source::text, @at::timestamptz, @class::text, @family::text, @tool::text, @line::text, @rules::text)
ON CONFLICT (id) DO UPDATE SET class = EXCLUDED.class, family = EXCLUDED.family, tool = EXCLUDED.tool, line = EXCLUDED.line, rules = EXCLUDED.rules;

-- name: AgentGapsClear :execrows
-- The agent rows of executions about to be classified again (reclassification); gateway rows go by their window.
DELETE FROM agent_gap WHERE source = 'agent' AND execution_id = ANY(@ids::text[]);

-- name: AgentGapsClearGateway :execrows
-- The gateway rows of a window about to be classified again.
DELETE FROM agent_gap WHERE source = 'gateway' AND at >= @since::timestamptz;

-- name: AgentGapsRestoreOlderGatewayTimes :exec
-- Preserve legacy gaps misdated into the rebuild window whose calls are too old to be reclassified.
UPDATE agent_gap g SET at = e.updated_at
FROM execution e
WHERE g.source = 'gateway' AND g.at >= @since::timestamptz
  AND e.id = g.id AND e.kind = 'tool_run' AND e.state = 'failed'
  AND e.started_at IS NULL AND e.updated_at < @since::timestamptz;

-- name: AgentGapRows :many
-- The failures of a window with the run they belong to, newest first (the reply groups them).
SELECT g.id, g.execution_id, g.project_id, g.source, g.at, g.class, g.family, g.tool, g.line, g.rules,
  x.host_id, x.harness, coalesce(x.config_ref->>'profileId', x.data->>'profileId', '')::text AS profile_id, x.session_id, x.task_id, x.experiment_id,
  coalesce(nullif(c.data->>'agentConnectionId', ''), 'bot:' || x.bot_id, c.system_actor,
    nullif(c.data->>'tokenName', ''), c.profile_id, x.config_ref->>'profileId', c.directed_by, '')::text AS caller
FROM agent_gap g JOIN execution x ON x.id = g.execution_id
LEFT JOIN execution c ON g.source = 'gateway' AND c.id = g.id
WHERE g.at >= @since::timestamptz AND g.at < @until::timestamptz
ORDER BY g.at DESC, g.id
LIMIT 50001;

-- name: AgentGapPassDone :one
-- Whether a classification with these rules covered at least days days.
SELECT EXISTS (SELECT 1 FROM agent_gap_pass WHERE rules = @rules::text AND days >= @days::int)::bool;

-- name: AgentGapPassPut :exec
INSERT INTO agent_gap_pass(rules, days) VALUES (@rules::text, @days::int)
ON CONFLICT (rules) DO UPDATE SET days = greatest(agent_gap_pass.days, EXCLUDED.days), at = now();

-- name: AgentGapRuns :many
-- Agent runs active since since, in id order after after (a reclassification's page).
SELECT id, project_id, host_id, kind::text AS kind FROM execution
WHERE kind = 'agent_run' AND coalesce(ended_at, updated_at) >= @since::timestamptz AND id > @after::text
ORDER BY id LIMIT @lim::int;

-- name: AgentGapFailedEvents :many
-- The stored events of one execution that hold a failed tool block (fleetNormalized.blocks).
SELECT id, at, payload FROM event
WHERE execution_id = @execution_id::text AND NOT delta
  AND jsonb_path_exists(payload, '$.data.fleetNormalized.blocks[*] ? (@.kind == "tool" && @.state == "failed")')
ORDER BY seq;

-- name: AgentGapFailedCalls :many
-- Failed gateway calls since since: the tool_run rows spool ingest wrote (connection_ingest.go).
SELECT id, parent_execution_id, project_id, coalesce(started_at, updated_at)::timestamptz AS occurred_at,
  coalesce(data->>'tool', '')::text AS tool, coalesce(data->>'connection', '')::text AS connection,
  coalesce(data->>'errorCode', '')::text AS error_code, coalesce(data->>'outcome', '')::text AS outcome,
  coalesce((data->>'callFailureClasses')::bigint, 0)::bigint AS failure_classes,
  coalesce(data->>'sqlState', '')::text AS sql_state
FROM execution
WHERE kind = 'tool_run' AND state = 'failed' AND coalesce(started_at, updated_at) >= @since::timestamptz
 AND coalesce(data->>'phase', '') <> 'started'
 AND (id NOT LIKE 'call:hub:%' OR data ? 'errorClass');

-- name: AgentGapLegacyCallTime :one
-- The durable fallback used by the rebuild, for a newly ingested call with no start time.
SELECT updated_at FROM execution WHERE id = @id::text AND kind = 'tool_run';

-- name: AgentGapRunExists :one
SELECT EXISTS (SELECT 1 FROM execution WHERE id = @id::text)::bool;

-- name: AgentGapFindings :many
-- Every finding (agent_gap_findings.go): the pass reads them all; the read joins them to their classes.
SELECT class, state, problem_id, session_id, pr, pr_url, release, change_at, before_count, after_count, before_runs, after_runs,
  verdict_at, note, opened_at, updated_at
FROM agent_gap_finding ORDER BY class;

-- name: AgentGapFinding :one
SELECT class, state, problem_id, session_id, pr, pr_url, release, change_at, before_count, after_count, before_runs, after_runs,
  verdict_at, note, opened_at, updated_at
FROM agent_gap_finding WHERE class = @class::text;

-- name: AgentGapFindingPut :exec
-- The whole finding as agentGapFindingTransition decided it; project_id is the Fleet project, whose members and PM
-- conversations see it (a fix goes into Fleet's settings).
INSERT INTO agent_gap_finding(class, project_id, state, problem_id, session_id, pr, pr_url, release, change_at, before_count, after_count,
  before_runs, after_runs, verdict_at, note, opened_at, updated_at)
VALUES (@class::text, @project_id::text, @state::text, sqlc.narg(problem_id)::text, sqlc.narg(session_id)::text, sqlc.narg(pr)::bigint, sqlc.narg(pr_url)::text,
  sqlc.narg(release)::text, sqlc.narg(change_at)::timestamptz, sqlc.narg(before_count)::int, sqlc.narg(after_count)::int,
  sqlc.narg(before_runs)::int, sqlc.narg(after_runs)::int, sqlc.narg(verdict_at)::timestamptz, @note::text, @opened_at::timestamptz, now())
ON CONFLICT (class) DO UPDATE SET state = EXCLUDED.state, problem_id = EXCLUDED.problem_id, session_id = EXCLUDED.session_id,
  pr = EXCLUDED.pr, pr_url = EXCLUDED.pr_url, release = EXCLUDED.release, change_at = EXCLUDED.change_at,
  before_count = EXCLUDED.before_count, after_count = EXCLUDED.after_count, before_runs = EXCLUDED.before_runs,
  after_runs = EXCLUDED.after_runs, verdict_at = EXCLUDED.verdict_at, note = EXCLUDED.note, opened_at = EXCLUDED.opened_at, updated_at = now();

-- name: AgentGapFindingDelete :exec
DELETE FROM agent_gap_finding WHERE class = @class::text;

-- name: AgentGapCorrected :many
-- The database refusals of a window that open no finding. A run is judged when it is over (without a session, after 5
-- minutes), and it corrected a refusal if it later read the same connection with success. served matches a statement
-- that reads a Fleet table another tool serves: that recovery is no stored call, and the grant leaves the table out.
SELECT g.id FROM agent_gap g JOIN execution c ON c.id = g.id
WHERE g.family = 'database-error' AND g.at >= @since::timestamptz AND g.at < @until::timestamptz AND (
  EXISTS (SELECT 1 FROM execution r WHERE r.session_id = c.session_id AND r.kind = 'agent_run' AND r.ended_at IS NULL AND r.started_at <= c.started_at)
  OR (c.session_id IS NULL AND c.ended_at > now() - interval '5 minutes')
  OR (c.data->>'sqlState' = '42501' AND c.project_id = @served_project::text AND c.data->>'detail' ~* @served::text)
  OR EXISTS (SELECT 1 FROM execution o
    WHERE o.project_id = c.project_id AND o.state = 'succeeded' AND o.kind = 'tool_run'
      -- the day bounds the index scan, not the rule
      AND o.started_at >= c.ended_at AND o.started_at < c.ended_at + interval '1 day'
      AND o.data->>'tokenRef' = c.data->>'tokenRef' AND o.data->>'mcpSessionId' IS NOT DISTINCT FROM c.data->>'mcpSessionId'
      AND o.data->>'connection' = c.data->>'connection' AND o.data->>'tool' = c.data->>'tool'));

-- name: AgentGapClassCount :one
-- Failures of one class in [since, until) (the watch's before and after windows).
SELECT coalesce(sum(n), 0)::int FROM (
 SELECT count(*) AS n
 FROM agent_gap g
 LEFT JOIN execution c ON g.family = 'gateway-rejected' AND c.id = g.id
 LEFT JOIN execution x ON g.family = 'gateway-rejected' AND x.id = g.execution_id
 WHERE g.class = @class::text AND g.at >= @since::timestamptz AND g.at < @until::timestamptz AND g.id <> ALL(@corrected::text[])
 GROUP BY g.family, g.line
 HAVING g.family <> 'gateway-rejected' OR count(DISTINCT nullif(
   coalesce(nullif(c.data->>'agentConnectionId', ''), 'bot:' || x.bot_id, c.system_actor,
     nullif(c.data->>'tokenName', ''), c.profile_id, x.config_ref->>'profileId', c.directed_by, ''), '')) >= 2
) observations;

-- name: AgentGapRunCount :one
-- Agent runs started in [since, until): the denominator of a class's rate.
SELECT count(*)::int FROM execution WHERE kind = 'agent_run' AND started_at >= @since::timestamptz AND started_at < @until::timestamptz;

-- name: AgentGapDispatchRows :many
-- The dispatch rows of a window (a reclassification classifies their stored reason again).
SELECT execution_id, project_id, at, tool, line FROM agent_gap WHERE source = 'dispatch' AND at >= @since::timestamptz;

-- name: AgentGapRunRepetition :many
SELECT line FROM agent_gap
WHERE execution_id= @execution_id::text AND class= @class::text AND source='agent' AND tombstoned_at IS NULL
ORDER BY at DESC, id DESC LIMIT 2;

-- name: AgentGapRunProblemExists :one
SELECT EXISTS(SELECT 1 FROM problem WHERE cause=$1 AND tombstoned_at IS NULL);

-- name: RunHealthPut :exec
UPDATE execution SET data=jsonb_set(data,'{runHealth}',@health::jsonb)
WHERE id= @id::text;

-- name: RunHealthTaskWorker :one
SELECT EXISTS (
 SELECT 1 FROM execution e JOIN session s ON s.id=e.session_id
 WHERE e.id=$1 AND e.task_id IS NOT NULL AND task_primary_attempt(e)
 AND NOT (s.payload @> '{"access":"read","branch":false}'
    AND (s.payload->>'role'='reviewer' OR s.payload->>'preset'='review' OR coalesce(s.payload->>'reviewChoice','')<>''))
);

-- name: RunHealthResultNames :many
SELECT name FROM artifact WHERE execution_id=$1 AND state='stored' AND role='original'
 AND scope='prod' AND deleted_at IS NULL AND tombstoned_at IS NULL;

-- name: RunHealthOpenHandoff :one
-- Work handed off and still active: delegations and conversations started by this run or by an earlier run of the
-- same task conversation. A run held by a defect-class placement cause is not active work (same rule as
-- TaskHasPendingWork). Waiting on an earlier run's helpers is a handoff only for a wake or child-result turn that
-- started no helper itself. A run that starts a helper gets the credit only when the previous run of the conversation
-- did not already pass on a handoff, which bounds a helper chain.
WITH cur AS (SELECT id, session_id, task_id, seq, coalesce(data->>'automationSource','') AS source FROM execution WHERE id= @id::text),
runs AS (
 SELECT prev.id, prev.id = cur.id AS own FROM cur JOIN execution prev ON prev.session_id=cur.session_id
  AND prev.task_id=cur.task_id AND prev.seq<=cur.seq AND prev.tombstoned_at IS NULL
),
open AS (
 SELECT r.own FROM runs r JOIN execution c ON c.tombstoned_at IS NULL AND c.state IN ('preparing','running','waiting')
  AND NOT (c.state='preparing' AND c.wait_reason IS NOT NULL AND coalesce((c.data->>'placementDefect')::boolean, false))
  AND (c.parent_execution_id=r.id OR c.session_id IN (
   SELECT s.id FROM session s WHERE s.created_by_execution_id=r.id AND s.tombstoned_at IS NULL))
),
started AS (
 SELECT EXISTS (SELECT 1 FROM execution c WHERE c.parent_execution_id= @id::text)
  OR EXISTS (SELECT 1 FROM session s WHERE s.created_by_execution_id= @id::text) AS started_any
),
previous AS (
 SELECT coalesce((SELECT (prev.data#>>'{runHealth,handoff}')::boolean FROM cur
  JOIN execution prev ON prev.session_id=cur.session_id AND prev.task_id=cur.task_id AND prev.seq<cur.seq
  WHERE prev.tombstoned_at IS NULL AND task_primary_attempt(prev) ORDER BY prev.seq DESC LIMIT 1), false) AS handoff
)
SELECT (
 (EXISTS (SELECT 1 FROM open WHERE own) AND NOT (SELECT handoff FROM previous))
 OR (EXISTS (SELECT 1 FROM open WHERE NOT own) AND NOT (SELECT started_any FROM started)
  AND (SELECT source FROM cur) IN ('builtin:wake','builtin:child-result'))
)::boolean;

-- name: RunHealthQuestionOrDelivery :one
SELECT (
 EXISTS (SELECT 1 FROM question WHERE task_id= @task_id::text AND state='open' AND tombstoned_at IS NULL
  AND kind NOT IN ('rating','acceptance') AND NOT (data ? 'stallEscalation'))
 OR (NOT @result_only::boolean AND EXISTS (SELECT 1 FROM task_delivery_result WHERE task_id= @task_id::text AND nullif(proof->>'url','') IS NOT NULL
  -- A change closed without merge is no delivery: a run that leaves only it delivered nothing.
  AND NOT (proof->>'stage' = 'closed' AND proof->>'delivered' IS DISTINCT FROM 'true')))
)::boolean;
