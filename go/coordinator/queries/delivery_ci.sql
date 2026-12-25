-- name: DeliveryCIWorkers :many
-- Bind open, un-abandoned closed, abandoned, and merged changes to the task that owns their managed publishing receipt.
SELECT latest.number, latest.branch, latest.head, latest.base_branch, latest.project_id,
 latest.task_id, latest.session_id, latest.execution_id,
 coalesce(readiness.ready_at, latest.observed_at)::timestamptz AS ready_at,
 (readiness.ready_at IS NOT NULL)::boolean AS ready_observed, latest.state::text AS state,
 EXISTS (
  SELECT 1 FROM audit_log d
  WHERE d.target = 'task:' || latest.task_id
   AND d.field = 'delivery-closed-decision'
   AND d.value->>'change' = sqlc.arg(provider)::text || ':' || sqlc.arg(host)::text || '/' || sqlc.arg(repo)::text || '#' || latest.number
   AND d.value->>'action' = 'start_fresh'
 )::boolean AS abandoned
FROM (
SELECT DISTINCT ON (a.project_id, a.value->>'number')
 (a.value->>'number')::text AS number, coalesce(a.value->>'branch', '')::text AS branch,
 coalesce(a.value->>'headSha', '')::text AS head, coalesce(a.value->>'baseBranch', '')::text AS base_branch,
 a.project_id, e.task_id, e.session_id, e.id AS execution_id, a.at AS observed_at, a.seq,
 lower(a.value->>'state') AS state
FROM audit_log a
JOIN execution e ON e.id = a.value->>'sourceExecutionId' AND e.project_id = a.project_id
JOIN task t ON t.id = e.task_id AND t.project_id = e.project_id
WHERE a.target = 'publishing:' || sqlc.arg(repo)::text
 AND a.project_id = ANY(sqlc.arg(projects)::text[])
 AND a.value->>'provider' = sqlc.arg(provider)::text AND a.value->>'host' = sqlc.arg(host)::text
 AND a.field IN ('publish_draft', 'republish_draft', 'status', 'mark_ready', 'request_merge', 'record_code_review')
 AND coalesce(a.value->>'state', '') <> ''
 AND coalesce(a.value->>'error', '') = ''
 AND coalesce(a.value->>'number', '') <> ''
 AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
 AND t.state IN ('in_progress', 'waiting') AND t.tombstoned_at IS NULL
ORDER BY a.project_id, a.value->>'number', a.seq DESC
) latest
LEFT JOIN LATERAL (
 SELECT min(receipts.at) AS ready_at
 FROM (
  SELECT h.at, h.seq,
   h.field <> 'record_code_review' AND lower(h.value->>'state') IN ('open', 'opened') AND h.value->>'isDraft' = 'false'
    AND h.value #> '{result,isDraft}' = 'false'::jsonb AS ready,
   max(h.seq) FILTER (WHERE h.value->>'headSha' IS DISTINCT FROM latest.head
     OR h.value->>'branch' IS DISTINCT FROM latest.branch
     OR h.value->>'baseBranch' IS DISTINCT FROM latest.base_branch
     OR h.value->>'isDraft' = 'true'
     OR lower(h.value->>'state') IN ('closed', 'merged')) OVER () AS boundary
  -- This lookup uses the per-project publishing identity, not the repository-wide history.
  FROM audit_log h
  WHERE latest.state IN ('open', 'opened')
   AND h.project_id = latest.project_id AND h.publishing_target = lower('publishing:' || sqlc.arg(repo)::text)
   AND h.publishing_number = latest.number AND h.seq <= latest.seq
   AND h.field IN ('publish_draft', 'republish_draft', 'status', 'mark_ready', 'request_merge', 'record_code_review')
   AND h.value->>'provider' = sqlc.arg(provider)::text AND h.value->>'host' = sqlc.arg(host)::text
   AND coalesce(h.value->>'error', '') = ''
   AND coalesce(h.value->>'state', '') <> ''
 ) receipts
 WHERE receipts.ready AND (receipts.boundary IS NULL OR receipts.seq > receipts.boundary)
) readiness ON true
WHERE latest.state IN ('open', 'opened', 'closed', 'merged');

-- name: GitLabFailedCIRecoveryAdmitted :one
-- Compare the GitLab change identity without changing stored recovery keys or provider-facing slugs.
SELECT EXISTS (
 SELECT FROM audit_log WHERE target = sqlc.arg(task_target)::text AND project_id = sqlc.arg(project_id)::text
 AND field IN ('failed_delivery_wake', 'delivery-recovery-admission')
 AND lower(value->>'change') = lower(sqlc.arg(change)::text)
 AND (value->>'fingerprint' = sqlc.arg(fingerprint)::text
   OR (field = 'delivery-recovery-admission' AND coalesce(value->>'gitLabPipelineOutcome', '') = ''
       AND value->>'fingerprint' = NULLIF(sqlc.arg(legacy_fingerprint)::text, '')))
 AND (field = 'failed_delivery_wake' OR coalesce(value->>'executionId', '') <> '')
)::boolean;

