-- Catalogue evidence (catalogue_evidence.go): the experiments that may assess a method.

-- name: CatalogueExperiments :many
-- A project's launched experiments, newest first.
SELECT id, code, state, stop_reason, created_at, pipeline_id, primary_evaluator, examples, variants, repeats FROM experiment
 WHERE project_id=$1 AND state <> 'draft' ORDER BY created_at DESC, id DESC;

-- name: CatalogueSourceExperiment :many
SELECT id, code, state, stop_reason, created_at, pipeline_id, primary_evaluator, examples, variants, repeats FROM experiment
 WHERE id=$1 AND project_id=$2;

-- name: CatalogueMethodRuns :many
-- The ended runs of these methods in a project outside the Lab, newest first, the last 50 of each (catalogue_card.go).
-- A run started by its pipeline names no method; it counts for the one method that uses that pipeline (sole).
SELECT r.method::text AS method, r.id::text AS id, r.state::text AS state, r.revision::bigint AS revision,
 r.started_at::pg_catalog.timestamptz AS started_at, r.wall_ms::bigint AS wall_ms, r.problem::text AS problem
FROM (
 SELECT c.method, e.id, e.state, coalesce(e.pipeline_revision, 0) AS revision, e.started_at,
  extract(epoch FROM e.ended_at - e.started_at) * 1000 AS wall_ms, coalesce(e.problem, '') AS problem,
  row_number() OVER (PARTITION BY c.method ORDER BY e.started_at DESC, e.seq DESC) AS n
 FROM execution e CROSS JOIN LATERAL (SELECT coalesce(e.config_ref->>'method', @sole::jsonb->>e.pipeline_id) AS method) c
 WHERE e.kind = 'pipeline_run' AND e.project_id = @project_id::text AND e.experiment_id IS NULL
  AND e.started_at IS NOT NULL AND e.ended_at IS NOT NULL AND c.method = ANY(@methods::text[])
) r
WHERE r.n <= 50
ORDER BY r.method, r.n;

-- name: CatalogueWeekMoves :many
-- How many percent the weekly limit of the account rose from the first to the last reading in each of these runs.
SELECT v.execution_id::text AS execution_id,
 greatest((array_agg((r.value->>'pct')::float8 ORDER BY v.seq DESC))[1] - (array_agg((r.value->>'pct')::float8 ORDER BY v.seq))[1], 0)::float8 AS pct
FROM event v CROSS JOIN LATERAL jsonb_array_elements(coalesce(v.payload #> '{data,readings}', '[]'::jsonb)) r(value)
WHERE v.execution_id = ANY(@execution_ids::text[]) AND v.type = 'limit_reading' AND NOT v.delta
 AND r.value->>'period' = 'weekly' AND jsonb_typeof(r.value->'pct') = 'number'
GROUP BY v.execution_id;
