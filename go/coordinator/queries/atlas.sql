-- name: AtlasExecutions :many
-- Atlas reads the retained formation and scoped relationships, never the rest of execution.data.
SELECT e.id, e.kind, e.seq, e.harness, s.id AS session_id, s.code AS session_code, e.project_id,
       coalesce(e.data->>'atlasFormation', '')::text AS atlas_formation,
       coalesce(e.pipeline_id, p.pipeline_id, '')::text AS pipeline_id,
       coalesce(e.step_id, p.step_id, '')::text AS step_id,
       coalesce(x.code, '')::text AS experiment_code,
       coalesce(x.id, '')::text AS experiment_id,
       CASE WHEN e.kind = 'pipeline_run' THEN e.id WHEN p.kind = 'pipeline_run' THEN p.id WHEN g.kind = 'pipeline_run' THEN g.id ELSE '' END::text AS pipeline_run_id,
       CASE WHEN e.kind = 'pipeline_step' THEN e.id WHEN p.kind = 'pipeline_step' THEN p.id ELSE '' END::text AS pipeline_step_id
FROM execution e
LEFT JOIN execution p ON p.id = e.parent_execution_id AND p.project_id IS NOT DISTINCT FROM e.project_id
LEFT JOIN execution g ON g.id = p.parent_execution_id AND g.project_id IS NOT DISTINCT FROM e.project_id
LEFT JOIN experiment x ON x.id = e.experiment_id
LEFT JOIN session s ON s.id = e.session_id
WHERE e.id = ANY(@ids::text[]) AND e.tombstoned_at IS NULL;

-- name: AtlasFreezeFormations :exec
-- Only the coordinator's observation pass supplies these keys. Recheck the
-- project and the first-write condition against the row at the time of writing.
UPDATE execution e SET data = jsonb_set(e.data, '{atlasFormation}', to_jsonb(f.formation))
FROM jsonb_to_recordset(@formations::jsonb) f(id text, project text, formation text)
WHERE e.id = f.id AND coalesce(e.project_id, '') = f.project AND e.tombstoned_at IS NULL
  AND e.kind NOT IN ('pipeline_run', 'pipeline_step') AND NOT (e.data ? 'atlasFormation');

-- name: AtlasTaskCodes :many
SELECT id, code, project_id FROM task WHERE id = ANY(@ids::text[]) AND tombstoned_at IS NULL;

-- name: AtlasExperimentCodes :many
SELECT id, code FROM experiment WHERE id = ANY(@ids::text[]);

-- name: AtlasConversationCodes :many
SELECT id, code FROM session WHERE id = ANY(@ids::text[]) AND tombstoned_at IS NULL;