-- name: DeliveryRecoveryLast :one
-- The exact current head takes priority over an ambiguous legacy diagnostic.
-- Each probe selects its latest match independently. Skip the fallback scan on a head hit.
WITH head_admission AS MATERIALIZED (
 SELECT value FROM audit_log
 WHERE nullif(sqlc.arg(github_failed_head)::text, '') IS NOT NULL
  AND target = sqlc.arg(task_target)::text AND field = 'delivery-recovery-admission'
  AND project_id = sqlc.arg(project_id)::text
  AND lower(value->>'change') = lower(sqlc.arg(change)::text)
  AND value->>'githubFailedHead' = sqlc.arg(github_failed_head)::text
  AND coalesce(value->>'executionId', '') <> ''
 ORDER BY seq DESC LIMIT 1
)
SELECT value FROM head_admission
UNION ALL
(
 SELECT value FROM audit_log
 WHERE NOT EXISTS (SELECT 1 FROM head_admission)
  AND target = sqlc.arg(task_target)::text AND field = 'delivery-recovery-admission'
  AND value->>'change' = sqlc.arg(change)::text AND value->>'fingerprint' = sqlc.arg(fingerprint)::text
  AND (sqlc.arg(github_failed_head)::text = ''
       OR (project_id = sqlc.arg(project_id)::text AND coalesce(value->>'githubFailedHead', '') = ''))
 ORDER BY seq DESC LIMIT 1
);

-- name: DeliveryRecoverySkippedAt :one
SELECT at FROM audit_log
WHERE target = sqlc.arg(task_target)::text AND project_id = sqlc.arg(project_id)::text
  AND field = 'delivery-recovery-skip' AND value @> sqlc.arg(skip)::jsonb
ORDER BY seq LIMIT 1;

-- name: DeliveryRecoveryLatest :one
SELECT a.value,
 CASE
  WHEN coalesce(e.data->'dispatch'->>'input', '') ~ ' at [0-9a-f]{40} '
   THEN (strpos(e.data->'dispatch'->>'input', ' at ' || sqlc.arg(head)::text || ' ') = 0)
  ELSE coalesce((
   SELECT prev.value->>'headSha' FROM audit_log prev
   WHERE prev.target = 'publishing:' || sqlc.arg(repo)::text
    AND prev.project_id = a.project_id
    AND prev.field IN ('publish_draft', 'republish_draft', 'status', 'mark_ready', 'request_merge', 'record_code_review')
    AND prev.value->>'branch' = sqlc.arg(branch)::text
    AND coalesce(prev.value->>'error', '') = ''
    AND prev.seq <= a.seq
    AND coalesce(prev.value->>'headSha', '') <> ''
   ORDER BY prev.seq DESC LIMIT 1
  ), '') <> sqlc.arg(head)::text
 END::boolean AS head_changed_after
FROM audit_log a
LEFT JOIN execution e ON e.id = a.value->>'executionId'
WHERE a.target = sqlc.arg(task_target)::text AND a.field = 'delivery-recovery-admission'
 AND a.value->>'change' = sqlc.arg(change)::text
ORDER BY a.seq DESC LIMIT 1;

-- name: DeliveryRecoveryTurns :one
SELECT count(*) FROM audit_log
WHERE target = sqlc.arg(task_target)::text AND field = 'delivery-recovery-admission'
 AND value->>'change' = sqlc.arg(change)::text;

-- name: DeliveryRecoveryRefused :one
-- The reason last recorded for this rung of the change, or ''.
SELECT coalesce((SELECT value->>'reason' FROM audit_log
WHERE target = sqlc.arg(task_target)::text AND field = 'delivery-route-unavailable'
 AND value->>'change' = sqlc.arg(change)::text AND value->>'rung' = sqlc.arg(rung)::text
ORDER BY seq DESC LIMIT 1), '')::text;

-- name: DeliveryRecoveryRefusals :many
-- Every reason ever recorded for a recovery route that the change did not get.
SELECT DISTINCT coalesce(value->>'reason', '')::text AS reason FROM audit_log
WHERE target = sqlc.arg(task_target)::text AND field = 'delivery-route-unavailable'
 AND lower(value->>'change') = lower(sqlc.arg(change)::text);

-- name: DeliveryRecoveryReviewed :one
SELECT EXISTS (
 SELECT FROM audit_log WHERE target = sqlc.arg(forge_target)::text AND field = 'code-review'
 AND project_id = sqlc.arg(project_id)::text AND value->>'headSha' = sqlc.arg(head)::text
 AND value->>'branch' = sqlc.arg(branch)::text
 AND value->>'host' = sqlc.arg(host)::text AND value->>'provider' = sqlc.arg(provider)::text
 AND (NOT sqlc.arg(independent_only)::boolean OR value->>'independent' = 'true')
)::boolean;

