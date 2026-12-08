-- Apply task close to existing settled conversations even if their worktree
-- was already released before archive became part of delivery.
WITH related AS (
  SELECT s.id, coalesce(s.task_id,
    CASE WHEN starts_with(s.subject, 'task:') THEN substr(s.subject, 6) END,
    (SELECT e.task_id FROM execution e WHERE e.session_id = s.id AND e.task_id IS NOT NULL
      AND e.kind = 'agent_run' ORDER BY e.seq DESC LIMIT 1),
    parent.task_id) AS task_id
  FROM session s
  LEFT JOIN execution parent ON parent.id = coalesce(s.created_by_execution_id, s.parent_execution_id)
    AND (s.payload->>'preset' = 'review' OR s.payload->>'role' = 'reviewer')
  WHERE s.archived_at IS NULL AND s.tombstoned_at IS NULL
)
UPDATE session s SET archived_at = now(), updated_at = now()
FROM related r JOIN task t ON t.id = r.task_id
WHERE r.id = s.id AND t.state IN ('completed', 'failed', 'cancelled') AND t.tombstoned_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.session_id = s.id AND e.state IN ('preparing','running','waiting'))
  AND NOT EXISTS (SELECT 1 FROM command c WHERE c.session_id = s.id AND c.status IN ('pending','accepted','started'))
  AND NOT EXISTS (SELECT 1 FROM question q WHERE q.session_id = s.id AND q.state = 'open')
  AND NOT EXISTS (SELECT 1 FROM artifact a JOIN execution e ON e.id = a.execution_id
                  WHERE e.session_id = s.id AND a.state = 'pending' AND a.tombstoned_at IS NULL);
