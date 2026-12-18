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
