-- Past the run mark Fleet holds nothing any more (owner decision 2026-12-23, docs/contracts/task-lifecycle.md#run-budget).
-- A message that the former hard stop kept ("run budget reached (N runs)") would start a run at the next promotion, also
-- when its task is finished. Those are cancelled as every queued message is: the state, with the reason in its error. On an
-- open task the message stays queued and starts.
SELECT migration_save_changes('queued_message');
UPDATE queued_message m SET state = 'cancelled', updated_at = now(),
  payload = jsonb_set(m.payload, '{error}', to_jsonb((m.payload->>'error') || '; cancelled: the task is finished'))
FROM session s, task t
WHERE s.id = m.session_id AND t.id = coalesce(nullif(m.task_id, ''), s.task_id)
  AND m.state IN ('queued', 'steering') AND starts_with(m.payload->>'error', 'run budget reached')
  AND (t.state IN ('completed', 'failed', 'cancelled') OR t.tombstoned_at IS NOT NULL);
