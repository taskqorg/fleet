-- What a bot run was given and what became of it (problem_outcome.go).

-- name: RunProblemsGiven :many
-- The run keeps the Problems it took and why each had woken the bot. Read before the wake clears the reasons.
WITH prior AS MATERIALIZED (
  SELECT coalesce(data->'wakeProblems', data->'settledProblems', '{}') AS problems
  FROM execution WHERE id = @execution_id::text
), given AS (
  UPDATE problem SET given_to = @execution_id::text WHERE id = ANY(@ids::text[])
  RETURNING id, seq, project_id, coalesce(wake_reason, '') AS reason
), recorded AS (
  UPDATE execution SET data = jsonb_set(data, '{wakeProblems}', coalesce(data->'wakeProblems', '{}') || (
    SELECT coalesce(jsonb_object_agg(id, reason), '{}') FROM given))
  WHERE id = @execution_id::text RETURNING id
)
SELECT g.id, g.seq, g.project_id FROM given g CROSS JOIN recorded CROSS JOIN prior
WHERE NOT (prior.problems ? g.id)
ORDER BY g.seq;

-- name: RunOperations :one
-- 'present' or 'missing' by the run's start records (run_had_operations); '' when they do not say.
SELECT CASE run_had_operations(@execution_id::text) WHEN true THEN 'present' WHEN false THEN 'missing' ELSE '' END::text AS operations;

-- name: RunProblemSet :exec
UPDATE execution SET problem = @problem WHERE id = @id;

-- name: RunProblemsSettle :one
-- Takes the run's Problems once: a second settlement of the same run finds none. A run that was given none is settled once
-- too when its start records say whether it had its operations; it answers null, a wake with questions alone {}.
UPDATE execution SET data = (data - 'wakeProblems') || jsonb_build_object('settledProblems', coalesce(data->'wakeProblems', 'null'))
WHERE id = @execution_id::text AND (data ? 'wakeProblems' OR @recorded::boolean AND NOT data ? 'settledProblems')
RETURNING (data->'settledProblems')::jsonb AS problems;

-- name: RunProblemsWithoutOutcome :many
-- The Problems of an ended run that nothing closed, holds or delays and that wait for nothing. A stalled task has its own
-- ladder. One that rests at a paused task is on the coordinator's list. A run that work names and that ended after this one was
-- given its Problems was waited for: the next batch brings the result. A Problem that a newer run has is that run's.
SELECT p.id, p.seq, p.project_id, p.empty_run_by
FROM problem p
WHERE p.given_to = @execution_id::text AND p.state = 'open' AND p.held_at IS NULL AND p.stall_stage IS NULL
 AND p.phase NOT IN ('snoozed', 'watching') AND problem_waits_for(p) IS NULL AND problem_paused_task(p) IS NULL
 AND NOT EXISTS (SELECT 1 FROM problem_runs(p) e JOIN execution r ON r.id = @execution_id::text
  WHERE e.ended_at > coalesce(to_timestamp((r.data->>'createdAt')::float8 / 1000), r.started_at))
ORDER BY p.seq FOR UPDATE OF p;

-- name: RunProblemsRelease :exec
-- The run has its Problems no longer. An outcome ends the count of empty runs. An idle wake from before the host had the
-- run's start is over.
UPDATE problem SET given_to = NULL, wake_reason = nullif(wake_reason, 'idle'), empty_run_by = CASE WHEN id = ANY(@without_outcome::text[]) THEN empty_run_by END
WHERE given_to = @execution_id::text;

-- name: ProblemReturn :exec
-- The Problem is pending again. A reason that came during the run stays.
UPDATE problem SET wake_reason = coalesce(wake_reason, @reason::text), empty_run_by = coalesce(sqlc.narg(empty_run_by)::text, empty_run_by)
WHERE id = @id::text AND state = 'open';

-- name: ProblemsRunEnded :many
-- The run that the work of these Problems names has ended: the next batch brings its report. It changes only their wake.
UPDATE problem p SET wake_reason = coalesce(nullif(p.wake_reason, 'idle'), 'run-ended')
FROM execution e WHERE e.id = @execution_id::text AND strpos(lower(p.work), e.id) > 0 AND bot_started_run(p.owner_bot_id, e)
 AND p.state = 'open' AND p.held_at IS NULL AND p.phase NOT IN ('snoozed', 'watching')
RETURNING coalesce(p.owner_bot_id, '')::text AS bot;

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
   WHERE h.target IN ('problem:P-' || p.seq, 'problem:' || p.id) AND h.field NOT IN ('open', 'close', 'wake-filter', 'given') AND h.actor <> 'fleet'
   GROUP BY h.actor ORDER BY max(h.at) DESC LIMIT 3) a), '')::text AS tried,
 coalesce((SELECT h.payload->>'reason' FROM audit_log h WHERE h.target = 'problem:P-' || p.seq AND h.field = 'returned' ORDER BY h.seq DESC LIMIT 1), '')::text AS last_return,
 coalesce((SELECT 'run ' || e.id || ' in conversation ' || e.session_id || ' ' || e.state || CASE WHEN e.observation = 'unconfirmed' THEN ' (lost)' ELSE '' END
   || coalesce(': ' || (e.data->'report'->>'summary'), '') FROM problem_runs(p) e ORDER BY e.seq DESC LIMIT 1), '')::text AS started_run
