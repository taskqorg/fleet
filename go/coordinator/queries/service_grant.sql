-- name: ServiceGrantGet :one
SELECT * FROM service_grant WHERE name=$1 AND project_id=$2;

-- name: ServiceGrantLock :one
SELECT * FROM service_grant WHERE name=$1 FOR UPDATE;

-- name: ServiceGrantDue :many
SELECT name, attempts, check_sequence, next_attempt_at FROM service_grant
WHERE approved_at IS NOT NULL AND cleaned_at IS NULL AND next_attempt_at<=sqlc.arg(due)::timestamptz
  AND (token_id IS NOT NULL OR project_ids IS NOT NULL)
ORDER BY next_attempt_at LIMIT sqlc.arg(lim)::int;

-- name: ServiceGrantAsk :execrows
INSERT INTO service_grant(name, project_id, request_id, question_id, asked_by)
VALUES($1,$2,$3,$4,$5) ON CONFLICT(name) DO NOTHING;

-- name: ServiceGrantDecide :exec
UPDATE service_grant SET approved_at=CASE WHEN sqlc.arg(approved)::boolean THEN now() END,
 declined_at=CASE WHEN NOT sqlc.arg(approved)::boolean THEN now() END
WHERE question_id=$1 AND approved_at IS NULL AND declined_at IS NULL;

-- name: ServiceGrantBootstrap :exec
INSERT INTO service_grant(name, project_id, request_id, asked_by, approved_at)
VALUES($1,$2,$3,$4,now()) ON CONFLICT(name) DO NOTHING;

-- name: ServiceGrantEnroll :exec
UPDATE service_grant SET account_id=$2, application_id=$3, token_id=$4, policy_id=$5, enrollment_reference=$6 WHERE name=$1;

-- name: ServiceGrantPause :exec
UPDATE service_grant SET paused=$2 WHERE name=$1;

-- name: ServiceGrantBeginCheck :exec
UPDATE service_grant SET check_sequence=check_sequence+1, check_started_at=$2 WHERE name=$1;

-- name: ServiceGrantObserve :exec
UPDATE service_grant SET checked_at=$2, provider_check=$3, binding_check=$4,
 client_id=coalesce(client_id, sqlc.narg(client_id)::text),
 expires_at=coalesce(sqlc.narg(expires_at)::timestamptz,expires_at),
 provider_last_seen_at=greatest(sqlc.narg(provider_last_seen_at)::timestamptz,provider_last_seen_at),
 adopted_at=CASE WHEN sqlc.arg(adopted)::boolean THEN coalesce(adopted_at,$2) ELSE adopted_at END
WHERE name=$1;

-- name: ServiceGrantFinishCheck :exec
UPDATE service_grant SET check_started_at=NULL WHERE name=$1;

-- name: ServiceGrantRequestRenewal :exec
INSERT INTO service_grant_renewal(grant_name,request_id,requested_by)
VALUES($1,$2,$3);

-- name: ServiceGrantGetRenewal :one
SELECT * FROM service_grant_renewal WHERE grant_name=$1 AND request_id=$2;

-- name: ServiceGrantLatestRenewal :one
SELECT r.* FROM service_grant_renewal r JOIN service_grant g ON g.name=r.grant_name
WHERE r.grant_name=$1 AND r.requested_at >= g.approved_at ORDER BY r.requested_at DESC LIMIT 1;

-- name: ServiceGrantActiveRenewal :one
SELECT * FROM service_grant_renewal WHERE grant_name=$1 AND completed_at IS NULL;

-- name: ServiceGrantDispatchRenewal :exec
UPDATE service_grant_renewal SET baseline_expires_at=$3,baseline_secret_version=$4,dispatched_at=$5
WHERE grant_name=$1 AND request_id=$2 AND completed_at IS NULL AND dispatched_at IS NULL;

-- name: ServiceGrantAckRenewal :exec
UPDATE service_grant_renewal SET acknowledged_expiry=$3,detail=$4
WHERE grant_name=$1 AND request_id=$2 AND completed_at IS NULL;

-- name: ServiceGrantFinishRenewal :exec
UPDATE service_grant_renewal SET completed_at=now(),result=$3,detail=$4,verified_expiry=$5
WHERE grant_name=$1 AND request_id=$2 AND completed_at IS NULL;


