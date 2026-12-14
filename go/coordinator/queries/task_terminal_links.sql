-- name: TaskDirectOpenQuestions :many
-- The open questions and approval cards linked directly to a task (question.task_id), oldest first.
SELECT id FROM question WHERE state='open' AND tombstoned_at IS NULL AND task_id=sqlc.arg(task_id)::text ORDER BY seq;

-- name: TerminalTaskLinkTasks :many
-- Completed or cancelled tasks that still own an open question, approval or task-recovery Problem directly, by seq.
SELECT t.id, t.seq FROM task t
WHERE t.state IN ('completed','cancelled') AND t.seq > sqlc.arg(after_seq)::bigint
 AND (EXISTS (SELECT 1 FROM question q WHERE q.task_id=t.id AND q.state='open' AND q.tombstoned_at IS NULL)
  OR EXISTS (SELECT 1 FROM problem p WHERE p.source='task-recovery' AND p.state='open' AND p.tombstoned_at IS NULL
   AND p.data->>'taskId'=t.id))
ORDER BY t.seq LIMIT sqlc.arg(lim)::int;

-- name: TerminalTaskLinkCounts :one
-- Open direct links of completed or cancelled tasks (approval cards apart from questions) and every open Problem.
SELECT
 (SELECT count(*) FROM question q JOIN task t ON t.id=q.task_id
  WHERE t.state IN ('completed','cancelled') AND q.state='open' AND q.tombstoned_at IS NULL AND NOT (q.data ? 'approval'))::bigint AS questions,
 (SELECT count(*) FROM question q JOIN task t ON t.id=q.task_id
  WHERE t.state IN ('completed','cancelled') AND q.state='open' AND q.tombstoned_at IS NULL AND q.data ? 'approval')::bigint AS approvals,
 (SELECT count(*) FROM problem p JOIN task t ON t.id=p.data->>'taskId'
  WHERE t.state IN ('completed','cancelled') AND p.source='task-recovery' AND p.state='open' AND p.tombstoned_at IS NULL)::bigint AS recovery_problems,
 (SELECT count(*) FROM problem p WHERE p.state='open' AND p.tombstoned_at IS NULL)::bigint AS open_problems;

-- name: TerminalTaskLinkBacklogRecord :one
-- The recorded backlog pass of a task: its stored before counts and, once complete, its result.
SELECT coalesce((SELECT value FROM audit_log WHERE target='task:'||sqlc.arg(task_id)::text AND field='terminal_links_backlog_before' ORDER BY seq LIMIT 1), 'null'::jsonb)::jsonb AS before,
 EXISTS (SELECT 1 FROM audit_log WHERE target='task:'||sqlc.arg(task_id)::text AND field='terminal_links_backlog')::boolean AS done;

-- name: TaskIDByCode :one
SELECT id FROM task WHERE code=sqlc.arg(code)::text;
