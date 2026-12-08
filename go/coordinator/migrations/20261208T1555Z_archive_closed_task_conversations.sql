-- Apply task close to existing settled conversations even if their worktree
-- was already released before archive became part of delivery.
WITH closed_tasks AS MATERIALIZED (
  SELECT id FROM task WHERE state IN ('completed', 'failed', 'cancelled') AND tombstoned_at IS NULL
), candidates AS (
  SELECT s.id FROM closed_tasks t JOIN session s ON s.task_id = t.id
  UNION
  SELECT s.id FROM closed_tasks t JOIN session s ON s.subject = 'task:' || t.id
  UNION
  SELECT e.session_id FROM closed_tasks t JOIN execution e ON e.task_id = t.id
    WHERE e.kind = 'agent_run' AND e.session_id IS NOT NULL
  UNION
  SELECT s.id FROM closed_tasks t JOIN execution parent ON parent.task_id = t.id
    JOIN session s ON coalesce(s.created_by_execution_id, s.parent_execution_id) = parent.id
    WHERE s.payload->>'preset' = 'review' OR s.payload->>'role' = 'reviewer'
), related AS (
  SELECT s.id, coalesce(s.task_id,
    CASE WHEN starts_with(s.subject, 'task:') THEN substr(s.subject, 6) END,
    (SELECT e.task_id FROM execution e WHERE e.session_id = s.id AND e.task_id IS NOT NULL
      AND e.kind = 'agent_run' ORDER BY e.seq DESC LIMIT 1),
    parent.task_id) AS task_id
  FROM candidates c JOIN session s ON s.id = c.id
  LEFT JOIN execution parent ON parent.id = coalesce(s.created_by_execution_id, s.parent_execution_id)
    AND (s.payload->>'preset' = 'review' OR s.payload->>'role' = 'reviewer')
  WHERE s.archived_at IS NULL AND s.tombstoned_at IS NULL
)
UPDATE session s SET archived_at = now(), updated_at = now()
FROM related r JOIN closed_tasks t ON t.id = r.task_id
WHERE r.id = s.id
  AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.session_id = s.id AND e.state IN ('preparing','running','waiting'))
  AND NOT EXISTS (SELECT 1 FROM command c WHERE c.session_id = s.id AND c.status IN ('pending','accepted','started'))
  AND NOT EXISTS (SELECT 1 FROM question q WHERE q.session_id = s.id AND q.state = 'open')
  AND NOT EXISTS (SELECT 1 FROM artifact a JOIN execution e ON e.id = a.execution_id
                  WHERE e.session_id = s.id AND a.state = 'pending' AND a.tombstoned_at IS NULL);