-- name: ServiceGrantManagedAsk :execrows
INSERT INTO service_grant(name, project_id, request_id, question_id, asked_by, role, project_ids, all_projects)
VALUES($1,$2,$3,$4,$5,$6,$7,$8)
ON CONFLICT(name) DO UPDATE SET project_id=EXCLUDED.project_id, request_id=EXCLUDED.request_id,
 question_id=EXCLUDED.question_id, asked_by=EXCLUDED.asked_by, role=EXCLUDED.role,
 project_ids=EXCLUDED.project_ids, all_projects=EXCLUDED.all_projects, approved_at=NULL, declined_at=NULL,
 account_id=NULL, application_id=NULL, token_id=NULL, policy_id=NULL, client_id=NULL,
 credentials_taken_at=NULL, revoked_at=NULL, cleaned_at=NULL, expires_at=NULL, provider_last_seen_at=NULL,
 adopted_at=NULL, paused=false, checked_at=NULL, check_started_at=NULL, provider_check=NULL, binding_check=NULL,
 provision_error=NULL, enrollment_reference=NULL, token_create_dispatched_at=NULL,
 policy_create_dispatched_at=NULL, credentials_removed_at=NULL
WHERE service_grant.project_ids IS NOT NULL AND (service_grant.cleaned_at IS NOT NULL OR service_grant.declined_at IS NOT NULL);

-- name: ServiceGrantDecision :one
SELECT name FROM service_grant WHERE question_id=$1 AND project_ids IS NOT NULL;

-- name: ServiceGrantList :many
SELECT * FROM service_grant ORDER BY name;

-- name: ServiceGrantProvisioned :exec
UPDATE service_grant SET account_id=$2, application_id=$3, token_id=$4, policy_id=$5, client_id=$6,
  provision_error=$7 WHERE name=$1;

-- name: ServiceGrantTaken :exec
UPDATE service_grant SET credentials_taken_at=now() WHERE name=$1;

-- name: ServiceGrantRevoke :exec
UPDATE service_grant SET revoked_at=now(), paused=true WHERE name=$1;

-- name: ServiceGrantCleaned :exec
UPDATE service_grant SET cleaned_at=now(), provision_error=NULL WHERE name=$1;

-- name: ServiceGrantManagedPerson :one
SELECT * FROM service_grant WHERE name=$1 AND project_ids IS NOT NULL;

-- name: ServiceGrantManagedClient :one
SELECT name FROM service_grant WHERE client_id=$1 AND project_ids IS NOT NULL;

-- name: ServiceGrantManagedNames :many
SELECT name FROM service_grant WHERE project_ids IS NOT NULL AND adopted_at IS NOT NULL AND revoked_at IS NULL;

-- name: ServiceGrantProjectIDs :many
SELECT id FROM definition WHERE kind='project' AND head > 0 AND retired_at IS NULL ORDER BY id;

-- name: ServiceGrantChange :exec
WITH c AS (INSERT INTO change(kind,id,op,project_id) SELECT 'access-grant','machine:'||name,'U',project_id FROM service_grant WHERE name=sqlc.arg(id))
SELECT fleet_enqueue_wake('fleet_change','');

-- name: ServiceGrantDropPerson :exec
DELETE FROM person WHERE email=$1 AND NOT owner;

-- name: ServiceGrantRevokeRunTokens :exec
UPDATE run_token SET revoked_at=coalesce(revoked_at,now()), director_access_revoked_at=now(), updated_at=now()
WHERE directed_by=$1 AND director_access_revoked_at IS NULL;

-- name: ServiceGrantPMConversation :one
SELECT id FROM session WHERE project_id=$1 AND task_id IS NULL AND archived_at IS NULL AND tombstoned_at IS NULL
  AND (payload->>'role'='pm' OR payload->'agentConfig'->>'id'=sqlc.arg(profile)::text)
ORDER BY created_at DESC LIMIT 1;


-- name: ServiceGrantDispatchCreate :exec
UPDATE service_grant SET token_create_dispatched_at=CASE WHEN sqlc.arg(kind)::text='token' THEN now() ELSE token_create_dispatched_at END,
 policy_create_dispatched_at=CASE WHEN sqlc.arg(kind)::text='policy' THEN now() ELSE policy_create_dispatched_at END,
 enrollment_reference=coalesce(sqlc.narg(reference)::text,enrollment_reference)
WHERE name=sqlc.arg(name);

-- name: ServiceGrantCreateRefused :exec
UPDATE service_grant SET token_create_dispatched_at=CASE WHEN sqlc.arg(kind)::text='token' THEN NULL ELSE token_create_dispatched_at END,
 policy_create_dispatched_at=CASE WHEN sqlc.arg(kind)::text='policy' THEN NULL ELSE policy_create_dispatched_at END,
 enrollment_reference=CASE WHEN sqlc.arg(kind)::text='policy' THEN NULL ELSE enrollment_reference END
WHERE name=sqlc.arg(name);

-- name: ServiceGrantCredentialsRemoved :exec
UPDATE service_grant SET credentials_removed_at=now(), provision_error=NULL WHERE name=$1;
