-- name: ReviewResultAdd :execrows
INSERT INTO review_result_work(execution_id,status)
SELECT e.id, sqlc.arg(status)
FROM execution e JOIN session s ON s.id=e.session_id
WHERE e.id=sqlc.arg(execution_id)
  AND (s.created_by_session_id IS NOT NULL OR s.task_id IS NOT NULL OR e.task_id IS NOT NULL OR s.subject LIKE 'task:%' OR s.pipeline_run_id IS NOT NULL)
  AND NOT (e.data ? 'resumeReplacedBy')
  AND s.payload->'branch'='false'::jsonb
  AND (s.payload->>'preset'='review' OR s.payload->>'role'='reviewer' OR s.payload->>'reviewChoice'<>'')
ON CONFLICT (execution_id) DO UPDATE SET status=EXCLUDED.status
WHERE review_result_work.delivered_at IS NULL AND review_result_work.status IS DISTINCT FROM EXCLUDED.status;

-- name: ReviewResultsDue :many
SELECT w.execution_id, w.attempts FROM review_result_work w
JOIN execution e ON e.id = w.execution_id
WHERE w.delivered_at IS NULL
  AND (w.next_attempt_at <= sqlc.arg(due_at) OR (w.attempts=0 AND EXISTS (
    SELECT 1 FROM artifact a WHERE a.id=w.artifact_id AND a.state='stored' AND a.tombstoned_at IS NULL)))
  AND NOT (e.state='waiting' AND e.data ? 'receiptRestoredAt')
ORDER BY w.next_attempt_at, w.execution_id LIMIT sqlc.arg(batch_size);

-- name: ReviewResultGet :one
SELECT w.*, EXISTS (SELECT 1 FROM artifact a WHERE a.id=w.artifact_id AND a.state='stored'
  AND a.tombstoned_at IS NULL) AS artifact_stored
FROM review_result_work w WHERE w.execution_id=$1;

-- name: ReviewUnstoredReport :one
SELECT a.id, e.ended_at
FROM review_result_work w
JOIN execution e ON e.id=w.execution_id
JOIN artifact a ON a.execution_id=e.id
WHERE w.execution_id=$1 AND e.state IN ('succeeded','failed','cancelled') AND e.ended_at IS NOT NULL
  AND a.project_id IS NOT DISTINCT FROM e.project_id
  AND a.role='original'
  AND (
    (a.id=w.artifact_id AND (a.state <> 'stored' OR a.tombstoned_at IS NOT NULL))
    OR (a.state IN ('pending','failed') AND a.tombstoned_at IS NULL
      AND split_part(a.media_type,';',1) IN ('text/markdown','text/plain')
      AND (a.name IN ('review.md','review-reply.md','review-report.md','code-review.md')
        OR a.name LIKE '%-code-review.md' OR a.name LIKE '%-review-report.md'
        OR a.name LIKE 'code-review-%.md'))
  )
ORDER BY (a.id IS NOT DISTINCT FROM w.artifact_id) DESC, a.seq DESC
LIMIT 1;

-- name: ReviewResultReleaseReport :exec
UPDATE review_result_work SET artifact_id=NULL
WHERE execution_id=sqlc.arg(execution_id) AND artifact_id=sqlc.arg(artifact_id);

-- name: ReviewResultReserveArtifact :one
UPDATE review_result_work SET artifact_id=COALESCE(artifact_id,sqlc.arg(artifact_id))
WHERE execution_id=sqlc.arg(execution_id)
RETURNING artifact_id;

-- name: ReviewResultDelivered :exec
UPDATE review_result_work SET delivered_at=now() WHERE execution_id=$1;

-- name: ReviewFinalReply :one
-- Prefer a native final reply. For harnesses without a final marker, use the last complete
-- assistant message of a successful turn and leave partial progress out of failed results.
WITH messages AS (
  SELECT event_seq, seq,
    CASE WHEN type='result' AND payload #>> '{data,fleetNormalized,completed}'='true'
           AND jsonb_typeof(payload #> '{data,result}')='string'
         THEN NULLIF(payload #>> '{data,result}', '') END AS native_reply,
    CASE WHEN payload #>> '{data,item,phase}'='final_answer' THEN true ELSE false END AS final_item,
    (SELECT string_agg(b->>'markdown', E'\n\n' ORDER BY position)
     FROM jsonb_array_elements(CASE
       WHEN jsonb_typeof(payload #> '{data,fleetNormalized,blocks}')='array'
       THEN payload #> '{data,fleetNormalized,blocks}' ELSE '[]'::jsonb END) WITH ORDINALITY AS msg(b,position)
     WHERE b->>'kind'='text' AND b->>'role'='agent') AS blocks
  FROM event
  WHERE execution_id=sqlc.arg(execution_id) AND NOT delta
    AND COALESCE(payload #>> '{data,item,phase}', 'final_answer')='final_answer'
)
SELECT COALESCE(native_reply,blocks)::text AS reply FROM messages
WHERE btrim(COALESCE(native_reply,blocks)) <> ''
  AND (native_reply IS NOT NULL OR final_item OR sqlc.arg(completed)::bool)
ORDER BY (native_reply IS NOT NULL OR final_item) DESC, event_seq DESC NULLS LAST, seq DESC LIMIT 1;

-- name: ReviewResultReopen :execrows
-- A confirmed receipt can correct a result already delivered provisionally.
UPDATE review_result_work SET status=sqlc.arg(status), delivered_at=NULL
WHERE execution_id=sqlc.arg(execution_id) AND delivered_at IS NOT NULL;

-- name: ReviewRetryProblemsForTask :many
SELECT id FROM problem
WHERE state = 'open' AND source = 'review-result'
  AND data->>'taskId' = sqlc.arg(task_id)::text
  AND cause = 'review-result-missing:' || (data->>'executionId')
  AND COALESCE(data->>'unstoredReportId', '') <> ''
ORDER BY id FOR UPDATE;

-- name: ReviewResultSetVerdict :exec
UPDATE review_result_work
SET review_head = NULLIF(sqlc.arg(review_head)::text, ''),
    verdict = NULLIF(sqlc.arg(verdict)::text, ''),
    verdict_summary = NULLIF(sqlc.arg(verdict_summary)::text, '')
WHERE execution_id = sqlc.arg(execution_id);

-- name: ReviewResultRecordPipeline :exec
INSERT INTO review_result_work(execution_id, status, artifact_id, delivered_at, review_head, verdict, verdict_summary)
VALUES (
  sqlc.arg(execution_id),
  sqlc.arg(status),
  NULLIF(sqlc.arg(artifact_id)::text, ''),
  now(),
  NULLIF(sqlc.arg(review_head)::text, ''),
  NULLIF(sqlc.arg(verdict)::text, ''),
  NULLIF(sqlc.arg(verdict_summary)::text, '')
)
ON CONFLICT (execution_id) DO UPDATE SET
  status = EXCLUDED.status,
  artifact_id = COALESCE(EXCLUDED.artifact_id, review_result_work.artifact_id),
  delivered_at = COALESCE(review_result_work.delivered_at, EXCLUDED.delivered_at),
  review_head = COALESCE(EXCLUDED.review_head, review_result_work.review_head),
  verdict = COALESCE(EXCLUDED.verdict, review_result_work.verdict),
  verdict_summary = COALESCE(EXCLUDED.verdict_summary, review_result_work.verdict_summary);
