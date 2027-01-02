-- name: ListSpendCached :many
-- A row counts each visible execution once. Project rows use the same non-system
-- ownership as AnalyticsProjectLineage. Use the canonical live pricing query for
-- legacy executions outside execution_spend's coverage.
WITH scoped AS MATERIALIZED (
 SELECT x.row_id, x.leaf_id
 FROM ROWS FROM(unnest(sqlc.arg(row_ids)::text[]), unnest(sqlc.arg(leaf_ids)::text[])) x(row_id, leaf_id)
 UNION
 SELECT e.project_id, e.id FROM execution e
 WHERE e.project_id = ANY(sqlc.arg(project_ids)::text[])
   AND e.system_actor IS NULL AND e.kind NOT IN ('pipeline_run', 'pipeline_step')
),
-- execution_totals is read only where it decides something (a lookup per leaf was a quarter of a large conversation's
-- cost): the few incomplete histories once (execution_totals_incomplete), and a row's presence for a child agent.
sources AS MATERIALIZED (
 SELECT l.row_id, l.leaf_id, s.cost_currency, s.cost_basis, s.cost_value, s.payload,
  coalesce(s.cost_unpriced, 0)::bigint + CASE WHEN e.id IN (SELECT i.execution_id FROM execution_totals i WHERE i.history_incomplete > 0) THEN 1 ELSE 0 END AS unpriced,
  (s.execution_id IS NULL) AS needs_live
 FROM scoped l
 JOIN execution e ON e.id = l.leaf_id
 LEFT JOIN execution_spend s ON s.execution_id = e.id AND s.project_id IS NOT DISTINCT FROM e.project_id
 WHERE e.kind NOT IN ('pipeline_run', 'pipeline_step')
   AND (e.kind <> 'child_agent' OR EXISTS (SELECT 1 FROM execution_totals t WHERE t.execution_id = e.id))
),
figures AS (
 SELECT s.row_id, s.cost_currency AS currency, s.cost_basis AS basis, s.cost_value AS value
 FROM sources s WHERE NOT s.needs_live AND s.payload IS NULL AND s.cost_currency IS NOT NULL AND s.cost_value IS NOT NULL
 UNION ALL
 SELECT s.row_id, f.currency, f.basis, f.value
 FROM sources s CROSS JOIN LATERAL jsonb_to_recordset(s.payload) f(currency text, basis text, value float8)
 WHERE NOT s.needs_live AND f.currency IS NOT NULL AND f.value IS NOT NULL
),
summary AS (
 SELECT row_id, currency, basis, sum(value)::float8 AS value, 0::bigint AS unpriced, ''::text AS live_leaf
 FROM figures GROUP BY row_id, currency, basis
 UNION ALL
 SELECT row_id, NULL, NULL, NULL, sum(unpriced)::bigint, ''
 FROM sources WHERE unpriced > 0 GROUP BY row_id
 UNION ALL
 SELECT row_id, NULL, NULL, NULL, 0::bigint, leaf_id FROM sources WHERE needs_live
)
SELECT row_id::text, coalesce(currency, '')::text AS currency, coalesce(basis, '')::text AS basis,
 coalesce(value, 0)::float8 AS value, unpriced::bigint, live_leaf::text
FROM summary;

-- name: ListSpendWakeGateway :exec
-- Keep the coalesced activity and connection wakes for their other readers.
-- Spend readers match the call and its parent against the lineage of loaded rows.
WITH calls AS MATERIALIZED (
 SELECT e.id, e.project_id, e.session_id, e.directed_by, e.data,
  p.id AS parent_id,
  p.id IS NOT NULL AND p.project_id IS NOT DISTINCT FROM e.project_id
   AND (e.project_id IS NOT NULL OR
    (p.directed_by IS NOT DISTINCT FROM e.directed_by AND p.session_id IS NOT DISTINCT FROM e.session_id
     AND (p.data ? 'directorAccessRevokedAt') = (e.data ? 'directorAccessRevokedAt'))) AS shared_scope
 FROM execution e
 LEFT JOIN execution p ON p.id = e.parent_execution_id
 WHERE e.id = ANY(sqlc.arg(call_ids)::text[]) AND e.system_actor IS NULL
), published AS (
 INSERT INTO change (kind, id, project_id, session_id, op, spend_impact)
 SELECT 'execution', coalesce(c.project_id, c.session_id), c.project_id,
  CASE WHEN c.project_id IS NULL THEN c.session_id END, 'U',
  CASE WHEN NOT bool_or(c.parent_id IS NOT NULL AND NOT c.shared_scope) THEN 'none' END
 FROM calls c
 WHERE c.project_id IS NOT NULL OR c.session_id IS NOT NULL
 GROUP BY c.project_id, CASE WHEN c.project_id IS NULL THEN c.session_id END, coalesce(c.project_id, c.session_id)
 RETURNING id
), spend AS (
 INSERT INTO change (kind, id, project_id, op, holder)
 SELECT DISTINCT 'task-spend', watched.id, c.project_id, 'U',
  CASE WHEN c.project_id IS NULL THEN c.directed_by END
 FROM calls c CROSS JOIN LATERAL (VALUES (c.id), (CASE WHEN c.shared_scope THEN c.parent_id END)) watched(id)
 WHERE watched.id IS NOT NULL
 RETURNING id
), connections AS (
 INSERT INTO change (kind, id, op, holder, spend_impact)
 SELECT DISTINCT 'api-connection', c.id, 'U', c.holder, 'none'
 FROM (
  SELECT e.data->>'connection' AS name FROM execution e WHERE e.id=ANY(sqlc.arg(call_ids)::text[])
  UNION
  SELECT r.connection FROM tool_call_receipt r WHERE r.id=ANY(sqlc.arg(call_ids)::text[])
 ) observed JOIN api_connection c ON c.name=observed.name
 RETURNING id
)
SELECT fleet_enqueue_wake('fleet_change', '') WHERE EXISTS (SELECT 1 FROM published)
 OR EXISTS (SELECT 1 FROM spend) OR EXISTS (SELECT 1 FROM connections);