-- name: DeliveryCompletionReceipt :one
-- The source cohort and each per-source audit probe stay separate under RLS.
WITH sources AS MATERIALIZED (
 SELECT source.id, source.project_id
 FROM execution caller
 JOIN execution source ON source.session_id = caller.session_id AND source.task_id = caller.task_id
 WHERE caller.id = sqlc.arg(execution_id)::text
), receipts AS (
 SELECT a.seq, a.at, a.value
 FROM sources source
 CROSS JOIN LATERAL (
  SELECT a.seq, a.at, a.value
  FROM audit_log a
  WHERE a.publishing_receipt_source_key = md5(source.id) AND a.project_id = source.project_id
    AND a.target LIKE 'publishing:%'
    AND a.field IN ('publish_draft', 'republish_draft', 'status', 'mark_ready', 'request_merge', 'record_code_review')
  -- Preserve the parameterized index probe before filtering exact receipt JSON.
  OFFSET 0
 ) a
 WHERE source.id = a.value->>'sourceExecutionId'
   AND coalesce(a.value->>'error', '') = ''
   AND coalesce(a.value->>'number', '') <> ''
   AND coalesce(a.value->>'state', '') <> ''
), latest AS (
 SELECT at, value FROM receipts ORDER BY seq DESC LIMIT 1
), ci AS (
 SELECT checks.value->'result' AS result
 FROM receipts checks, latest
 WHERE checks.value->>'headSha' = latest.value->>'headSha'
 AND checks.value->>'repo' = latest.value->>'repo'
 AND checks.value->>'host' = latest.value->>'host'
 AND checks.value->>'number' = latest.value->>'number'
 AND (checks.value->'result' ? 'statusCheckRollup' OR checks.value->'result' ? 'headPipeline')
 ORDER BY checks.seq DESC LIMIT 1
), base AS (
 SELECT b.at, b.value->>'mergeable' AS rec_mergeable, b.value->'result' AS result
 FROM receipts b, latest
 WHERE b.value->>'headSha' = latest.value->>'headSha'
 AND b.value->>'repo' = latest.value->>'repo'
 AND b.value->>'host' = latest.value->>'host'
 AND b.value->>'number' = latest.value->>'number'
 AND (
  coalesce(b.value->>'mergeable', '') <> ''
  OR b.value->'result' ? 'mergeStateStatus'
  OR b.value->'result' ? 'mergeable'
  OR b.value->'result' ? 'has_conflicts'
 )
 ORDER BY b.seq DESC LIMIT 1
)
SELECT coalesce((SELECT at FROM base), latest.at) AS at,
 (latest.value
  || coalesce((SELECT jsonb_build_object('mergeable', rec_mergeable) FROM base WHERE coalesce(rec_mergeable, '') <> ''), '{}'::jsonb)
  || jsonb_build_object('result',
      (coalesce(latest.value->'result', '{}'::jsonb) - 'mergeStateStatus' - 'mergeable' - 'has_conflicts' - 'observedAt')
      || (coalesce((SELECT result FROM ci), '{}'::jsonb) - 'mergeStateStatus' - 'mergeable' - 'has_conflicts' - 'observedAt')
      || coalesce((
          SELECT jsonb_strip_nulls(jsonb_build_object(
            'mergeStateStatus', result->'mergeStateStatus',
            'mergeable', result->'mergeable',
            'has_conflicts', result->'has_conflicts',
            'observedAt', result->'observedAt'
          )) FROM base
      ), '{}'::jsonb)
  )
 )::jsonb AS value
FROM latest;

-- name: PublishingHeadRecord :one
WITH all_matching AS (
 SELECT a.seq, a.at, a.value, a.value->>'number' AS pr_number FROM audit_log a
 WHERE a.target = 'publishing:' || sqlc.arg(repo)::text
  AND a.project_id = sqlc.arg(project_id)::text
  AND a.value->>'headSha' = sqlc.arg(head_sha)::text
  AND (sqlc.arg(provider)::text = '' OR a.value->>'provider' = sqlc.arg(provider)::text)
  AND (sqlc.arg(host)::text = '' OR lower(a.value->>'host') = lower(sqlc.arg(host)::text))
  AND (sqlc.arg(branch)::text = '' OR a.value->>'branch' = sqlc.arg(branch)::text)
  AND (sqlc.arg(pr_number)::text = '' OR a.value->>'number' = sqlc.arg(pr_number)::text)
  AND coalesce(a.value->>'error', '') = ''
  AND a.field IN ('publish_draft', 'republish_draft', 'status', 'mark_ready', 'request_merge', 'record_code_review')
),
with_base AS (
 SELECT seq, at, value FROM all_matching
 WHERE coalesce(value->>'mergeable', '') <> ''
  OR value->'result' ? 'mergeStateStatus'
  OR value->'result' ? 'mergeable'
  OR value->'result' ? 'has_conflicts'
 ORDER BY seq DESC LIMIT 1
),
summary AS (
 SELECT
  count(DISTINCT pr_number) FILTER (WHERE coalesce(pr_number, '') <> '')::bigint AS distinct_numbers,
  coalesce(min(pr_number) FILTER (WHERE coalesce(pr_number, '') <> ''), '')::text AS only_number
 FROM all_matching
 HAVING count(*) > 0
)
SELECT wb.at, wb.value, s.distinct_numbers, s.only_number
FROM summary s
LEFT JOIN with_base wb ON true;

