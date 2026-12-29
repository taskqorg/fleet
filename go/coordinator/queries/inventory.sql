-- name: InventorySessions :many
-- The state of each session a host's inventory names (host_inventory.go, docs/designs/fleet-host-cleanup.md#11-inventory-reconcile),
-- in one query over the batch: whether it is known and live, its kind, and what keeps it from being settled.
SELECT d.id::text AS id,
  (s.id IS NOT NULL AND s.tombstoned_at IS NULL)::bool AS known,
  coalesce(s.project_id, '')::text AS project_id,
  (s.archived_at IS NOT NULL)::bool AS archived,
  (s.pipeline_run_id IS NOT NULL)::bool AS pipeline,
  (t.accepted_at IS NOT NULL)::bool AS accepted,
  coalesce(t.state = 'cancelled', false)::bool AS task_cancelled,
  coalesce(t.state = 'failed', false)::bool AS task_failed,
  (s.task_id IS NULL AND parent.task_id IS NULL AND coalesce(NOT starts_with(s.subject, 'task:'), true)
    AND latest_task.task_id IS NULL)::bool AS taskless,
  coalesce(s.payload->>'preset' = 'review' OR s.payload->>'role' = 'reviewer', false)::bool AS review,
  (s.bot_id IS NOT NULL AND (
    EXISTS(SELECT 1 FROM question q WHERE q.id = CASE WHEN starts_with(s.subject, 'question:') THEN substr(s.subject, 10) END AND q.state IN ('answered','withdrawn'))
    OR EXISTS(SELECT 1 FROM problem p WHERE p.id = CASE WHEN starts_with(s.subject, 'problem:') THEN substr(s.subject, 9) END AND p.state = 'closed')
    OR (starts_with(s.subject, 'pr:') AND EXISTS(
      SELECT 1 FROM delivery_snapshot ds
      CROSS JOIN LATERAL jsonb_array_elements(ds.state #> ARRAY['repos', lower(split_part(substr(s.subject, 4), '#', 1)), 'delivered']) pr
      WHERE ds.id = 'last' AND pr->>'number' = split_part(s.subject, '#', 2)
        AND (nullif(pr->>'mergedAt', '') IS NOT NULL OR nullif(pr->>'closedAt', '') IS NOT NULL)
    ))
  ))::bool AS bot_subject_closed,
  coalesce(t.state IN ('completed', 'failed', 'cancelled'), false)::bool AS task_terminal,
  (s.bot_id IS NOT NULL)::bool AS bot,
  coalesce(s.payload->'cleanupMerge', '{}'::jsonb)::jsonb AS merges,
  (EXISTS(SELECT 1 FROM execution e WHERE e.session_id = d.id)
    AND NOT EXISTS(SELECT 1 FROM execution e WHERE e.session_id = d.id AND e.state NOT IN ('succeeded','failed','cancelled')))::bool AS all_terminal,
  coalesce((SELECT bool_or(e.state IN ('preparing', 'running', 'waiting')) FROM execution e WHERE e.session_id = d.id), false)::bool AS live,
  -- Keep this probe correlated so each locked recheck avoids scanning command history.
  EXISTS(SELECT 1 FROM command c WHERE c.session_id = d.id AND c.status IN ('pending', 'accepted', 'started') OFFSET 0)::bool AS busy,
  EXISTS(SELECT 1 FROM question x WHERE x.session_id = d.id AND x.state = 'open')::bool AS asking,
  EXISTS(SELECT 1 FROM artifact a JOIN execution e ON e.id = a.execution_id WHERE e.session_id = d.id AND a.tombstoned_at IS NULL AND a.state = 'pending')::bool AS uploading,
  NOT EXISTS(SELECT 1 FROM artifact a JOIN execution e ON e.id = a.execution_id WHERE e.session_id = d.id AND a.tombstoned_at IS NULL AND
    (a.state <> 'stored' OR NOT EXISTS (
      SELECT 1 FROM artifact_copy c JOIN store g ON g.id = c.store_id
      WHERE c.artifact_id = a.id AND c.state = 'verified' AND g.state IN ('reachable', 'full')
        AND NOT EXISTS (SELECT 1 FROM artifact_copy p WHERE p.store_id = c.store_id AND p.state = 'purge_pending')
    )))::bool AS outputs_stored
FROM unnest(@ids::text[]) AS d(id)
-- Resolve the named records before joining full tables under row-level security. There coalesce() or substr() in a
-- condition keeps it from every index, so a CASE of plain columns or a step of its own (OFFSET 0) chooses the id.
LEFT JOIN LATERAL (
  SELECT id, project_id, task_id, subject, archived_at, created_by_execution_id,
         parent_execution_id, pipeline_run_id, bot_id, tombstoned_at, payload
  FROM session WHERE id = d.id LIMIT 1
) s ON true
LEFT JOIN LATERAL (
  SELECT task_id FROM execution WHERE id = CASE WHEN s.created_by_execution_id IS NOT NULL THEN s.created_by_execution_id ELSE s.parent_execution_id END
    AND (s.payload->>'preset' = 'review' OR s.payload->>'role' = 'reviewer')
  LIMIT 1
) parent ON true
LEFT JOIN LATERAL (
  -- Read the named session's runs before applying the enum filter. Under RLS,
  -- applying it in the lookup can scan the runner history index for each ID.
  SELECT e.task_id FROM (
    SELECT task_id, kind, seq FROM execution WHERE session_id = d.id AND task_id IS NOT NULL
    OFFSET 0
  ) e
  WHERE e.kind = 'agent_run'
  ORDER BY e.seq DESC LIMIT 1
) latest_task ON s.task_id IS NULL AND coalesce(NOT starts_with(s.subject, 'task:'), true)
CROSS JOIN LATERAL (
  SELECT coalesce(s.task_id, CASE WHEN starts_with(s.subject, 'task:') THEN substr(s.subject, 6) END,
    latest_task.task_id, parent.task_id)::text AS id OFFSET 0
) named_task
LEFT JOIN LATERAL (SELECT id, accepted_at, state FROM task WHERE id = named_task.id LIMIT 1) t ON true
ORDER BY d.id COLLATE "C";

-- name: InventoryDiskRuns :many
-- Only the reporting host's live workspaces and the runs whose temporary files it measured.
WITH runs AS (
  SELECT e.id, e.session_id, e.project_id, e.state, e.kind FROM execution e
  WHERE e.host_id = @host::text AND e.session_id = ANY(@sessions::text[])
    AND e.kind IN ('agent_run', 'host_job') AND e.state IN ('preparing', 'running', 'waiting')
  UNION
  SELECT e.id, e.session_id, e.project_id, e.state, e.kind FROM execution e
  WHERE e.host_id = @host::text AND e.id = ANY(@temp_runs::text[])
)
SELECT r.id, coalesce(r.session_id, '')::text AS session_id, coalesce(r.project_id, '')::text AS project_id,
       coalesce(w.workspace_key, '')::text AS workspace_key,
       (r.state IN ('preparing', 'running', 'waiting'))::bool AS live,
       (r.kind IN ('agent_run', 'host_job') AND r.state IN ('preparing', 'running', 'waiting'))::bool AS leases_workspace
FROM runs r LEFT JOIN execution_workspace w ON w.execution_id = r.id;

-- name: InventoryDiskVisibleProjects :many
-- Read only the live definition IDs from this census, under the caller's project RLS.
SELECT id FROM definition
WHERE kind = 'project' AND head > 0 AND retired_at IS NULL AND deleted_at IS NULL
  AND id = ANY(@projects::text[]);

-- name: KeptTeardownWorkspaces :many
-- A keep is scoped to the last execution of each workspace. Recover the
-- effective proof from the command that produced the latest refusal.
WITH latest AS (
  SELECT DISTINCT ON (execution_id) execution_id, id, event_seq, at,
    coalesce(payload->'data'->>'reason', '')::text AS reason,
    coalesce(payload->'data'->>'mergedHead', '')::text AS merged_head,
    coalesce(payload->'data'->>'evidence', '')::text AS evidence,
    (payload #>> '{data,removed}' IS NOT DISTINCT FROM 'true')::boolean AS removed
  FROM event
  WHERE execution_id = ANY(@ids::text[]) AND type = 'teardown'
  ORDER BY execution_id, at DESC NULLS LAST, seq DESC
)
SELECT l.execution_id::text AS run_id, l.reason, l.merged_head, l.at, l.removed,
  (CASE WHEN c.id IS NOT NULL THEN
    CASE WHEN c.payload #>> '{payload,outputsStored}' = 'true'
      THEN coalesce(c.payload #> '{payload,outputProof}', '[]'::jsonb)
      ELSE '[]'::jsonb END
  END)::jsonb AS prior_output_proof,
  l.evidence
FROM latest l
LEFT JOIN command c ON l.reason = 'output-unverified'
  AND c.id = left(split_part(l.id, ':', 3), -length(l.event_seq::text) - 1)
  AND c.execution_id = l.execution_id AND c.kind = 'teardown'
  AND l.id = 'event:' || c.execution_id || ':' || c.id || '-' || l.event_seq::text;

-- name: SessionTeardownOutputs :many
-- The session's runs are read first, so artifacts are read by their ids. Joined to execution, the planner could start
-- from every verified copy of the store (with one store it expects the purge_pending anti join to leave one row), and a
-- session with many runs took over a second.
SELECT DISTINCT a.name, a.size, a.content_hash FROM artifact a
WHERE a.execution_id = ANY (ARRAY(SELECT e.id FROM execution e WHERE e.session_id = @session_id))
  AND a.tombstoned_at IS NULL AND a.state = 'stored'
  AND EXISTS (
    SELECT 1 FROM artifact_copy c JOIN store g ON g.id = c.store_id
    WHERE c.artifact_id = a.id AND c.state = 'verified' AND g.state IN ('reachable', 'full')
      AND NOT EXISTS (SELECT 1 FROM artifact_copy p WHERE p.store_id = c.store_id AND p.state = 'purge_pending')
  )
ORDER BY a.name, a.size, a.content_hash;

-- name: HostInventorySet :execrows
-- The host's latest inventory summary (hosts_list disk); the poll's HostObservationPut keeps it.
UPDATE host_observation SET payload = payload || jsonb_build_object('inventory', @inventory::jsonb) WHERE id = @id::text;

-- name: InventoryReleaseRetrySessions :many
-- Branch or directory removal can fail after the worktree disappears from inventory.
SELECT DISTINCT c.session_id::text AS id FROM command c
JOIN LATERAL (
  SELECT e.payload #>> '{data,reason}' AS reason FROM event e
  WHERE e.execution_id = c.execution_id AND e.type = 'teardown'
  ORDER BY e.at DESC NULLS LAST, e.seq DESC LIMIT 1
) ev ON true
WHERE c.host_id = @host_id AND c.kind = 'teardown' AND c.status = 'failed'
 AND c.session_id IS NOT NULL AND c.payload #>> '{payload,releaseWorkspace}' = 'true'
 AND ev.reason IN ('branch-release-failed','workspace-release-unverified')
 AND NOT EXISTS (SELECT 1 FROM command later
   WHERE later.execution_id = c.execution_id AND later.kind = 'teardown' AND later.seq > c.seq);

-- name: InventoryKeptTranscripts :many
-- Of the ids a host asks about before it deletes old transcripts (executor/transcripts.go), those that stay: a
-- conversation that is not archived, or a bot's, with its own id (it names the session folder), the native ids it holds
-- now (a fork not yet run included) and those its runs recorded.
SELECT r.id::text AS id
FROM (SELECT DISTINCT unnest(@ids::text[]) AS id) r
-- Keep these probes correlated to the request instead of joining all retained references.
WHERE EXISTS (
  SELECT 1 FROM session s
  WHERE s.id = r.id AND (s.archived_at IS NULL OR s.bot_id IS NOT NULL)
  OFFSET 0
) OR EXISTS (
  SELECT 1 FROM inventory_transcript_ref ref
  WHERE ref.native_id = r.id AND (
    EXISTS (
      SELECT 1 FROM session s
      WHERE s.id = ref.session_id AND (s.archived_at IS NULL OR s.bot_id IS NOT NULL)
      OFFSET 0
    ) OR EXISTS (
      SELECT 1 FROM execution e WHERE e.id = ref.execution_id AND EXISTS (
        SELECT 1 FROM session s
        WHERE s.id = e.session_id AND (s.archived_at IS NULL OR s.bot_id IS NOT NULL)
        OFFSET 0
      )
      OFFSET 0
    )
  )
  OFFSET 0
);

-- name: InventoryExpiredWorktreeSnapshots :many
SELECT DISTINCT s.id::text
FROM session s
JOIN execution e ON e.session_id=s.id AND e.host_id=sqlc.arg(host_id)::text
JOIN task t ON t.id=coalesce(s.task_id, e.task_id,
  CASE WHEN starts_with(s.subject,'task:') THEN substr(s.subject,6) END)
WHERE s.id=ANY(sqlc.arg(sessions)::text[]) AND s.project_id=t.project_id AND s.project_id=e.project_id
  AND t.state IN ('completed','failed','cancelled') AND t.state_at<=now()-interval '60 days'
  AND NOT EXISTS (SELECT 1 FROM execution x WHERE x.session_id=(SELECT s.id) AND x.state IN ('preparing','running','waiting'))
  AND NOT EXISTS (SELECT 1 FROM command c WHERE c.session_id=(SELECT s.id) AND c.status IN ('pending','accepted','started','unknown'));
