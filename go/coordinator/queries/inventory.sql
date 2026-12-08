-- name: InventorySessions :many
-- The state of each session a host's inventory names (host_inventory.go, docs/designs/fleet-host-cleanup.md#11-inventory-reconcile),
-- in one query over the batch: whether it is known and live, its kind, and what keeps it from being settled.
SELECT d.id::text AS id,
  (s.id IS NOT NULL AND s.tombstoned_at IS NULL)::bool AS known,
  coalesce(s.project_id, '')::text AS project_id,
  (s.archived_at IS NOT NULL)::bool AS archived,
  (s.pipeline_run_id IS NOT NULL)::bool AS pipeline,
  (t.accepted_at IS NOT NULL)::bool AS accepted,
  coalesce(t.state IN ('completed', 'failed', 'cancelled'), false)::bool AS task_terminal,
  (s.bot_id IS NOT NULL)::bool AS bot,
  coalesce(s.payload->'cleanupMerge', '{}'::jsonb)::jsonb AS merges,
  (EXISTS(SELECT 1 FROM execution e WHERE e.session_id = d.id)
    AND NOT EXISTS(SELECT 1 FROM execution e WHERE e.session_id = d.id AND e.state NOT IN ('succeeded','failed','cancelled')))::bool AS all_terminal,
  coalesce((SELECT bool_or(e.state IN ('preparing', 'running', 'waiting')) FROM execution e WHERE e.session_id = d.id), false)::bool AS live,
  EXISTS(SELECT 1 FROM command c WHERE c.session_id = d.id AND c.status IN ('pending', 'accepted', 'started'))::bool AS busy,
  EXISTS(SELECT 1 FROM question x WHERE x.session_id = d.id AND x.state = 'open')::bool AS asking,
  EXISTS(SELECT 1 FROM artifact a JOIN execution e ON e.id = a.execution_id WHERE e.session_id = d.id AND a.tombstoned_at IS NULL AND a.state = 'pending')::bool AS uploading,
  NOT EXISTS(SELECT 1 FROM artifact a JOIN execution e ON e.id = a.execution_id WHERE e.session_id = d.id AND a.tombstoned_at IS NULL AND
    (a.state <> 'stored' OR NOT EXISTS (
      SELECT 1 FROM artifact_copy c JOIN store g ON g.id = c.store_id
      WHERE c.artifact_id = a.id AND c.state = 'verified' AND g.state IN ('reachable', 'full')
        AND NOT EXISTS (SELECT 1 FROM artifact_copy p WHERE p.store_id = c.store_id AND p.state = 'purge_pending')
    )))::bool AS outputs_stored
FROM unnest(@ids::text[]) AS d(id)
LEFT JOIN session s ON s.id = d.id
LEFT JOIN task t ON t.id = coalesce(s.task_id, (
  SELECT e.task_id FROM execution e WHERE e.session_id = d.id AND e.task_id IS NOT NULL ORDER BY e.seq DESC LIMIT 1
));

-- name: KeptTeardownWorkspaces :many
-- A keep is scoped to the last execution of each workspace. Recover the
-- effective proof from the command that produced the latest refusal.
WITH latest AS (
  SELECT DISTINCT ON (execution_id) execution_id, id, event_seq, at,
    coalesce(payload->'data'->>'reason', '')::text AS reason,
    coalesce(payload->'data'->>'mergedHead', '')::text AS merged_head
  FROM event
  WHERE execution_id = ANY(@ids::text[]) AND type = 'teardown'
  ORDER BY execution_id, at DESC NULLS LAST, seq DESC
)
SELECT l.execution_id::text AS run_id, l.reason, l.merged_head, l.at,
  (CASE WHEN c.id IS NOT NULL THEN
    CASE WHEN c.payload #>> '{payload,outputsStored}' = 'true'
      THEN coalesce(c.payload #> '{payload,outputProof}', '[]'::jsonb)
      ELSE '[]'::jsonb END
  END)::jsonb AS prior_output_proof
FROM latest l
LEFT JOIN command c ON l.reason = 'output-unverified'
  AND c.id = left(split_part(l.id, ':', 3), -length(l.event_seq::text) - 1)
  AND c.execution_id = l.execution_id AND c.kind = 'teardown'
  AND l.id = 'event:' || c.execution_id || ':' || c.id || '-' || l.event_seq::text;

-- name: SessionTeardownOutputs :many
SELECT DISTINCT a.name, a.size, a.content_hash FROM artifact a
JOIN execution e ON e.id = a.execution_id
WHERE e.session_id = @session_id AND a.tombstoned_at IS NULL AND a.state = 'stored'
  AND EXISTS (
    SELECT 1 FROM artifact_copy c JOIN store g ON g.id = c.store_id
    WHERE c.artifact_id = a.id AND c.state = 'verified' AND g.state IN ('reachable', 'full')
      AND NOT EXISTS (SELECT 1 FROM artifact_copy p WHERE p.store_id = c.store_id AND p.state = 'purge_pending')
  )
ORDER BY a.name, a.size, a.content_hash;

-- name: IdleSessionsToArchive :many
-- Sessions the Idle archive takes (docs/designs/fleet-host-cleanup.md#10-worktree-lifecycle-for-every-run-kind): open,
-- not a pipeline step, no task, not a bot's thread (bots keep their own continuity), no live execution, no pending command, no open question, and no message, turn or
-- execution since @before.
SELECT s.id::text FROM session s
WHERE s.archived_at IS NULL AND s.tombstoned_at IS NULL AND s.pipeline_run_id IS NULL AND s.task_id IS NULL AND s.bot_id IS NULL
  AND (sqlc.narg('session_id')::text IS NULL OR s.id = sqlc.narg('session_id')::text)
  AND s.created_at < @before
  AND NOT EXISTS(SELECT 1 FROM execution e WHERE e.session_id = s.id AND (e.state IN ('preparing', 'running', 'waiting') OR coalesce(e.ended_at, e.updated_at) >= @before))
  AND NOT EXISTS(SELECT 1 FROM message m WHERE m.session_id = s.id AND m.updated_at >= @before)
  AND NOT EXISTS(SELECT 1 FROM command c WHERE c.session_id = s.id AND c.status IN ('pending', 'accepted', 'started'))
  AND NOT EXISTS(SELECT 1 FROM question x WHERE x.session_id = s.id AND x.state = 'open')
ORDER BY s.created_at, s.id;

-- name: HostInventorySet :execrows
-- The host's latest inventory summary (hosts_list disk); the poll's HostObservationPut keeps it.
UPDATE host_observation SET payload = payload || jsonb_build_object('inventory', @inventory::jsonb) WHERE id = @id::text;

-- name: HostInventoryDiagnosticSet :exec
-- A replay, superseded sample or non-Windows host cannot advance the pair.
UPDATE host_observation
SET payload = jsonb_set(payload, '{inventoryDiagnostics}',
  jsonb_build_array(@snapshot::jsonb) ||
    CASE WHEN payload #> '{inventoryDiagnostics,0}' IS NULL THEN '[]'::jsonb
         ELSE jsonb_build_array(payload #> '{inventoryDiagnostics,0}') END)
WHERE id = @id::text AND payload->>'platform' = 'win32'
  AND payload #> '{inventory,at}' = to_jsonb(@inventory_at::bigint)
  AND (payload #> '{inventoryDiagnostics,0,inventoryAt}') IS DISTINCT FROM to_jsonb(@inventory_at::bigint);
