-- name: RequiredReservationIntentPut :execrows
INSERT INTO required_reservation_intent(artifact_id,execution_id,project_id,identity)
VALUES (sqlc.arg(artifact_id),sqlc.arg(execution_id),sqlc.arg(project_id),sqlc.arg(identity)) ON CONFLICT DO NOTHING;

-- name: RequiredReservationIntentSame :one
SELECT execution_id=sqlc.arg(execution_id) AND project_id=sqlc.arg(project_id) AND identity=sqlc.arg(identity)::jsonb
FROM required_reservation_intent WHERE artifact_id=sqlc.arg(artifact_id);

-- name: RequiredReservationIntentConfirm :execrows
-- A receipt is confirmed only by the matching stored original and a verified copy.
UPDATE required_reservation_intent i SET state='confirmed', initiating=false, initiation_started_at=NULL
FROM artifact a
WHERE i.artifact_id=sqlc.arg(artifact_id) AND i.state='pending' AND (NOT i.initiating OR sqlc.arg(own_claim)::boolean) AND a.id=i.artifact_id
  AND a.execution_id=i.execution_id AND a.project_id=i.project_id
  AND a.state='stored' AND i.identity->'required'=to_jsonb(a.required)
  AND i.identity->>'name'=a.name AND i.identity->>'hash'=a.content_hash
  AND i.identity->'size'=to_jsonb(a.size) AND i.identity->>'mediaType'=a.media_type
  AND i.identity->>'scope'=a.scope AND i.identity->>'role'=a.role
  AND coalesce(i.identity->>'derivedFrom','')=coalesce(a.derived_from_artifact_id,'')
  AND coalesce(i.identity->>'previousArtifactId','')=coalesce(a.previous_artifact_id,'')
  AND EXISTS (SELECT 1 FROM artifact_copy c WHERE c.artifact_id=a.id AND c.state='verified');

-- name: RequiredReservationIntentClaim :execrows
UPDATE required_reservation_intent SET initiating=true, initiation_started_at=now()
WHERE artifact_id=sqlc.arg(artifact_id) AND state='pending' AND NOT initiating;

-- name: RequiredReservationIntentRelease :execrows
UPDATE required_reservation_intent SET initiating=false, initiation_started_at=NULL
WHERE artifact_id=sqlc.arg(artifact_id) AND state='pending' AND initiating;

-- name: RequiredReservationIntentPromote :exec
UPDATE required_reservation_intent SET identity=jsonb_set(identity,'{required}','true'::jsonb)
WHERE execution_id=sqlc.arg(execution_id) AND identity->>'name'=sqlc.arg(name)::text AND identity->>'role'<>'blocked-diagnostic';

-- name: ReservationExecutionTask :one
SELECT task_id FROM execution WHERE id=$1;

-- name: ReservationExecutionTaskLock :one
SELECT task_id FROM execution WHERE id=$1 FOR UPDATE;

-- name: ReservationTaskAccepted :one
SELECT (accepted_at IS NOT NULL)::boolean AS accepted FROM task WHERE id=$1;

-- name: ReservationClaimStatusLock :one
SELECT project_id,execution_id,(initiating AND coalesce(initiation_started_at,created_at) <= now()-interval '30 minutes')::boolean AS overdue FROM required_reservation_intent WHERE artifact_id=$1 FOR UPDATE;

-- name: ReservationPendingTask :one
SELECT EXISTS(SELECT 1 FROM required_reservation_intent i JOIN execution e ON e.id=i.execution_id WHERE e.task_id=sqlc.arg(task_id) AND e.id=sqlc.arg(execution_id)::text AND i.identity->>'required'='true' AND (i.state<>'confirmed' OR i.initiating)) AS pending;

-- name: ReservationStallEnd :one
SELECT coalesce(initiation_started_at,created_at)::timestamptz AS started_at,artifact_id FROM required_reservation_intent WHERE state='pending' AND initiating AND coalesce(initiation_started_at,created_at)<=now()-interval '30 minutes' ORDER BY coalesce(initiation_started_at,created_at) DESC,artifact_id DESC LIMIT 1;

-- name: ReservationStallPage :many
SELECT i.artifact_id,coalesce(i.initiation_started_at,i.created_at)::timestamptz AS started_at FROM required_reservation_intent i
WHERE i.state='pending' AND i.initiating AND coalesce(i.initiation_started_at,i.created_at)<=now()-interval '30 minutes'
AND (coalesce(i.initiation_started_at,i.created_at),i.artifact_id)>(sqlc.arg(start_at)::timestamptz,sqlc.arg(start_id)::text)
AND (coalesce(i.initiation_started_at,i.created_at),i.artifact_id)<=(sqlc.arg(end_at)::timestamptz,sqlc.arg(end_id)::text)
AND NOT EXISTS (SELECT 1 FROM problem p WHERE p.cause='problem:artifact-reservation:'||i.artifact_id AND p.tombstoned_at IS NULL AND (p.state='open' OR p.opened_at>=coalesce(i.initiation_started_at,i.created_at)))
ORDER BY coalesce(i.initiation_started_at,i.created_at),i.artifact_id LIMIT 64;

-- name: ReservationStallLock :one
SELECT i.project_id,i.execution_id FROM required_reservation_intent i WHERE i.artifact_id=$1 AND i.state='pending' AND i.initiating AND coalesce(i.initiation_started_at,i.created_at)<=now()-interval '30 minutes' FOR UPDATE;

-- name: ReservationStallProblemExists :one
SELECT EXISTS(SELECT 1 FROM problem p JOIN required_reservation_intent i ON i.artifact_id=$1 WHERE p.cause='problem:artifact-reservation:'||i.artifact_id AND p.tombstoned_at IS NULL AND (p.state='open' OR p.opened_at>=coalesce(i.initiation_started_at,i.created_at))) AS present;
