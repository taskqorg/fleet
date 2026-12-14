-- Run budget per task (task_run_budget.go).

-- name: TaskRunBudgetCount :one
-- The task's agent runs, each once: a failed host-fault copy is replaced by the run that went on, so it is skipped.
SELECT count(*)::int FROM execution
WHERE kind='agent_run' AND tombstoned_at IS NULL AND NOT (data ? 'resumeReplacedBy') AND (task_id=@task_id OR review_task_id=@task_id);

-- name: TaskRunBudgetStop :exec
UPDATE task SET wait_reason=@wait_reason, updated_at=now()
WHERE id=@id AND state IN ('queued','in_progress','waiting') AND wait_reason IS DISTINCT FROM @wait_reason;
