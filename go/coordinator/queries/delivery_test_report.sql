-- name: DeliveryTestAttempts :many
SELECT DISTINCT run_id, attempt FROM delivery_test_report WHERE completed_at >= $1 AND state <> 'missing';

-- name: DeliveryTestPut :exec
INSERT INTO delivery_test_report (
 run_id, attempt, job_id, head, pr_number, event, runner, conclusion, completed_at,
 state, artifact_id, archive_digest, compressed_report, summary, source_run_id, source_attempt
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
ON CONFLICT (run_id, attempt, job_id) DO UPDATE SET
 head = excluded.head, pr_number = excluded.pr_number, event = excluded.event, runner = excluded.runner,
 conclusion = excluded.conclusion, completed_at = excluded.completed_at, state = excluded.state,
 artifact_id = excluded.artifact_id, archive_digest = excluded.archive_digest,
 compressed_report = excluded.compressed_report, summary = excluded.summary,
 source_run_id = excluded.source_run_id, source_attempt = excluded.source_attempt
WHERE excluded.state <> 'missing' OR delivery_test_report.state = 'missing';

-- name: DeliveryTestExpireDetails :exec
UPDATE delivery_test_report SET compressed_report = NULL
WHERE completed_at < $1 AND compressed_report IS NOT NULL;

-- name: DeliveryTestExpireSummaries :exec
DELETE FROM delivery_test_report WHERE completed_at < $1;

-- name: DeliveryTestRead :one
SELECT state, runner, event, completed_at, summary, source_run_id, source_attempt,
 CASE WHEN sqlc.arg(include_details)::boolean THEN compressed_report END::bytea AS details
FROM delivery_test_report WHERE run_id = $1 AND attempt = $2 AND job_id = $3;

-- name: DeliveryTestBaseline :many
SELECT summary FROM delivery_test_report
WHERE runner = $1 AND event = $2 AND completed_at < $3 AND run_id <> $4
 AND state = 'complete' AND conclusion = 'success' AND summary IS NOT NULL
ORDER BY completed_at DESC, run_id DESC, attempt DESC;
