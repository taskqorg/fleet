-- name: HeavyCommandGroupLock :one
SELECT state FROM heavy_command_group WHERE id=$1 FOR UPDATE;

-- name: HeavyCommandGroupRead :one
SELECT state FROM heavy_command_group WHERE id=$1;

-- name: HeavyCommandGroupCreate :execrows
INSERT INTO heavy_command_group(id) VALUES($1) ON CONFLICT DO NOTHING;

-- name: HeavyCommandMemberAdd :execrows
INSERT INTO heavy_command_member(host_id,group_id) VALUES($1,$2) ON CONFLICT DO NOTHING;

-- name: HeavyCommandGroupForHost :one
SELECT group_id FROM heavy_command_member WHERE host_id=$1;

-- name: HeavyCommandMembers :many
SELECT host_id FROM heavy_command_member WHERE group_id=$1 ORDER BY host_id;

-- name: HeavyCommandOperatorHosts :many
SELECT h.host_id, h.state, o.last_seen_at,
 coalesce(h.payload->>'registration','')::text AS registration,
 coalesce(o.payload->>'registration','unobserved')::text AS observed_registration,
 coalesce(o.payload->>'platform','')::text AS platform,
 coalesce(o.payload->>'version','')::text AS version
FROM host h LEFT JOIN host_observation o ON o.id=h.host_id AND o.tombstoned_at IS NULL
WHERE h.host_id=ANY(sqlc.arg(hosts)::text[]) ORDER BY h.host_id;

-- name: HeavyCommandLockHostObservations :many
SELECT id FROM host_observation WHERE id=ANY(sqlc.arg(hosts)::text[])
ORDER BY id FOR SHARE;

-- name: HeavyCommandOperatorReceipt :one
SELECT value FROM audit_log WHERE target=sqlc.arg(target) AND field='heavy-command-group'
 AND value->'mutation'->>'requestId'=sqlc.arg(request_id)::text ORDER BY seq DESC LIMIT 1;

-- name: HeavyCommandExecuting :many
SELECT id, coalesce(host_id,'')::text AS host_id FROM execution
WHERE id=ANY(sqlc.arg(ids)::text[]) AND state='running' AND tombstoned_at IS NULL
 AND data->>'stopRequested' IS DISTINCT FROM 'true';

-- name: HeavyCommandGroupUpdate :exec
UPDATE heavy_command_group SET state=$2 WHERE id=$1;

-- name: HeavyCommandGroupEventAdd :exec
INSERT INTO heavy_command_group_event(group_id,entry) VALUES($1,$2);

-- name: HeavyCommandWaitPut :execrows
INSERT INTO heavy_command_wait(group_id,request_id,generation,execution_id,host_id,project_id)
SELECT sqlc.arg(group_id),sqlc.arg(request_id),sqlc.arg(generation),e.id,e.host_id,e.project_id
FROM execution e
WHERE e.id=sqlc.arg(execution_id) AND e.host_id=sqlc.arg(host_id)
 AND e.state='running' AND e.tombstoned_at IS NULL
ON CONFLICT (group_id,request_id,generation) DO UPDATE SET host_id=excluded.host_id,resumed_at=NULL
WHERE heavy_command_wait.execution_id=excluded.execution_id;

-- name: HeavyCommandWaitResume :exec
UPDATE heavy_command_wait SET resumed_at=now()
WHERE group_id=$1 AND request_id=$2 AND generation=$3 AND resumed_at IS NULL;

-- name: HeavyCommandQueuesForHosts :many
SELECT array_agg(m.host_id ORDER BY m.host_id)::text[] AS host_ids, g.state
FROM heavy_command_member m JOIN heavy_command_group g ON g.id=m.group_id
WHERE m.host_id=ANY($1::text[])
GROUP BY g.id;