FROM problem p WHERE p.id = ANY(@ids::text[]) ORDER BY p.seq;

-- name: QuestionsForBatch :many
-- The open questions that are due for a bot: they are with it (question_holder), and no run failed or was stopped with them
-- in the last 30 minutes.
SELECT q.id, coalesce(q.code, '')::text AS code, q.kind, coalesce(q.task_id, 'none')::text AS task_id, q.text, q.asked_at,
 coalesce((SELECT to_timestamp((e.data->>'createdAt')::float8 / 1000) FROM execution e WHERE e.id = q.data->>'batchRun'), q.asked_at)::timestamptz AS waits_since
FROM question q WHERE q.state = 'open' AND q.tombstoned_at IS NULL AND q.addressed_to = 'bot:' || sqlc.arg(bot)::text AND question_holder(q) = 'bot'
 AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.id = q.data->>'batchRun' AND e.bot_id = sqlc.arg(bot)::text AND e.observation = 'confirmed'
  AND e.state IN ('failed', 'cancelled') AND e.ended_at + interval '30 minutes' > sqlc.arg(batch_at)::timestamptz)
ORDER BY q.asked_at, q.seq;

-- name: RunQuestionsGiven :exec
UPDATE question SET data = coalesce(data, '{}') || jsonb_build_object('batchRun', @execution_id::text) WHERE id = ANY(@ids::text[]);

-- name: RunQuestionsSettle :exec
-- A run of the bot that worked left these questions open. The second one puts them on the coordinator's list (question_waiting_since).
UPDATE question SET data = (data - 'unansweredAt') || jsonb_build_object('emptyRunBy', @bot::text)
 || CASE WHEN data->>'emptyRunBy' = @bot::text THEN jsonb_build_object('unansweredAt', now()) ELSE '{}' END
WHERE state = 'open' AND addressed_to = 'bot:' || @bot::text AND data->>'batchRun' = @execution_id::text;

-- name: BotWakeEnded :exec
-- Counts the bot's failed wakes in a row; a run that looked at its Problems ends the row.
UPDATE bot SET failed_wakes = CASE WHEN @failed::bool THEN failed_wakes + 1 ELSE 0 END WHERE id = @id::text;

-- name: BotHostWithoutOperations :one
-- The host of the bot's last ended run, when that run had no Fleet operations; else ''.
SELECT coalesce((SELECT CASE WHEN NOT run_had_operations(last.id) THEN last.host_id END FROM (SELECT e.id, e.host_id FROM execution e
 WHERE e.bot_id = @bot::text AND e.kind = 'agent_run' AND e.state IN ('succeeded', 'failed', 'cancelled') AND e.host_id IS NOT NULL
 ORDER BY e.seq DESC LIMIT 1) last), '')::text AS host;

-- name: BotWakesFailing :one
SELECT wakes_failing FROM bot WHERE id = @id::text;

-- name: BotWakesAgain :exec
-- The Problem about the bot is closed: its items are due now, and one more failed wake puts it back on the list.
WITH again AS (UPDATE bot SET failed_wakes = 2 WHERE id = @id::text AND wakes_failing RETURNING id)
UPDATE problem SET wake_reason = 'interrupted' FROM again
WHERE owner_bot_id = again.id AND state = 'open' AND wake_reason = 'interrupted-wait';

-- name: ProblemWaitsFor :one
SELECT coalesce(problem_waits_for(p), '')::text AS waits_for FROM problem p WHERE p.id = @id::text;

-- name: ProblemTakeoverWait :one
-- Empty unless the Problem waits now and every reference in refs is among what it waits for, both read in one statement.
SELECT coalesce(o.fingerprint, '')::text
FROM problem p LEFT JOIN LATERAL problem_takeover_observation(p) o ON o.waiting AND NOT EXISTS (
 SELECT 1 FROM unnest(@refs::text[]) r(ref) WHERE NOT EXISTS (SELECT 1 FROM problem_wait_subjects(p) w
  WHERE upper(w.ref) = upper(r.ref) AND w.kind <> 'notice' AND NOT w.unconfirmed))
WHERE p.id = @id::text;

-- name: ProblemTakeoverStatus :one
SELECT coalesce(t.reference, '')::text AS reference, coalesce(t.accepted, false)::bool AS accepted
FROM problem p LEFT JOIN LATERAL problem_takeover_status(p) t ON true WHERE p.id = @id::text;

