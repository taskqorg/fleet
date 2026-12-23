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
    verdict_summary = NULLIF(sqlc.arg(verdict_summary)::text, ''),
    earlier_findings = sqlc.arg(earlier_findings)::text[]
WHERE execution_id = sqlc.arg(execution_id);

-- name: ReviewResultRecordPipeline :exec
INSERT INTO review_result_work(execution_id, status, artifact_id, delivered_at, review_head, verdict, verdict_summary, earlier_findings)
VALUES (
  sqlc.arg(execution_id),
  sqlc.arg(status),
  NULLIF(sqlc.arg(artifact_id)::text, ''),
  now(),
  NULLIF(sqlc.arg(review_head)::text, ''),
  NULLIF(sqlc.arg(verdict)::text, ''),
  NULLIF(sqlc.arg(verdict_summary)::text, ''),
  sqlc.arg(earlier_findings)::text[]
)
ON CONFLICT (execution_id) DO UPDATE SET
  status = EXCLUDED.status,
  artifact_id = COALESCE(EXCLUDED.artifact_id, review_result_work.artifact_id),
  delivered_at = COALESCE(review_result_work.delivered_at, EXCLUDED.delivered_at),
  review_head = COALESCE(EXCLUDED.review_head, review_result_work.review_head),
  verdict = COALESCE(EXCLUDED.verdict, review_result_work.verdict),
  verdict_summary = COALESCE(EXCLUDED.verdict_summary, review_result_work.verdict_summary),
  earlier_findings = COALESCE(EXCLUDED.earlier_findings, review_result_work.earlier_findings);

-- name: TaskReviewFails :many
-- The failed reviews of a task in a row, oldest first: since its last Pass and since its last applied replan (a review
-- that started before the replan judged the old text). The report of each, and what its reviewer said of earlier findings.
WITH verdicts AS (
  SELECT e.id, e.started_at, coalesce(e.ended_at, w.delivered_at) AS at, w.review_head, w.verdict, w.artifact_id, w.verdict_summary, w.earlier_findings
  FROM (SELECT x.id FROM execution x WHERE x.review_task_id = @task_id::text
    UNION SELECT x.id FROM execution x WHERE x.task_id = @task_id::text AND x.review_task_id IS NULL) reviewer
  JOIN execution e ON e.id = reviewer.id JOIN review_result_work w ON w.execution_id = e.id
  WHERE e.tombstoned_at IS NULL AND w.verdict <> ''
)
SELECT v.id AS execution_id, coalesce(v.review_head, '')::text AS head, coalesce(v.artifact_id, '')::text AS artifact_id,
  coalesce(v.verdict_summary, '')::text AS summary, coalesce(v.earlier_findings, '{}')::text[] AS earlier_findings
FROM verdicts v
WHERE v.verdict = 'fail'
  AND v.at > coalesce((SELECT max(p.at) FROM verdicts p WHERE p.verdict = 'pass'), '-infinity')
  AND v.started_at > coalesce((SELECT max(a.at) FROM audit_log a WHERE a.target = 'task:' || @task_id::text AND a.field = 'review-replan'), '-infinity')
ORDER BY v.at, v.id;

-- name: ReviewEarlierReports :many
-- The earlier reviews of the change under review, oldest first: readable verdicts of reviews that the same writer
-- conversation asked for on this task, since its last applied replan (an earlier review judged the old text).
SELECT w.review_head::text AS head, w.verdict::text AS verdict, a.id AS artifact_id
FROM review_result_work w
JOIN execution e ON e.id = w.execution_id
JOIN session s ON s.id = e.session_id
JOIN artifact a ON a.id = w.artifact_id AND a.state = 'stored' AND a.tombstoned_at IS NULL
WHERE s.created_by_session_id = @writer_session_id::text AND s.id <> @session_id::text
  AND coalesce(e.review_task_id, e.task_id) = @task_id::text AND e.tombstoned_at IS NULL
  AND w.verdict <> '' AND w.review_head <> ''
  AND e.started_at > coalesce((SELECT max(l.at) FROM audit_log l WHERE l.target = 'task:' || @task_id::text AND l.field = 'review-replan'), '-infinity')
ORDER BY coalesce(e.ended_at, w.delivered_at), e.id;

-- name: ReviewAcceptedDelivery :one
-- The automatic acceptance audit and accepted_at are written in the same transaction.
SELECT accepted.value AS delivery, writer.id AS writer_id,
       t.id AS task_id, t.code AS task_code
FROM review_result_work w
JOIN execution old ON old.id = w.execution_id
JOIN session reviewer ON reviewer.id = old.session_id
JOIN execution writer ON writer.id = reviewer.created_by_execution_id
JOIN task t ON t.id = writer.task_id
JOIN audit_log accepted ON accepted.target = t.id AND accepted.project_id = t.project_id
 AND accepted.field = 'delivery_reconciled' AND accepted.payload->>'reason' = 'auto_accepted'
 AND accepted.at = t.accepted_at
