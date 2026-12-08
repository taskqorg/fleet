-- Dispatch recorded its take on the run and wrote a start command in the same transaction.
-- task_take has its own audit entry. Use the shared sequence to separate the two writers.
WITH takes AS (
 SELECT t.id, t.directed_by, e.data#>>'{effectiveAccount,holder}' AS holder,
  nullif(e.data->>'takenFrom','') AS previous_director,
  coalesce(c.seq,e.seq) AS take_seq, a.value #>> '{}' AS explicit_director
 FROM execution e
 LEFT JOIN session s ON s.id=e.session_id
 JOIN task t ON t.id=coalesce(nullif(s.payload->>'deliveryId',''),e.task_id)
  AND t.project_id IS NOT DISTINCT FROM e.project_id
 LEFT JOIN LATERAL (
  SELECT seq FROM command WHERE execution_id=e.id AND kind='start' ORDER BY seq DESC LIMIT 1
 ) c ON true
 LEFT JOIN LATERAL (
  SELECT seq, value FROM audit_log WHERE target='task:'||t.id AND field='directedBy' ORDER BY seq DESC LIMIT 1
 ) a ON true
 WHERE t.state IN ('queued','in_progress','waiting','paused') AND t.tombstoned_at IS NULL AND t.taken_from IS NOT NULL
  AND e.kind='agent_run' AND e.tombstoned_at IS NULL AND e.account_id IS NOT NULL
  AND e.data->'effectiveAccount' @> jsonb_build_object('accountId',e.account_id,'taken',true)
  AND nullif(e.data#>>'{effectiveAccount,holder}','') IS NOT NULL AND e.data ? 'takenFrom'
  AND (a.seq IS NULL OR coalesce(c.seq,e.seq)>a.seq)
), history AS (
 SELECT DISTINCT ON (id) id, directed_by, holder,
  coalesce(explicit_director, first_value(previous_director) OVER (PARTITION BY id ORDER BY take_seq)) AS original_director
 FROM takes ORDER BY id, take_seq DESC
)
UPDATE task t SET directed_by=h.original_director, taken_from=NULL
FROM history h WHERE t.id=h.id AND h.directed_by=h.holder;

DO $$ BEGIN IF EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid='session'::regclass AND tgname='session_director_immutable') THEN ALTER TABLE session DISABLE TRIGGER session_director_immutable; END IF; END $$;

WITH original AS (
 SELECT DISTINCT ON (s.id) s.id, e.data->>'takenFrom' AS director
 FROM session s
 JOIN execution e ON e.session_id=s.id AND e.task_id=s.task_id AND e.project_id=s.project_id
 WHERE s.archived_at IS NULL AND s.tombstoned_at IS NULL AND s.directed_by ~ '^fleet-machine-[a-z0-9][a-z0-9-]{0,47}$'
  AND s.bot_id IS NULL AND s.pipeline_run_id IS NULL
  AND coalesce(nullif(s.payload->>'deliveryId',''),s.task_id)=s.task_id
  AND e.kind='agent_run' AND e.observation='confirmed' AND e.tombstoned_at IS NULL AND e.account_id IS NOT NULL
  AND e.data->'effectiveAccount' @> jsonb_build_object('holder',s.directed_by,'accountId',e.account_id,'taken',true)
  AND nullif(e.data->>'takenFrom','') IS NOT NULL AND e.data->>'takenFrom'<>s.directed_by
 ORDER BY s.id,e.seq
)
UPDATE session s SET directed_by=o.director
FROM original o WHERE s.id=o.id;

DO $$ BEGIN IF EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid='session'::regclass AND tgname='session_director_immutable') THEN ALTER TABLE session ENABLE TRIGGER session_director_immutable; END IF; END $$;

DROP FUNCTION IF EXISTS fleet_session_machine_take(text,text,text);
