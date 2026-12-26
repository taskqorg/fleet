-- Host polls, their health and receipts (host_poll.go, host_poll_health.go, host_receipts.go): the host's observation, its
-- recorded poll failure and the execution row locks a poll and a receipt take.

-- name: HostPollErrorOf :one
-- The observation's recorded poll failure (JSON null when none); no row when the host was never observed.
SELECT coalesce(payload->'pollError', 'null'::jsonb)::jsonb AS poll_error FROM host_observation WHERE id=$1;

-- name: HostPollErrorSet :exec
UPDATE host_observation SET payload=payload || jsonb_build_object('pollError', @poll_error::jsonb), updated_at=now() WHERE id= @id::text;

-- name: HostPollLockExecution :one
-- The execution row lock a poll shares with stop, taken only when free (a busy row is retried by the next poll).
SELECT EXISTS(SELECT 1 FROM execution WHERE id=$1 FOR UPDATE SKIP LOCKED);

-- name: HostPollClearWaitReason :exec
UPDATE execution SET wait_reason=NULL WHERE id=$1;

-- name: HostPollStartWait :exec
-- The caller holds the same execution lock as stop and hand-out.
UPDATE execution e SET wait_reason=sqlc.narg(reason)::text,
 data=CASE WHEN sqlc.narg(detail)::text IS NULL THEN data - 'waitReason' - 'waitDetail'
      ELSE data || jsonb_build_object('waitReason',sqlc.narg(reason)::text,'waitDetail',sqlc.narg(detail)::text) END
WHERE e.id=sqlc.arg(id)::text AND e.state='preparing'
 AND (e.wait_reason IS DISTINCT FROM sqlc.narg(reason)::text OR e.data->>'waitDetail' IS DISTINCT FROM sqlc.narg(detail)::text)
 AND EXISTS (SELECT 1 FROM command c WHERE c.id=sqlc.arg(command_id)::text AND c.status='pending' AND c.handed_out=false);

-- name: HostReceiptSessions :many
-- The sessions a receipt's execution writes to: its own and the one that created it (host_receipts.go).
SELECT DISTINCT sid::text FROM (
 SELECT session_id AS sid FROM execution WHERE id= @execution_id::text
 UNION SELECT s.created_by_session_id FROM execution e JOIN session s ON s.id=e.session_id WHERE e.id= @execution_id::text
) x WHERE coalesce(sid,'')<>'';

-- name: HostReceiptLockExecution :exec
-- executionStop's row lock: an overlapping started or accepted receipt cannot overwrite a durable stop request.
SELECT 1 FROM execution WHERE id=$1 FOR UPDATE;

-- name: HostReceiptJobCommandLocked :one
-- Fence the scoped job's command against changes that do not take its execution advisory lock.
SELECT * FROM command WHERE id = @id AND execution_id = @execution_id AND host_id = @host_id FOR UPDATE;

-- name: HostPollPending :many
-- A host's pending commands in order (one of them with id), without their payloads: only what the poll's gates read of
-- the command's payload (the record's payload field, held in the payload column with the record's other fields).
SELECT id, kind, execution_id, status::text AS status, handed_out, coalesce(project_id, x.p->>'projectId', '')::text AS project_id,
 coalesce(x.p->'readOnly', 'null'::jsonb)::jsonb AS read_only, coalesce(x.p->'branch', 'null'::jsonb)::jsonb AS branch,
 coalesce(x.p->'projectId', 'null'::jsonb)::jsonb AS payload_project_id, coalesce(x.p->>'workspaceKey', '')::text AS workspace_key,
 coalesce(jsonb_typeof(x.p->'attachments') = 'array' AND jsonb_array_length(x.p->'attachments') > 0, false)::boolean AS has_attachments,
 coalesce(jsonb_typeof(x.p->'reviewBundle') = 'object', false)::boolean AS review_bundle,
 coalesce(x.p->'verifyCheckoutOrigin' = 'true'::jsonb, false)::boolean AS verify_checkout_origin,
 coalesce(x.p->'retentionTeardown' = 'true'::jsonb, false)::boolean AS retention_teardown,
 coalesce(x.p->'dehydrate' = 'true'::jsonb, false)::boolean AS dehydrate,
 coalesce(x.p->'releaseWorkspace' = 'true'::jsonb, false)::boolean AS release_workspace,
 CASE WHEN kind = 'start' AND coalesce(x.p->>'harness', x.p #>> '{agentConfig,harness}') = 'antigravity'
 THEN jsonb_build_object('settings', x.p #> '{agentConfig,settings}',
   'harnessSettings', jsonb_build_object('antigravity', x.p #> '{agentConfig,harnessSettings,antigravity}'))
 ELSE 'null'::jsonb END::jsonb AS antigravity_config,
 CASE WHEN kind IN ('start', 'input') AND coalesce(x.p->>'harness', x.p #>> '{agentConfig,harness}', 'codex') = 'codex'
 THEN jsonb_build_object('tools', x.p #> '{agentConfig,tools}') ELSE 'null'::jsonb END::jsonb AS codex_config
FROM command CROSS JOIN LATERAL (SELECT payload->'payload' AS p) x
WHERE host_id= @host_id::text AND status='pending' AND (sqlc.narg(id)::text IS NULL OR id=sqlc.narg(id)) ORDER BY seq;

-- name: HostPollCommandRevision :one
-- The revision of a stored command: its row version and write time (a write in this transaction changes both).
SELECT (xmin::text || ' ' || updated_at::text)::text AS revision FROM command WHERE id=$1;
