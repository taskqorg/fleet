-- name: BalanceQueuedIDs :many
-- The same queue as dispatch, narrowed to the requested project under the caller's RLS scope.
SELECT id FROM execution
WHERE host_id IS NULL AND state = 'preparing' AND kind = 'agent_run'
 AND (sqlc.narg(project_id)::text IS NULL OR project_id = sqlc.narg(project_id))
ORDER BY seq;

-- name: BalanceSettingChanges :many
-- Retain per-field provenance for the balance settings on the visible rows.
SELECT DISTINCT ON (target, field) target, field, value, coalesce(on_behalf_of, actor)::text AS set_by, at,
 coalesce(payload->>'reason', '')::text AS reason
FROM audit_log
WHERE target = ANY(@targets::text[]) AND field IN ('intake', 'maxConcurrent')
ORDER BY target, field, seq DESC;

-- name: BalanceRecentPicks :many
-- Use the existing recent route-decision display window of 50 records. Joining the execution also applies its live policy.
SELECT d.execution_id, d.at, d.winner, d.candidates, (e.data->'dispatch')::jsonb AS dispatch
FROM route_decision d
JOIN execution e ON e.id = d.execution_id
WHERE d.winner IS NOT NULL AND d.winner->>'host' = ANY(@host_ids::text[])
 AND (d.winner #>> '{subscription,id}' IS NULL OR d.winner #>> '{subscription,id}' = ANY(@subscription_ids::text[]))
 AND (sqlc.narg(project_id)::text IS NULL OR d.project_id = sqlc.narg(project_id))
ORDER BY d.at DESC, d.id DESC LIMIT 50;
