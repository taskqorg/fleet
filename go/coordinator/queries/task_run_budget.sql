-- Run budget per task (task_run_budget.go).

-- name: TaskRunBudgetCount :one
-- The task's agent runs, each once: a failed host-fault copy is replaced by the run that went on, so it is skipped.
SELECT count(*)::int FROM execution
WHERE kind='agent_run' AND tombstoned_at IS NULL AND NOT (data ? 'resumeReplacedBy') AND (task_id = @task_id::text OR review_task_id = @task_id::text);

-- name: TaskRunBudgetStop :exec
UPDATE task SET wait_reason = @wait_reason::text, updated_at=now()
WHERE id = @id::text AND state IN ('queued','in_progress','waiting') AND wait_reason IS DISTINCT FROM @wait_reason::text;

-- name: TaskRunBudgetSkip :exec
-- A rejected native launch is replaced by a new run: it stops counting before the replacement is admitted.
UPDATE execution SET data = data || jsonb_build_object('resumeReplacedBy', id) WHERE id = @id::text AND NOT (data ? 'resumeReplacedBy');