-- name: DeliveryReviewRequested :one
SELECT EXISTS (
 SELECT FROM execution worker
 JOIN session review ON review.project_id = worker.project_id
 LEFT JOIN execution parent ON parent.id = review.created_by_execution_id
 JOIN execution run ON run.session_id = review.id AND run.kind = 'agent_run'
 WHERE worker.id = sqlc.arg(execution_id)::text
 AND (review.task_id = worker.task_id OR parent.session_id = worker.session_id)
 AND review.archived_at IS NULL AND review.tombstoned_at IS NULL
 AND run.tombstoned_at IS NULL AND run.state IN ('preparing', 'running', 'waiting')
 AND coalesce(run.data->'dispatch'->>'access', review.payload->>'access') = 'read'
 AND (review.payload->>'role' = 'reviewer' OR coalesce(run.data->'dispatch'->>'reviewer','') <> '')
 AND sqlc.arg(head)::text ~ '^[a-f0-9]{40}$'
 AND strpos(coalesce(run.data->'dispatch'->>'input',''), sqlc.arg(head)::text) > 0
)::boolean;

-- name: DeliveryClosedDecision :one
-- Latest operator decision recorded for this closed change, or ''.
SELECT coalesce((SELECT value->>'action' FROM audit_log
WHERE target = sqlc.arg(task_target)::text AND field = 'delivery-closed-decision'
 AND value->>'change' = sqlc.arg(change)::text
ORDER BY seq DESC LIMIT 1), '')::text;

-- name: DeliveryClosedAnswered :one
-- Whether a closed-without-merge decision for this change was already answered (typed or legacy).
SELECT (EXISTS (
 SELECT FROM audit_log
 WHERE target = sqlc.arg(task_target)::text AND field = 'delivery-closed-decision'
  AND value->>'change' = sqlc.arg(change)::text
) OR EXISTS (
 SELECT FROM question
 WHERE task_id = sqlc.arg(task_id)::text AND state = 'answered'
  AND data->'closedChange'->>'change' = sqlc.arg(change)::text
) OR EXISTS (
 SELECT FROM question q
 WHERE q.task_id = sqlc.arg(task_id)::text AND q.state = 'answered'
  AND q.asked_by = 'fleet'
  AND q.data->'closedChange' IS NULL
  AND (
   (strpos(q.text, sqlc.arg(change)::text) > 0
    AND substring(q.text FROM strpos(q.text, sqlc.arg(change)::text) + length(sqlc.arg(change)::text) FOR 1) !~ '^[0-9]$'
    AND (strpos(lower(q.text), 'closed this published change without a merge') > 0
     OR strpos(lower(q.text), 'closed without merge') > 0))
   OR EXISTS (
    SELECT FROM problem p
    WHERE p.question_id = q.id
     AND p.data->>'code' = 'delivery-closed-without-merge'
     AND (
      p.data->>'change' = sqlc.arg(change)::text
      OR (strpos(p.text, sqlc.arg(change)::text) > 0
       AND substring(p.text FROM strpos(p.text, sqlc.arg(change)::text) + length(sqlc.arg(change)::text) FOR 1) !~ '^[0-9]$')
     )
   )
  )
))::boolean;

-- name: DeliveryClosedWithdrawn :one
-- Only a direct, audited administrator withdrawal of Fleet's typed card suppresses a repeat.
-- A later forge closure can create a new card even when it has the same head.
SELECT EXISTS (
 SELECT FROM question q
 WHERE q.cause = sqlc.arg(cause)::text AND q.task_id = sqlc.arg(task_id)::text
  AND q.project_id = sqlc.arg(project_id)::text AND q.tombstoned_at IS NULL
  AND q.kind = 'operator_decision' AND q.state = 'withdrawn' AND q.asked_by = 'fleet'
  AND q.session_id IS NULL AND q.execution_id IS NULL
  AND q.data->>'escalation' = 'closed-change'
  AND q.data->'closedChange'->>'change' = sqlc.arg(change)::text
  AND q.data->'closedChange'->>'branch' = sqlc.arg(branch)::text
  AND q.data->'closedChange'->>'baseBranch' = sqlc.arg(base_branch)::text
  AND q.data->'closedChange'->>'head' = sqlc.arg(head)::text
  AND coalesce(sqlc.narg(closed_at)::timestamptz, '-infinity') <= q.asked_at
  AND q.data->'withdrawal'->>'automatic' IS DISTINCT FROM 'true'
  AND EXISTS (
   SELECT FROM audit_log a
   WHERE a.target = 'question:' || q.id AND a.project_id = q.project_id
    AND a.field = 'state' AND a.previous = '"open"' AND a.value = '"withdrawn"'
    AND a.actor = q.data->'withdrawal'->>'actor' AND a.actor <> 'fleet' AND a.on_behalf_of IS NULL
    AND a.payload->>'reason' = q.data->'withdrawal'->>'reason'
  )
)::boolean;