-- name: ProblemsIdle :many
-- The rule that no Problem rests without an end: one that nothing wakes, holds or delays, that no live run has and that waits
-- for nothing is pending again (a linked task or question ended, a recovery came to nothing). A bot's snooze ends with
-- what it waited for; a person's keeps its time, and the snooze is of whoever wrote its phase or date last. One that rests at
-- a paused task is on the coordinator's list instead. Left out: what the wake batch leaves out too.
UPDATE problem p SET wake_reason = 'idle',
 phase = CASE WHEN p.phase = 'snoozed' THEN 'new' ELSE p.phase END, phase_at = CASE WHEN p.phase = 'snoozed' THEN now() ELSE p.phase_at END,
 snoozed_until = NULL
WHERE p.state = 'open' AND p.tombstoned_at IS NULL AND p.held_at IS NULL AND p.wake_reason IS NULL AND p.owner_bot_id IS NOT NULL AND p.stall_stage IS NULL
 AND p.source NOT IN ('reader-watch', 'stuck-cluster') AND (p.data->>'affectedBotId') IS DISTINCT FROM p.owner_bot_id
 AND (p.phase NOT IN ('snoozed', 'watching') OR p.phase = 'snoozed' AND coalesce((SELECT a.actor LIKE 'execution:%' FROM audit_log a
   WHERE a.target = 'problem:P-' || p.seq AND a.field IN ('phase', 'snoozedUntil') ORDER BY a.seq DESC LIMIT 1), false))
 AND problem_holder(p) IS DISTINCT FROM 'run' AND problem_waits_for(p) IS NULL AND (p.phase = 'snoozed' OR problem_paused_task(p) IS NULL)
RETURNING p.id, p.seq, p.project_id;

-- name: ProblemsUntaken :many
-- A hand-up that nobody took for 30 minutes wakes the bot that made it, once: a reopening that puts the holder back is no new
-- hand-up. Once more when the last task or question that it waited for has ended. Not while the bot is paused, nor while a
-- paused task, an open question or a live run holds it.
UPDATE problem p SET wake_reason = 'untaken'
WHERE p.state = 'open' AND p.tombstoned_at IS NULL AND p.held_at <= now() - interval '30 minutes' AND p.phase NOT IN ('snoozed', 'watching') AND p.misses < 2
 AND p.held_by = 'bot:' || p.owner_bot_id AND p.wake_reason IS DISTINCT FROM 'untaken'
 AND EXISTS (SELECT 1 FROM bot b WHERE b.id = p.owner_bot_id AND NOT b.paused AND NOT b.wakes_failing AND b.tombstoned_at IS NULL)
 AND NOT EXISTS (SELECT 1 FROM task t WHERE t.id = p.data->>'taskId' AND t.state = 'paused')
 AND NOT EXISTS (SELECT 1 FROM question q WHERE q.state = 'open' AND q.tombstoned_at IS NULL
  AND (q.id = p.question_id OR q.data->>'problemId' = p.id OR q.task_id = p.data->>'taskId'))
 AND NOT EXISTS (SELECT 1 FROM problem_wait_subjects(p) w WHERE w.kind IN ('question', 'owner_question', 'run'))
 AND problem_holder(p) IS DISTINCT FROM 'run'
 AND NOT EXISTS (SELECT 1 FROM audit_log w WHERE w.target = 'problem:P-' || p.seq AND w.field = 'returned' AND w.value = '"untaken"'
  AND w.at > GREATEST((SELECT max(h.at) FROM audit_log h WHERE h.target = w.target AND h.field = 'holder' AND h.value = '"coordinator"'
   AND NOT EXISTS (SELECT 1 FROM audit_log o WHERE o.target = h.target AND o.field = 'open' AND o.at = h.at)), (SELECT e.ended_at FROM problem_wait_ended(p) e), '-infinity'))
RETURNING p.id, p.seq, p.project_id, coalesce((SELECT e.label FROM problem_wait_ended(p) e), '')::text AS ended;

-- name: ProblemWorkRuns :many
-- The runs, by id, that a Problem's work names, and whether it can wait for them, by the one definition of a wait: a run that its bot
-- started and that is not over, or the live run of the task that it recovers.
SELECT DISTINCT lower(m[1])::text AS id, EXISTS (SELECT 1 FROM problem_wait_subjects(p) w WHERE w.kind = 'run' AND w.ref = lower(m[1]) AND w.ref <> @caller::text)::bool AS waits
FROM problem p CROSS JOIN LATERAL regexp_matches(p.work, '\m([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\M', 'gi') m WHERE p.id = @id::text;

-- name: RunWokenUntaken :one
-- The run was woken for this hand-up of its bot because nobody took it.
SELECT EXISTS (SELECT 1 FROM execution WHERE id = @execution_id::text AND data @> jsonb_build_object('wakeProblems', jsonb_build_object(@problem_id::text, 'untaken')))::bool;
