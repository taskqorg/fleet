-- What a bot run was given and what became of it (problem_outcome.go).

-- name: RunProblemsGiven :exec
-- The run keeps the Problems it took and why each had woken the bot. Read before the wake clears the reasons.
WITH given AS (
  UPDATE problem SET given_to = @execution_id::text WHERE id = ANY(@ids::text[]) RETURNING id, coalesce(wake_reason, '') AS reason
)
UPDATE execution SET data = jsonb_set(data, '{wakeProblems}', coalesce(data->'wakeProblems', '{}') || (
  SELECT coalesce(jsonb_object_agg(id, reason), '{}') FROM given))
WHERE id = @execution_id::text;

-- name: RunProblemsSettle :one
-- Takes the run's Problems once: a second settlement of the same run finds none.
UPDATE execution SET data = (data - 'wakeProblems') || jsonb_build_object('settledProblems', data->'wakeProblems')
WHERE id = @execution_id::text AND data ? 'wakeProblems'
RETURNING (data->'settledProblems')::jsonb AS problems;

-- name: RunProblemsWithoutOutcome :many
-- The Problems of an ended run that nothing closed, holds or delays and that wait for nothing. A stalled task has its own
-- ladder. One that rests at a paused task is on the coordinator's list. A Problem that a newer run has is that run's.
SELECT p.id, p.seq, p.project_id, p.empty_run_by,
 -- A run at work that this one started, or the one in the Problem's own conversation.
 coalesce((SELECT e.id FROM session s JOIN execution e ON e.session_id = s.id
   WHERE (s.created_by_execution_id = @execution_id::text OR s.bot_id = p.owner_bot_id AND s.subject = 'problem:' || p.id)
    AND e.kind = 'agent_run' AND e.id <> @execution_id::text AND e.state IN ('preparing', 'running', 'waiting') ORDER BY e.seq LIMIT 1), '')::text AS started_run
FROM problem p
WHERE p.given_to = @execution_id::text AND p.state = 'open' AND p.held_at IS NULL AND p.stall_stage IS NULL
 AND p.phase NOT IN ('snoozed', 'watching') AND problem_waits_for(p) IS NULL AND problem_paused_task(p) IS NULL
ORDER BY p.seq FOR UPDATE OF p;

-- name: RunProblemsRelease :exec
-- The run has its Problems no longer. An outcome ends the count of empty runs.
UPDATE problem SET given_to = NULL, empty_run_by = CASE WHEN id = ANY(@without_outcome::text[]) THEN empty_run_by END
WHERE given_to = @execution_id::text;

-- name: ProblemReturn :exec
-- The Problem is pending again. A reason that came during the run stays.
UPDATE problem SET wake_reason = coalesce(wake_reason, @reason::text), empty_run_by = coalesce(sqlc.narg(empty_run_by)::text, empty_run_by)
WHERE id = @id::text AND state = 'open';

-- name: ProblemWaitsForRun :exec
UPDATE problem SET given_to = @execution_id::text WHERE id = @id::text AND state = 'open';

-- name: ProblemsRunEnded :execrows
-- The run that these Problems waited for has ended. given_to keeps it: the next batch names it with its report.
UPDATE problem SET wake_reason = coalesce(wake_reason, 'run-ended')
WHERE given_to = @execution_id::text AND state = 'open' AND held_at IS NULL AND phase NOT IN ('snoozed', 'watching') AND owner_bot_id IS NOT NULL;