-- name: DeliveryTaskNewerChange :one
-- Whether a newer published change number exists for this task in the same repository.
SELECT EXISTS (
 SELECT 1 FROM execution e
 CROSS JOIN LATERAL (
  SELECT 1 FROM audit_log a
  WHERE a.value->>'sourceExecutionId' = e.id AND a.project_id = e.project_id
  AND a.target = 'publishing:' || sqlc.arg(repo)::text
  AND a.project_id = sqlc.arg(project_id)::text
  AND a.value->>'provider' = sqlc.arg(provider)::text
  AND a.value->>'host' = sqlc.arg(host)::text
  AND a.field IN ('publish_draft', 'republish_draft', 'status', 'mark_ready', 'request_merge', 'record_code_review')
  AND coalesce(a.value->>'state', '') <> ''
  AND coalesce(a.value->>'error', '') = ''
  AND (a.value->>'number') ~ '^[0-9]+$'
  AND (a.value->>'number')::bigint > sqlc.arg(number)::bigint
  LIMIT 1
 ) found
 WHERE e.task_id = sqlc.arg(task_id)::text AND e.project_id = sqlc.arg(project_id)::text
  AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
)::boolean;

-- name: DeliveryTaskPublicationVersion :one
-- Cheap fence for a supersession read taken before GLOBAL. Publication receipts are appended under GLOBAL.
SELECT coalesce((SELECT seq FROM audit_log
                 WHERE target = 'publishing:' || sqlc.arg(repo)::text AND project_id = sqlc.arg(project_id)::text
                 ORDER BY seq DESC LIMIT 1), 0)::bigint AS audit_seq,
       ARRAY(SELECT id FROM execution
             WHERE task_id = sqlc.arg(task_id)::text AND project_id = sqlc.arg(project_id)::text
               AND kind = 'agent_run' AND tombstoned_at IS NULL ORDER BY id)::text[] AS execution_ids;

-- name: DeliveryQuestionPublication :one
-- Latest publishing observation of the exact change owned by the question's task.
SELECT lower(a.value->>'state')::text AS state, coalesce(a.value->>'headSha', '')::text AS head, a.at
FROM execution e JOIN audit_log a ON a.value->>'sourceExecutionId' = e.id AND a.project_id = e.project_id
WHERE e.task_id = sqlc.arg(task_id)::text AND e.project_id = sqlc.arg(project_id)::text
 AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
 AND a.target = 'publishing:' || sqlc.arg(repo)::text
 AND a.value->>'provider' = sqlc.arg(provider)::text AND a.value->>'host' = sqlc.arg(host)::text
 AND (a.value->>'number') ~ '^[0-9]+$'
 AND a.value->>'number' = sqlc.arg(number)::text
 AND a.field IN ('publish_draft', 'republish_draft', 'status', 'mark_ready', 'request_merge', 'record_code_review')
 AND coalesce(a.value->>'state', '') <> '' AND coalesce(a.value->>'error', '') = ''
ORDER BY a.seq DESC LIMIT 1;

-- name: DeliveryStaleObservationCards :many
-- Open Fleet-generated delivery-observation-unavailable questions for one task and change,
-- whether their recovery Problem is still open or was already closed.
SELECT q.id AS question_id, p.id AS problem_id, p.state::text AS problem_state,
  coalesce(nullif(p.data->>'reason', ''), p.text, '')::text AS reason
FROM question q
JOIN problem p ON p.id = coalesce(nullif(q.data->>'problemId', ''), '')
  AND p.project_id IS NOT DISTINCT FROM q.project_id
WHERE q.state = 'open'
  AND q.tombstoned_at IS NULL
  AND q.task_id = sqlc.arg(task_id)::text
  AND q.kind = 'operator_decision'
  AND q.asked_by = 'fleet'
  AND q.session_id IS NULL
  AND q.execution_id IS NULL
  AND NOT (q.data ? 'taskFailureTriage')
  AND q.data->'closedChange' IS NULL
  AND p.source = 'task-recovery'
  AND p.cause = 'problem:task-recovery:' || sqlc.arg(task_id)::text || ':delivery-nonconvergence'
  AND p.question_id = q.id
  AND p.data->>'code' = 'delivery-observation-unavailable'
  AND p.data->>'change' = sqlc.arg(change)::text
ORDER BY q.seq;