WHERE w.execution_id = sqlc.arg(execution_id)::text
 AND t.project_id = sqlc.arg(project_id)::text AND t.state = 'completed'
 AND t.accepted_by = 'fleet:delivery' AND t.tombstoned_at IS NULL
 AND old.kind = 'agent_run' AND old.project_id = t.project_id
 AND (old.task_id IS NULL OR old.task_id = t.id)
 AND (old.review_task_id IS NULL OR old.review_task_id = t.id)
 AND old.state IN ('failed', 'cancelled') AND old.observation = 'confirmed'
 AND old.started_at IS NULL AND coalesce(old.data->'startedAt', 'null'::jsonb) = 'null'::jsonb
 AND old.ended_at < t.accepted_at AND old.tombstoned_at IS NULL
 AND w.artifact_id IS NULL AND w.verdict IS NULL
 AND reviewer.project_id = t.project_id AND reviewer.tombstoned_at IS NULL
 AND (reviewer.task_id IS NULL OR reviewer.task_id = t.id)
 AND coalesce(nullif(reviewer.payload->>'reviewTaskId', ''), t.id) = t.id
 AND reviewer.payload->'branch' = 'false'::jsonb AND reviewer.payload->>'access' = 'read'
 AND (reviewer.payload->>'preset' = 'review' OR reviewer.payload->>'role' = 'reviewer'
      OR reviewer.payload->>'reviewChoice' <> '')
 AND reviewer.payload->>'reviewHead' = accepted.value->>'headSha'
 AND reviewer.payload->>'startRepo' = 'github:github.com/' || (accepted.value->>'repo')
 AND writer.project_id = t.project_id AND writer.kind = 'agent_run' AND writer.tombstoned_at IS NULL
 AND writer.session_id = reviewer.created_by_session_id
 AND NOT EXISTS (
   SELECT 1 FROM audit_log other
   WHERE other.target = accepted.target AND other.project_id = accepted.project_id
    AND other.field = accepted.field AND other.at = accepted.at
    AND other.payload->>'reason' = 'auto_accepted' AND other.seq <> accepted.seq
 )
 AND EXISTS (
   SELECT 1
   FROM audit_log r
   JOIN execution source ON source.id = coalesce(nullif(r.value->>'sourceExecutionId',''),r.value->>'executionId')
   JOIN execution passed ON passed.id = r.value->>'reviewExecutionId'
   JOIN session pass_session ON pass_session.id = passed.session_id
   JOIN artifact a ON a.id = r.value->>'artifactId'
   WHERE r.target = 'forge:' || (accepted.value->>'repo') || ':' || (accepted.value->>'headSha')
    AND r.project_id = t.project_id AND r.field = 'code-review'
    AND r.at >= old.ended_at AND r.at <= accepted.at
    AND r.value->'independent' = 'true'::jsonb
    AND passed.kind = 'agent_run' AND passed.project_id = t.project_id AND passed.tombstoned_at IS NULL
    AND (passed.task_id IS NULL OR passed.task_id = t.id)
    AND (passed.review_task_id IS NULL OR passed.review_task_id = t.id)
    AND passed.state = 'succeeded' AND passed.observation = 'confirmed'
    AND passed.started_at > old.ended_at AND passed.ended_at BETWEEN passed.started_at AND r.at
    AND pass_session.id = r.value->>'reviewSessionId' AND pass_session.id <> writer.session_id
    AND pass_session.project_id = t.project_id AND pass_session.tombstoned_at IS NULL
    AND a.execution_id = passed.id AND a.project_id = t.project_id
    AND (a.task_id IS NULL OR a.task_id = t.id)
    AND a.content_hash = r.value->>'artifactSha256' AND a.content_hash <> ''
    AND a.state = 'stored' AND a.role <> 'example' AND a.tombstoned_at IS NULL AND a.deleted_at IS NULL
    AND r.value->>'taskId' = t.id AND r.value->>'provider' = 'github' AND r.value->>'host' = 'github.com'
    AND r.value->>'repo' = accepted.value->>'repo' AND r.value->>'branch' = accepted.value->>'branch'
    AND r.value->>'headSha' = accepted.value->>'headSha'
    AND r.value->>'sessionId' = writer.session_id AND source.session_id = writer.session_id
    AND source.task_id = t.id AND source.project_id = t.project_id AND source.kind = 'agent_run'
    AND source.tombstoned_at IS NULL
 );

-- name: ReviewAcceptedDeliveryProblems :many
SELECT p.id, p.seq, p.project_id, (p.data->>'executionId')::text AS execution_id
FROM problem p
JOIN task t ON t.id = p.data->>'taskId' AND t.project_id = p.project_id
JOIN execution e ON e.id = p.data->>'executionId' AND e.project_id = p.project_id
JOIN review_result_work w ON w.execution_id = e.id
WHERE p.state = 'open' AND p.source = 'review-result' AND p.tombstoned_at IS NULL
 AND p.seq > sqlc.arg(after_seq)::bigint AND p.seq <= sqlc.arg(through_seq)::bigint
 AND t.state = 'completed' AND t.accepted_by = 'fleet:delivery' AND t.tombstoned_at IS NULL
 AND e.state IN ('failed', 'cancelled') AND e.observation = 'confirmed'
 AND e.started_at IS NULL AND e.tombstoned_at IS NULL AND w.artifact_id IS NULL AND w.verdict IS NULL
 AND p.cause IN ('review-result-missing:' || (p.data->>'executionId'),
                 'review-result-undelivered:' || (p.data->>'executionId'))
ORDER BY p.seq LIMIT sqlc.arg(lim)::int;

-- name: ReviewResultProblemsForExecution :many
SELECT id FROM problem
WHERE state = 'open' AND source = 'review-result' AND tombstoned_at IS NULL
 AND project_id = sqlc.arg(project_id)::text
 AND data->>'taskId' = sqlc.arg(task_id)::text AND data->>'executionId' = sqlc.arg(execution_id)::text
 AND (sqlc.narg(problem_id)::text IS NULL OR id = sqlc.narg(problem_id)::text)
 AND cause IN ('review-result-missing:' || sqlc.arg(execution_id)::text,
               'review-result-undelivered:' || sqlc.arg(execution_id)::text)
ORDER BY id FOR UPDATE;
