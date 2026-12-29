-- Approval cards (approvals.go; docs/designs/fleet-telegram.md, Approvals): agent questions whose data.approval holds
-- the scope of a radical action.

-- name: ApprovalByRequest :one
-- A session's newest card for one requestId of approval_ask; a merge card is the task's, whichever session asked.
SELECT id, state::text AS state, coalesce(answer, '')::text AS answer, coalesce(answered_by, '')::text AS answered_by, (data->'approval')::jsonb AS approval
FROM question WHERE (session_id = @session_id OR task_id = @task_id AND data->'approval'->>'action' = 'merge') AND data->'approval'->>'requestId' = @request_id::text
ORDER BY asked_at DESC LIMIT 1;

-- name: ApprovalOf :one
-- The scope of an approval card and its project (none: the question is no approval card).
SELECT (data->'approval')::jsonb AS approval, coalesce(q.project_id, s.project_id, '')::text AS project_id, q.execution_id, q.session_id
FROM question q LEFT JOIN session s ON s.id = q.session_id WHERE q.id = $1 AND q.data ? 'approval';

-- name: ApprovalOpenForSession :many
-- Open approval cards of a conversation: free-text approval counts only when there is exactly one.
SELECT id FROM question WHERE session_id = $1 AND state = 'open' AND data ? 'approval' ORDER BY asked_at;

-- name: LatestDesignOffer :one
-- The newest sealed revision owns admission even after rework or withdrawal.
SELECT * FROM question WHERE task_id=sqlc.arg(task_id) AND data ? 'designOffer'
ORDER BY (data->'designOffer'->>'revision')::bigint DESC LIMIT 1;

-- name: DesignOfferRequest :one
SELECT * FROM question WHERE task_id=sqlc.arg(task_id) AND execution_id=sqlc.arg(execution_id)
AND data->'designOffer'->>'requestId'=sqlc.arg(request_key)::text ORDER BY (data->'designOffer'->>'revision')::bigint DESC LIMIT 1;

-- name: DesignOfferArtifact :one
-- Share-lock the retained original while sealing or deciding. Legacy IDs are not packet identities.
SELECT * FROM artifact WHERE id=$1 AND tombstoned_at IS NULL AND state='stored' FOR SHARE;

-- name: AssignDesignWriter :exec
-- Build ownership and prior admissions sit outside the selection. The task lock serializes claims.
UPDATE question SET data=jsonb_set(
 CASE WHEN data ? 'designBuildExecution' THEN jsonb_set(data,'{priorDesignBuildExecutions}',
  coalesce(data->'priorDesignBuildExecutions','[]'::jsonb) || jsonb_build_array(data->>'designBuildExecution'))
 ELSE data END,
 '{designBuildExecution}',to_jsonb(sqlc.arg(execution_id)::text))
WHERE id=sqlc.arg(question_id) AND state='answered' AND (data ? 'designOffer' OR data ? 'designUnsealedSelection');

-- name: LatestUnsealedDesignSelection :one
-- The owner's newest recorded choice of an unsealed draft (design_unsealed.go). It is never a sealed offer.
SELECT * FROM question WHERE task_id=sqlc.arg(task_id) AND data ? 'designUnsealedSelection' AND NOT data ? 'designOffer'
ORDER BY (data->'designUnsealedSelection'->>'revision')::bigint DESC LIMIT 1;

-- name: DesignSealedAnsweredFrom :one
-- A sealed offer answered after an unsealed selection, with an option or with rework, outranks it. The selection
-- stores the newest sealed revision of its time, which was unanswered; both writes hold the task lock, so only a
-- later answer reaches that revision or a newer one.
SELECT EXISTS (SELECT 1 FROM question WHERE task_id=sqlc.arg(task_id) AND data ? 'designOffer' AND state='answered'
 AND (data->'designOffer'->>'revision')::bigint >= sqlc.arg(revision)::bigint);

-- name: UnsealedDesignWriters :many
-- Every execution that claimed an unsealed selection of the task: a later claim waits for each to end.
SELECT (data->>'designBuildExecution')::text AS execution_id FROM question
WHERE task_id=sqlc.arg(task_id) AND data ? 'designUnsealedSelection' AND data ? 'designBuildExecution';

-- name: TaskOpenUnsealedDesignOffer :one
SELECT EXISTS (SELECT 1 FROM question WHERE task_id=$1 AND state='open'
 AND data->'productChoice' ? 'unsealedArtifacts');

-- name: DesignImpactQuestions :many
-- A historical selection still counts after a later card is opened, withdrawn or answered with rework.
SELECT id, state FROM question
WHERE task_id=sqlc.arg(task_id) AND (data ? 'designOffer' OR data ? 'designUnsealedSelection' OR data->'productChoice' ? 'unsealedArtifacts')
AND (state='open' OR (state='answered' AND answered_by<>'' AND answer<>'' AND answer<>sqlc.arg(rework)));