-- name: DeliveryLinkedReplacement :one
-- Single predicate for linked-task supersession of a closed managed change.
-- Closure = exact project, provider, host, repo (case-insensitive on GitHub), request number,
-- source branch, forge head SHA and forge closure time (pre-rollout cards without closedAt match
-- a retirement recorded at or before asked_before).
-- Proven = a non-deleted Fleet forge_retirement equals that closure, and a different live,
-- unaccepted, non-tombstoned task in the same project linked by task_dependency in either
-- direction has another managed request in the same repo whose latest recorded state over all
-- attempts is still open (and neither retired nor recorded merged/installed). Free text is never read.
SELECT EXISTS (
 SELECT 1 FROM forge_retirement r
 JOIN task_dependency d ON (d.task_id = sqlc.arg(task_id)::text OR d.depends_on_task_id = sqlc.arg(task_id)::text)
 JOIN task rt ON rt.id = CASE WHEN d.task_id = sqlc.arg(task_id)::text THEN d.depends_on_task_id ELSE d.task_id END
 WHERE r.project_id = sqlc.arg(project_id)::text
  AND r.provider = sqlc.arg(provider)::text
  AND r.forge_host = sqlc.arg(host)::text
  AND (r.repo = sqlc.arg(repo)::text OR (r.provider = 'github' AND lower(r.repo) = lower(sqlc.arg(repo)::text)))
  AND r.request_number = sqlc.arg(number)::bigint
  AND r.source_ref = sqlc.arg(source_ref)::text
  AND r.expected_head_sha = sqlc.arg(head_sha)::text
  AND r.deleted_at IS NULL
  AND nullif(r.closed_at, '') IS NOT NULL
  AND (
   (sqlc.narg(closed_at)::timestamptz IS NOT NULL AND r.closed_at::timestamptz = sqlc.narg(closed_at)::timestamptz)
   OR (sqlc.narg(closed_at)::timestamptz IS NULL AND sqlc.narg(asked_before)::timestamptz IS NOT NULL
       AND r.closed_at::timestamptz <= sqlc.narg(asked_before)::timestamptz)
  )
  AND rt.project_id = r.project_id
  AND rt.id <> sqlc.arg(task_id)::text
  AND rt.state IN ('queued', 'in_progress', 'waiting', 'paused')
  AND rt.accepted_at IS NULL
  AND rt.tombstoned_at IS NULL
  AND EXISTS (
   SELECT 1 FROM (
    SELECT DISTINCT (pub.value->>'number')::bigint AS rep_number
    FROM execution e
    JOIN audit_log pub ON pub.value->>'sourceExecutionId' = e.id AND pub.project_id = e.project_id
    WHERE e.task_id = rt.id AND e.project_id = rt.project_id
     AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
     AND (pub.target = 'publishing:' || sqlc.arg(repo)::text
          OR (sqlc.arg(provider)::text = 'github' AND lower(pub.target) = lower('publishing:' || sqlc.arg(repo)::text)))
     AND pub.value->>'provider' = sqlc.arg(provider)::text
     AND pub.value->>'host' = sqlc.arg(host)::text
     AND pub.field IN ('publish_draft', 'republish_draft')
     AND coalesce(pub.value->>'error', '') = ''
     AND (pub.value->>'number') ~ '^[0-9]+$'
     AND (pub.value->>'number')::bigint <> sqlc.arg(number)::bigint
   ) rep
   CROSS JOIN LATERAL (
    SELECT lower(a.value->>'state') AS state, a.at
    FROM audit_log a
    WHERE a.project_id = rt.project_id
     AND (a.target = 'publishing:' || sqlc.arg(repo)::text
          OR (sqlc.arg(provider)::text = 'github' AND lower(a.target) = lower('publishing:' || sqlc.arg(repo)::text)))
     AND a.value->>'provider' = sqlc.arg(provider)::text
     AND a.value->>'host' = sqlc.arg(host)::text
     AND a.value->>'number' = rep.rep_number::text
     AND a.field IN ('publish_draft', 'republish_draft', 'status', 'mark_ready', 'request_merge', 'record_code_review', 'close_pr')
     AND coalesce(a.value->>'state', '') <> ''
     AND coalesce(a.value->>'error', '') = ''
    ORDER BY a.seq DESC
    LIMIT 1
   ) latest
   WHERE latest.state IN ('open', 'opened')
    AND NOT EXISTS (
     SELECT 1 FROM forge_retirement fr
     WHERE fr.project_id = rt.project_id
      AND fr.provider = sqlc.arg(provider)::text
      AND fr.forge_host = sqlc.arg(host)::text
      AND (fr.repo = sqlc.arg(repo)::text OR (fr.provider = 'github' AND lower(fr.repo) = lower(sqlc.arg(repo)::text)))
      AND fr.request_number = rep.rep_number
      AND fr.deleted_at IS NULL
      AND nullif(fr.closed_at, '') IS NOT NULL
      AND fr.closed_at::timestamptz >= latest.at
    )
    AND NOT EXISTS (
     SELECT 1 FROM task_delivery_result tdr
     WHERE tdr.task_id = rt.id
      AND lower(coalesce(tdr.proof->>'url', '')) = lower(
       'https://' || sqlc.arg(host)::text || '/' || sqlc.arg(repo)::text ||
       CASE WHEN sqlc.arg(provider)::text = 'gitlab' THEN '/-/merge_requests/' ELSE '/pull/' END ||
       rep.rep_number::text
      )
      AND coalesce(tdr.proof->>'stage', '') IN ('merged', 'releasing', 'installing', 'installed')
    )
  )
)::boolean;

