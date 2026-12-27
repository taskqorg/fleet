-- name: DeliveryTestScanSeed :exec
INSERT INTO delivery_test_scan (day, event)
SELECT day, unnest(sqlc.arg(events)::text[])
FROM generate_series(sqlc.arg(first_day)::timestamptz, sqlc.arg(today)::timestamptz, interval '24 hours') AS day
ON CONFLICT DO NOTHING;

-- name: DeliveryTestScanBatch :many
SELECT day, event, page FROM delivery_test_scan
WHERE day <= sqlc.arg(last_day)
 AND (day >= sqlc.arg(first_day) OR (sqlc.arg(resume_older_pages)::boolean AND page > 1))
ORDER BY coalesce(checked_at, day), day, event
LIMIT sqlc.arg(batch_size);

-- name: DeliveryTestScanAdvance :exec
UPDATE delivery_test_scan
SET page = sqlc.arg(next_page),
 checked_at = CASE WHEN sqlc.arg(next_page) > sqlc.arg(previous_page) THEN checked_at ELSE sqlc.arg(observed_at) END
WHERE day = sqlc.arg(scan_day) AND event = sqlc.arg(scan_event) AND page = sqlc.arg(previous_page);

-- name: DeliveryTestScanExpire :exec
DELETE FROM delivery_test_scan WHERE day < $1 AND page = 1;

-- name: DeliveryTestWorkAdd :exec
INSERT INTO delivery_test_work (key, day, observed_at, run, attempt, pr_number)
SELECT $1, $2, $3, $4, $5, $6
WHERE NOT EXISTS (
 SELECT 1 FROM delivery_test_report
 WHERE run_id = sqlc.arg(run_id) AND attempt = $5 AND state NOT IN ('missing', 'partial')
)
ON CONFLICT DO NOTHING;

-- name: DeliveryTestWorkDue :many
SELECT key, attempts FROM delivery_test_work
WHERE NOT settled AND coalesce(next_attempt_at, observed_at) <= sqlc.arg(due_at)
 AND (day >= sqlc.arg(recent_day)) = sqlc.arg(recent)::boolean
ORDER BY coalesce(next_attempt_at, observed_at), key LIMIT sqlc.arg(batch_size);

-- name: DeliveryTestWorkGet :one
SELECT run, attempt, pr_number, attempts FROM delivery_test_work
WHERE key = $1 AND NOT settled AND coalesce(next_attempt_at, observed_at) <= sqlc.arg(due_at) FOR UPDATE;

-- name: DeliveryTestWorkSettle :exec
UPDATE delivery_test_work SET settled = true WHERE key = $1;

-- name: DeliveryTestWorkExpire :exec
DELETE FROM delivery_test_work
WHERE day < sqlc.arg(first_day) AND observed_at < sqlc.arg(observed_before);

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

-- name: DeliveryTestRead :many
SELECT job_id, state, runner, event, completed_at, summary, source_run_id, source_attempt, conclusion,
 CASE WHEN sqlc.arg(include_details)::boolean THEN compressed_report END::bytea AS details
FROM delivery_test_report
WHERE run_id = $1 AND attempt = $2 AND (sqlc.narg(job_id)::bigint IS NULL OR job_id = sqlc.narg(job_id))
ORDER BY job_id LIMIT 2;

-- name: DeliveryTestBaseline :many
SELECT summary FROM delivery_test_report
WHERE runner = $1 AND event = $2 AND completed_at < $3 AND run_id <> $4
 AND state = 'complete' AND conclusion = 'success' AND summary IS NOT NULL
ORDER BY completed_at DESC, run_id DESC, attempt DESC;