-- name: ProblemsDossier :many
-- What a batch says about each of its Problems besides the row: from the history rows on problem:P-<seq> (problemHistory,
-- problemUpdateOp, settleRunProblems) and problem:<id> (stall passes, hand-offs).
SELECT p.id, p.opened_at, p.seen_at, p.reopened, p.note, p.work, coalesce(problem_waits_for(p), '')::text AS waits_for,
 coalesce(p.data->>'url', p.data->>'change', '')::text AS url, coalesce(p.data->>'executionId', '')::text AS run,
 coalesce(p.data->>'traceId', '')::text AS trace, coalesce(p.data->>'taskId', '')::text AS task,
 coalesce((SELECT string_agg(c.reason || ' ' || c.n, ', ' ORDER BY c.reason) FROM (SELECT h.value->>0 AS reason, count(*) AS n FROM audit_log h
   WHERE h.target = 'problem:P-' || p.seq AND h.field = 'close' GROUP BY 1) c), '')::text AS closes,
 coalesce((SELECT h.payload->>'reason' FROM audit_log h WHERE h.target = 'problem:P-' || p.seq AND h.field = 'close' ORDER BY h.seq DESC LIMIT 1), '')::text AS last_close,
 coalesce((SELECT string_agg(a.actor || ' ' || a.did || ' ' || to_char(a.at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI'), '; ' ORDER BY a.at DESC) FROM (
   SELECT h.actor, string_agg(DISTINCT h.field || coalesce(' ' || (h.value->>0), ''), ', ') AS did, max(h.at) AS at FROM audit_log h
   WHERE h.target IN ('problem:P-' || p.seq, 'problem:' || p.id) AND h.field NOT IN ('open', 'close') AND h.actor <> 'fleet'
   GROUP BY h.actor ORDER BY max(h.at) DESC LIMIT 3) a), '')::text AS tried,
 coalesce((SELECT h.payload->>'reason' FROM audit_log h WHERE h.target = 'problem:P-' || p.seq AND h.field = 'returned' ORDER BY h.seq DESC LIMIT 1), '')::text AS last_return,
 coalesce((SELECT 'run ' || e.id || ' in conversation ' || e.session_id || ' ' || e.state || coalesce(': ' || (e.data->'report'->>'summary'), '') FROM execution e
   WHERE e.id = p.given_to AND e.ended_at IS NOT NULL), '')::text AS started_run
FROM problem p WHERE p.id = ANY(@ids::text[]) ORDER BY p.seq;

-- name: QuestionsForBatch :many
-- The open questions addressed to a bot. due: it wakes the bot by itself, because no run that worked has had it; a run that
-- failed or was stopped leaves it for the next one after 30 minutes. The others ride along with the next batch.
SELECT q.id, coalesce(q.code, '')::text AS code, q.kind, coalesce(q.task_id, 'none')::text AS task_id, q.text, q.asked_at,
 CASE WHEN EXISTS (SELECT 1 FROM bot b WHERE b.id = sqlc.arg(bot)::text AND b.wakes_failing) THEN false
  WHEN EXISTS (SELECT 1 FROM execution e WHERE e.id = q.data->>'batchRun' AND e.bot_id = sqlc.arg(bot)::text
   AND (e.state IN ('preparing', 'running', 'waiting', 'succeeded') OR e.observation = 'unconfirmed' OR e.ended_at + interval '30 minutes' > sqlc.arg(batch_at)::timestamptz)) THEN false
  ELSE true END::bool AS due
FROM question q WHERE q.state = 'open' AND q.tombstoned_at IS NULL AND q.addressed_to = 'bot:' || sqlc.arg(bot)::text ORDER BY q.asked_at, q.seq;

-- name: RunQuestionsGiven :exec
UPDATE question SET data = coalesce(data, '{}') || jsonb_build_object('batchRun', @execution_id::text) WHERE id = ANY(@ids::text[]);

-- name: BotTakesProblems :one
SELECT EXISTS (SELECT 1 FROM trigger t WHERE t.bot_id = @bot::text AND t.enabled AND 'problem' = ANY(t.if_changed));

-- name: BotWakeEnded :exec
-- Counts the bot's failed wakes in a row; a run that looked at its Problems ends the row.
UPDATE bot SET failed_wakes = CASE WHEN @failed::bool THEN failed_wakes + 1 ELSE 0 END WHERE id = @id::text;

-- name: BotWakesFailing :one
SELECT wakes_failing FROM bot WHERE id = @id::text;

-- name: BotWakesAgain :exec
-- The Problem about the bot is closed: its items are due now, and one more failed wake puts it back on the list.
WITH again AS (UPDATE bot SET failed_wakes = 2 WHERE id = @id::text AND wakes_failing RETURNING id)
UPDATE problem SET wake_reason = 'interrupted' FROM again
WHERE owner_bot_id = again.id AND state = 'open' AND wake_reason = 'interrupted-wait';

-- name: ProblemWaitsFor :one
SELECT coalesce(problem_waits_for(p), '')::text AS waits_for FROM problem p WHERE p.id = @id::text;

-- name: ProblemPausedTask :one
SELECT coalesce(problem_paused_task(p), '')::text AS code FROM problem p WHERE p.id = @id::text;

-- name: ProblemsIdle :many
-- The rule that no Problem rests without an end: one that nothing wakes, holds or delays, that no run has and that waits
-- for nothing is pending again (a linked task or question ended, a recovery came to nothing). A bot's snooze ends with
-- what it waited for; a person's keeps its time, and the snooze is of whoever wrote its phase or date last. One that rests at
-- a paused task is on the coordinator's list instead. Left out: what the wake batch leaves out too.
UPDATE problem p SET wake_reason = 'idle',
 phase = CASE WHEN p.phase = 'snoozed' THEN 'new' ELSE p.phase END, phase_at = CASE WHEN p.phase = 'snoozed' THEN now() ELSE p.phase_at END,
 snoozed_until = NULL
WHERE p.state = 'open' AND p.tombstoned_at IS NULL AND p.held_at IS NULL AND p.wake_reason IS NULL AND p.owner_bot_id IS NOT NULL AND p.stall_stage IS NULL
 AND p.source NOT IN ('reader-watch', 'stuck-cluster') AND (p.data->>'affectedBotId') IS DISTINCT FROM p.owner_bot_id
 AND NOT (p.source = 'review-convergence' AND p.cause LIKE 'review-nonconvergent:%' AND NOT 'available' IN (coalesce(p.data->>'restartState', ''), coalesce(p.data->>'adoptState', '')))
 AND (p.phase NOT IN ('snoozed', 'watching') OR p.phase = 'snoozed' AND coalesce((SELECT a.actor LIKE 'execution:%' FROM audit_log a
   WHERE a.target = 'problem:P-' || p.seq AND a.field IN ('phase', 'snoozedUntil') ORDER BY a.seq DESC LIMIT 1), false))
 AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.id = p.given_to AND (e.state IN ('preparing', 'running', 'waiting') OR e.observation = 'unconfirmed'))
 -- A run of the release before given_to names no Problems: while it works, its conversation's Problems are not idle.
 AND NOT EXISTS (SELECT 1 FROM session s JOIN execution e ON e.session_id = s.id WHERE s.bot_id = p.owner_bot_id AND s.subject IN ('problems', 'problem:' || p.id)
  AND e.kind = 'agent_run' AND e.state IN ('preparing', 'running', 'waiting') AND NOT e.data ? 'wakeProblems')
 AND problem_waits_for(p) IS NULL AND (p.phase = 'snoozed' OR problem_paused_task(p) IS NULL)
RETURNING p.id, p.seq, p.project_id;