-- name: TaskPublishingStatusReceipts :many
-- Use the same indexed per-source probe as DeliveryCompletionReceipt. The digest selects
-- candidates and the original source ID and project still have to match.
WITH task_scope AS MATERIALIZED (
 SELECT id, project_id FROM task
 WHERE id=sqlc.arg(task_id)::text AND project_id=ANY(sqlc.arg(project_ids)::text[])
),
-- Keep direct task ownership. Only executions without it can inherit an attached session's task.
-- Resolve both indexed cohorts before filtering execution kinds.
task_executions AS MATERIALIZED (
 SELECT source.id, source.project_id, source.kind, source.tombstoned_at
 FROM task_scope t
 JOIN execution source ON source.task_id=t.id AND source.project_id=t.project_id
 UNION ALL
 SELECT source.id, source.project_id, source.kind, source.tombstoned_at
 FROM task_scope t
 JOIN session s ON s.task_id=t.id AND s.project_id=t.project_id AND s.tombstoned_at IS NULL
 CROSS JOIN LATERAL (
  SELECT e.id, e.project_id, e.kind, e.tombstoned_at, e.task_id
  FROM execution e
  WHERE e.session_id=s.id AND e.project_id=t.project_id
  -- Keep the index probe tied to a session before filtering unbound executions.
  OFFSET 0
 ) source
 WHERE source.task_id IS NULL
), receipts AS MATERIALIZED (
 SELECT a.at, a.value, a.field, a.target, a.project_id, a.publishing_target, a.publishing_number
 FROM task_executions source
 CROSS JOIN LATERAL (
  SELECT a.at, a.value, a.field, a.target, a.project_id, a.publishing_target, a.publishing_number
  FROM audit_log a
  WHERE a.publishing_receipt_source_key=md5(source.id) AND a.project_id=source.project_id
    AND a.target LIKE 'publishing:%'
    AND a.field IN ('publish_draft','republish_draft','status','mark_ready','request_merge','record_code_review')
  OFFSET 0
 ) a
 WHERE source.kind='agent_run' AND source.tombstoned_at IS NULL
   AND a.value->>'sourceExecutionId'=source.id AND a.value->>'projectId'=source.project_id
   AND coalesce(a.value->>'error','')='' AND upper(a.value->>'state') IN ('OPEN','MERGED')
)
SELECT a.at, a.value, a.field,
 EXISTS (SELECT FROM audit_log m
  WHERE m.project_id=a.project_id AND m.publishing_target=a.publishing_target AND m.publishing_number=a.publishing_number
    AND m.target=a.target AND m.field='publish_draft_time_unknown' AND m.value=a.value)::boolean AS time_unknown,
 EXISTS (SELECT FROM audit_log m
  WHERE m.project_id=a.project_id AND m.publishing_target=a.publishing_target AND m.publishing_number=a.publishing_number
    AND m.target=a.target AND m.field='publish_draft_superseded' AND m.value=a.value)::boolean AS superseded
FROM receipts a;

