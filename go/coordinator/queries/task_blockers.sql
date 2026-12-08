-- name: TaskOpenTechnicalBlockers :many
SELECT q.* FROM question q JOIN task t ON t.id=q.task_id
WHERE t.project_id=q.project_id AND t.tombstoned_at IS NULL
 AND t.state IN ('queued','in_progress','waiting','paused')
 AND q.state='open' AND q.tombstoned_at IS NULL AND q.kind='operator_decision' AND q.data->>'blocker'='technical'
 AND (sqlc.narg(task_id)::text IS NULL OR q.task_id=sqlc.narg(task_id))
 AND NOT EXISTS (
  SELECT 1 FROM question a WHERE a.task_id=q.task_id AND a.state='open' AND a.tombstoned_at IS NULL
   AND a.options->'ownerAction'->>'blockerQuestionId'=q.id
 )
ORDER BY q.asked_at,q.id;

-- name: TaskBlockerRoute :exec
UPDATE question SET addressed_to=sqlc.arg(holder), updated_at=now(),
 data=data||jsonb_build_object('blockerBot',sqlc.arg(bot)::text,'blockerRoutedAt',sqlc.arg(routed_at)::timestamptz)
WHERE id=sqlc.arg(id);

-- name: TaskBlockerLastPass :one
SELECT e.id,e.state,coalesce(e.data->'report'->>'summary','')::text AS summary
FROM session s JOIN message m ON m.session_id=s.id JOIN execution e ON e.id=m.execution_id
WHERE s.bot_id=sqlc.arg(bot_id)::text AND s.subject='task:'||sqlc.arg(task_id)::text AND m.session_id=e.session_id AND m.project_id=e.project_id AND m.source='trigger'
 AND e.bot_id=sqlc.arg(bot_id)::text AND e.project_id=sqlc.arg(project_id)::text
 AND e.observation='confirmed' AND e.ended_at IS NOT NULL AND e.state IN ('succeeded','failed','cancelled')
 AND (m.request_id='blocker:'||sqlc.arg(question_id)::text
      OR m.request_id LIKE 'blocker-delivery:'||sqlc.arg(question_id)::text||':%')
ORDER BY e.ended_at DESC,e.seq DESC LIMIT 1;

-- name: TaskBlockerPassRecord :exec
UPDATE question SET updated_at=now(),
 data=data||jsonb_build_object('unansweredReason',sqlc.arg(reason)::text,'unansweredExecution',sqlc.arg(execution)::text)
WHERE id=sqlc.arg(id);

-- name: TaskBlockerDeliveryRecord :exec
UPDATE question SET updated_at=now(),
 data=jsonb_set(data,'{blockerDelivery}',coalesce(data->'blockerDelivery','{}'::jsonb)
   ||jsonb_build_object(sqlc.arg(key)::text,sqlc.arg(reason)::text))
WHERE id=sqlc.arg(id);

-- name: TaskBlockerAdmittedDeliveryPass :one
SELECT EXISTS (
 SELECT 1 FROM message m JOIN execution e ON e.id=m.execution_id
 WHERE e.id=sqlc.arg(execution)::text AND e.bot_id=sqlc.arg(bot)::text
   AND e.project_id=sqlc.arg(project_id)::text AND m.source='trigger'
   AND m.request_id LIKE 'blocker-delivery:'||sqlc.arg(question_id)::text||':%'
)::boolean;
