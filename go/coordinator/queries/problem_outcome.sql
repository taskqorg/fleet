-- What a bot run was given and what became of it (problem_outcome.go).

-- name: RunProblemsGiven :exec
-- The run keeps the Problems it took and why each had woken the bot. Read before the wake clears the reasons.
UPDATE execution SET data = jsonb_set(data, '{wakeProblems}', coalesce(data->'wakeProblems', '{}') || (
  SELECT coalesce(jsonb_object_agg(p.id, coalesce(p.wake_reason, '')), '{}') FROM problem p WHERE p.id = ANY(@ids::text[])))
WHERE id = @execution_id::text;

-- name: RunProblemsSettle :one
-- Takes the run's Problems once: a second settlement of the same run finds none.
UPDATE execution SET data = (data - 'wakeProblems') || jsonb_build_object('settledProblems', data->'wakeProblems')
WHERE id = @execution_id::text AND data ? 'wakeProblems'
RETURNING (data->'settledProblems')::jsonb AS problems;

-- name: ProblemsWithoutOutcome :many
-- The Problems of an ended run that nothing closed, holds, delays or asks about, and that nothing new has woken. The
-- caller checks the linked task. A stalled task has its own ladder; a recovery that runs or waits for its answer is an outcome.
SELECT p.id, p.seq, p.project_id, p.work FROM problem p
WHERE p.id = ANY(@ids::text[]) AND p.state = 'open' AND p.held_at IS NULL AND p.wake_reason IS NULL AND p.stall_stage IS NULL
 AND p.phase NOT IN ('snoozed', 'watching')
 AND NOT EXISTS (SELECT 1 FROM question q WHERE q.id = p.question_id AND q.state = 'open')
 AND NOT (p.source = 'task-recovery' AND (
   EXISTS (SELECT 1 FROM execution e WHERE e.task_id = p.data->>'taskId' AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
     AND e.state IN ('preparing', 'running', 'waiting'))
   OR EXISTS (SELECT 1 FROM question q WHERE q.task_id = p.data->>'taskId' AND q.state = 'open' AND q.tombstoned_at IS NULL)))
ORDER BY p.seq FOR UPDATE OF p;

-- name: ProblemReturn :exec
-- The Problem is pending again.
UPDATE problem SET wake_reason = @reason::text WHERE id = @id::text AND state = 'open';

-- name: ProblemsWorkEnded :execrows
-- A Problem that waited for its linked task is pending again when no task it names is open and one ended after the
-- bot last took it. The code pattern is problemTaskCode's.
UPDATE problem p SET wake_reason = 'work-ended'
WHERE p.state = 'open' AND p.held_at IS NULL AND p.wake_reason IS NULL AND p.owner_bot_id IS NOT NULL AND p.stall_stage IS NULL
 AND p.phase NOT IN ('snoozed', 'watching') AND p.work <> ''
 AND NOT EXISTS (SELECT 1 FROM question q WHERE q.id = p.question_id AND q.state = 'open')
 AND (SELECT bool_and(t.state IN ('completed', 'failed', 'cancelled') OR t.tombstoned_at IS NOT NULL) AND max(t.state_at) > p.woken_at
   FROM regexp_matches(p.work, '\mT-[A-Z0-9]+-[0-9]+\M', 'gi') m
   JOIN entity_code c ON c.code = upper(m[1]) AND c.type = 'T' JOIN task t ON t.id = c.entity_id);