-- name: ColdLinkedPublishingReceiptSeeds :many
-- Keep the project, repository and request number in the index probe. Resolve a
-- live task through the exact source execution only after selecting that identity.
-- A new cancellation can move the observation threshold for an older queue
-- receipt. Use the cutoff to qualify whole identities before selecting seeds.
WITH candidates AS MATERIALIZED (
 SELECT (k.value->>'project_id')::text AS project_id, (k.value->>'forge_host')::text AS forge_host,
        (k.value->>'repo')::text AS repo, (k.value->>'number')::text AS number,
        (k.value->>'after_at')::timestamptz AS after_at
 FROM jsonb_array_elements(sqlc.arg(identities)::jsonb) AS k(value)
), possibly_changed AS MATERIALIZED (
 SELECT k.* FROM candidates k
 WHERE k.after_at='0001-01-01T00:00:00Z'::timestamptz OR EXISTS (
  SELECT FROM audit_log a
  WHERE a.project_id=k.project_id AND a.publishing_target=lower('publishing:' || k.repo)
    AND a.publishing_number=k.number AND a.at>=k.after_at
    AND a.field IN ('publish_draft','republish_draft','status','mark_ready','request_merge','record_code_review','cancel_merge_request')
    AND a.value->>'provider'='gitlab' AND lower(a.value->>'host')=k.forge_host
 )
), receipts AS MATERIALIZED (
 SELECT k.project_id, a.at, a.value, a.field, a.target, a.publishing_target, a.publishing_number,
        nullif(a.value->>'sourceExecutionId','') AS source_id
 FROM possibly_changed k
 CROSS JOIN LATERAL (
  SELECT a.at, a.value, a.field, a.target, a.publishing_target, a.publishing_number
  FROM audit_log a
  WHERE a.project_id=k.project_id AND a.publishing_target=lower('publishing:' || k.repo)
    AND a.publishing_number=k.number
    AND a.field IN ('publish_draft','republish_draft','status','mark_ready','request_merge','record_code_review')
  OFFSET 0
 ) a
 WHERE a.value->>'projectId'=k.project_id AND a.value->>'provider'='gitlab'
   AND lower(a.value->>'host')=k.forge_host AND lower(a.value->>'repo')=k.repo
   AND coalesce(a.value->>'error','')='' AND upper(a.value->>'state') IN ('OPEN','MERGED')
), receipt_sources AS MATERIALIZED (
 SELECT DISTINCT a.project_id, a.source_id FROM receipts a WHERE a.source_id IS NOT NULL
), source_bindings AS MATERIALIZED (
 SELECT a.project_id, a.source_id, coalesce(e.task_id,s.task_id)::text AS task_id
 FROM receipt_sources a
 CROSS JOIN LATERAL (
  SELECT e.project_id, e.task_id, e.session_id, e.kind, e.tombstoned_at
  FROM execution e WHERE e.id=a.source_id OFFSET 0
 ) e
 LEFT JOIN LATERAL (
  SELECT s.project_id, s.task_id, s.tombstoned_at
  FROM session s WHERE s.id=e.session_id AND e.task_id IS NULL OFFSET 0
 ) s ON s.project_id=e.project_id AND s.tombstoned_at IS NULL
 WHERE e.project_id=a.project_id AND e.kind='agent_run' AND e.tombstoned_at IS NULL
), source_tasks AS MATERIALIZED (
 SELECT a.project_id, a.source_id, t.id AS task_id
 FROM source_bindings a
 CROSS JOIN LATERAL (
  SELECT t.id, t.project_id, t.tombstoned_at
  FROM task t WHERE t.id=a.task_id OFFSET 0
 ) t
 WHERE t.project_id=a.project_id AND t.tombstoned_at IS NULL
), source_task_lookup AS MATERIALIZED (
 -- The execution primary key identifies a single binding. Preserve its project
 -- and check it again when looking up a receipt, without joining every pair.
 SELECT jsonb_object_agg(source_id, jsonb_build_array(project_id,task_id)) AS paths
 FROM source_tasks
)
SELECT a.at, a.value, a.field, (lookup.path->>1)::text AS task_id,
 EXISTS (SELECT FROM audit_log m
  WHERE m.project_id=a.project_id AND m.publishing_target=a.publishing_target AND m.publishing_number=a.publishing_number
    AND m.target=a.target AND m.field='publish_draft_time_unknown' AND m.value=a.value)::boolean AS time_unknown,
 EXISTS (SELECT FROM audit_log m
  WHERE m.project_id=a.project_id AND m.publishing_target=a.publishing_target AND m.publishing_number=a.publishing_number
    AND m.target=a.target AND m.field='publish_draft_superseded' AND m.value=a.value)::boolean AS superseded
FROM receipts a CROSS JOIN source_task_lookup m
CROSS JOIN LATERAL (SELECT m.paths->a.source_id AS path OFFSET 0) lookup
WHERE lookup.path->>0=a.project_id;

-- name: DeliveryNewestReview :one
-- The branch's newest passing review record.
SELECT value FROM audit_log
WHERE project_id = sqlc.arg(project_id)::text AND split_part(target, ':', 1) = 'forge' AND field = 'code-review'
 AND lower(value->>'repo') = lower(sqlc.arg(repo)::text) AND value->>'branch' = sqlc.arg(branch)::text
 AND value->>'host' = sqlc.arg(host)::text AND value->>'provider' = sqlc.arg(provider)::text
ORDER BY seq DESC LIMIT 1;

-- name: PublishingMergedChanges :many
-- The merges Delivery retained for these pull requests, each with its project: its history of Fleet's repository and
-- each task's delivery proof.
SELECT p.project_id::text AS project_id, coalesce(p.payload->>'url','')::text AS url,
  coalesce(p.payload->>'headSha','')::text AS head_sha, coalesce(p.payload->>'merged','')::text AS merged_at
FROM delivery_pr p
WHERE p.project_id=ANY(sqlc.arg(project_ids)::text[]) AND p.number=ANY(sqlc.arg(numbers)::bigint[])
  AND p.payload->>'url'=ANY(sqlc.arg(urls)::text[]) AND p.payload->>'merged'<>'' AND p.tombstoned_at IS NULL
UNION ALL
SELECT coalesce(d.project_id,'')::text, coalesce(d.proof->>'url','')::text, coalesce(d.proof->>'headSha','')::text,
  coalesce(d.proof->>'mergedAt','')::text
FROM task_delivery_result d
WHERE d.project_id=ANY(sqlc.arg(project_ids)::text[]) AND d.proof->>'url'=ANY(sqlc.arg(urls)::text[])
  AND d.proof->>'mergedAt'<>'';
