-- Delivery (delivery.go, delivery_history.go): the status pass's state and samples, and the history's records (pull
-- requests, merge-queue runs, releases, baselines, the check), settings and pass state. An equal record is not written
-- again, so the change stream (kind delivery) carries only real changes.

-- name: DeliveryPrPut :exec
INSERT INTO delivery_pr(id, payload, project_id, number) VALUES (@id, @payload::jsonb, @project_id, @number)
ON CONFLICT (id) DO UPDATE SET payload = EXCLUDED.payload, updated_at = now() WHERE delivery_pr.payload IS DISTINCT FROM EXCLUDED.payload;

-- name: DeliveryRunPut :exec
INSERT INTO delivery_run(id, payload, project_id, run_id) VALUES (@id, @payload::jsonb, @project_id, @run_id)
ON CONFLICT (id) DO UPDATE SET payload = EXCLUDED.payload, updated_at = now() WHERE delivery_run.payload IS DISTINCT FROM EXCLUDED.payload;

-- name: DeliveryReleasePut :exec
INSERT INTO delivery_release(id, payload, project_id, tag) VALUES (@id, @payload::jsonb, @project_id, @tag)
ON CONFLICT (id) DO UPDATE SET payload = EXCLUDED.payload, updated_at = now() WHERE delivery_release.payload IS DISTINCT FROM EXCLUDED.payload;

-- name: DeliveryBaselinePut :exec
INSERT INTO delivery_baseline(id, payload, project_id, name) VALUES (@id, @payload::jsonb, @project_id, @name)
ON CONFLICT (id) DO UPDATE SET payload = EXCLUDED.payload, updated_at = now() WHERE delivery_baseline.payload IS DISTINCT FROM EXCLUDED.payload;

-- name: DeliveryCheckPut :exec
INSERT INTO delivery_check(id, payload, project_id) VALUES (@id, @payload::jsonb, @project_id)
ON CONFLICT (id) DO UPDATE SET payload = EXCLUDED.payload, updated_at = now() WHERE delivery_check.payload IS DISTINCT FROM EXCLUDED.payload;

-- name: DeliveryPrPayloads :many
SELECT payload FROM delivery_pr WHERE project_id = @project_id ORDER BY id;

-- name: DeliveryRunPayloads :many
SELECT payload FROM delivery_run WHERE project_id = @project_id ORDER BY id;

-- name: LiveDeliveryPrPayloads :many
SELECT payload FROM delivery_pr
WHERE project_id = @project_id AND greatest(payload->>'merged', payload->>'released',
  payload->'installed'->>'coordinator', payload->>'uiOnSite') >= @since::text
ORDER BY id;

-- name: LiveDeliveryRunPayloads :many
SELECT payload FROM delivery_run WHERE project_id = @project_id AND payload->>'completed' >= @since::text ORDER BY id;

-- name: DeliveryReleasePayloads :many
SELECT payload FROM delivery_release ORDER BY id;

-- name: DeliveryReplacementPublications :many
-- Rank successful publications before looking at the provider's observed changes.
-- Start from unaccepted open tasks and join audit_log through the leakproof
-- publishing_receipt_source_key index so RLS never scans historical publications.
-- Every publication receipt names its sourceExecutionId.
-- A latest publication that Fleet retired afterwards (a review replan closes it) is no longer current:
-- the task's next writer opens a new request, which the observer must be free to link.
-- The same holds once a person took the task to finish outside Fleet and its result destination is one exact GitHub
-- pull request: Fleet does not publish the final head then, and the named request keeps an older merge from counting.
WITH open_tasks AS MATERIALIZED (
 SELECT t.id, t.project_id, t.result_destination
 FROM task t
 WHERE t.state IN ('queued','in_progress','waiting','paused')
  AND t.accepted_at IS NULL AND t.tombstoned_at IS NULL
  AND (coalesce(cardinality(@project_ids::text[]),0)=0 OR t.project_id=ANY(@project_ids::text[]))
), open_execs AS MATERIALIZED (
 SELECT e.id AS execution_id, md5(e.id) AS receipt_key, t.id AS task_id, t.project_id, t.result_destination
 FROM open_tasks t
 JOIN execution e ON e.task_id=t.id AND e.project_id=t.project_id AND e.tombstoned_at IS NULL
 UNION
 SELECT e.id AS execution_id, md5(e.id) AS receipt_key, t.id AS task_id, t.project_id, t.result_destination
 FROM open_tasks t
 JOIN session s ON s.task_id=t.id AND s.project_id=t.project_id AND s.tombstoned_at IS NULL
 JOIN execution e ON e.session_id=s.id AND e.task_id IS NULL AND e.project_id=t.project_id AND e.tombstoned_at IS NULL
), matched_drafts AS (
 SELECT a.project_id, a.target, a.value, a.at, a.seq, e.task_id, e.result_destination
 FROM open_execs e
 CROSS JOIN LATERAL (
  SELECT a.project_id, a.target, a.value, a.at, a.seq
  FROM audit_log a
  WHERE a.publishing_receipt_source_key=e.receipt_key AND a.project_id=e.project_id
   AND a.target LIKE 'publishing:%' AND a.field IN ('publish_draft','republish_draft')
  -- One index probe per run. As a plain join, each call read every receipt in the index.
  OFFSET 0
 ) a
 WHERE coalesce(nullif(a.value->>'sourceExecutionId',''),a.value->>'executionId')=e.execution_id
  AND coalesce(a.value->>'outcome','completed')='completed' AND coalesce(a.value->>'error','')=''
  AND coalesce((a.value->>'number')::bigint,0)>0
  AND a.value->>'headSha' ~* '^[0-9a-f]{40}$' AND a.value->>'host'<>''
), publications AS (
 SELECT a.task_id::text AS task_id,
  split_part(a.target,':',2)::text AS repo, (a.value->>'host')::text AS host,
  (a.value->>'number')::bigint AS number, (a.value->>'headSha')::text AS head_sha,
  coalesce(a.value->>'branch','')::text AS branch, a.project_id, a.result_destination,
  coalesce(CASE WHEN pg_input_is_valid(a.value#>>'{result,observedAt}','timestamp with time zone')
    THEN (a.value#>>'{result,observedAt}')::timestamptz END,a.at) AS published_at,
  row_number() OVER (PARTITION BY a.task_id ORDER BY coalesce(
   CASE WHEN pg_input_is_valid(a.value#>>'{result,observedAt}','timestamp with time zone')
    THEN (a.value#>>'{result,observedAt}')::timestamptz END,a.at) DESC,a.seq DESC) AS latest,
  count(*) OVER (PARTITION BY a.task_id) AS total
 FROM matched_drafts a
)
SELECT p.task_id,p.repo,p.host,p.number,p.head_sha,p.branch FROM publications p WHERE p.latest=1 AND p.total>1
 AND NOT EXISTS (SELECT 1 FROM forge_retirement r
  WHERE r.project_id=p.project_id AND lower(r.forge_host)=lower(p.host) AND lower(r.repo)=lower(p.repo)
   AND r.request_number=p.number AND r.deleted_at IS NULL AND r.state IN ('closed','done')
   AND pg_input_is_valid(r.closed_at,'timestamp with time zone') AND r.closed_at::timestamptz>=p.published_at)
 AND NOT (coalesce(p.result_destination,'') ~* '^\s*https://github\.com/[^/\s]+/[^/\s]+/pull/[0-9]+\s*$' AND EXISTS (SELECT 1 FROM audit_log o
  WHERE o.target=(SELECT 'task:'||p.task_id) AND o.field='review-replan-finish-outside' AND o.at>=p.published_at));

-- name: DeliveryTaskMergeHistory :many
-- Fleet's history outlives the recent closed-PR read. Select historical merges named
-- by a waiting task, its retained proof, an exact-head review or the replacement publication.
-- Only a selected merge looks up its release, by a finished tag that the index serves under row security.
WITH waiting AS (
 SELECT t.id,t.project_id,t.completion_requirements,t.result_destination,d.proof
 FROM task t LEFT JOIN task_delivery_result d ON d.task_id=t.id
 WHERE t.project_id=ANY(sqlc.arg(project_ids)::text[]) AND t.state='waiting'
  AND t.wait_reason IN ('awaiting result','awaiting delivery proof (project delivery observer)','awaiting live-check proof (authorized verification execution)')
  AND t.accepted_at IS NULL AND t.tombstoned_at IS NULL
), refs AS (
 SELECT DISTINCT ON (a.value->>'headSha') a.value->>'headSha' AS head,a.value->>'branch' AS branch
 FROM waiting w JOIN audit_log a ON a.value->>'taskId'=w.id AND a.project_id=w.project_id
 WHERE split_part(a.target,':',1)='forge' AND a.field='code-review' AND a.value->>'repo'='taskqorg/fleet'
 ORDER BY a.value->>'headSha',a.seq DESC
)
SELECT p.payload AS pull, (SELECT r.payload FROM delivery_release r
  WHERE r.tag=(SELECT p.payload->>'release') AND r.project_id=p.project_id AND r.tombstoned_at IS NULL) AS release,
 coalesce(nullif(current_change.branch,''),nullif(a.branch,''),linked.proof->>'branch','')::text AS branch
FROM delivery_pr p
LEFT JOIN refs a ON a.head=p.payload->>'headSha'
LEFT JOIN LATERAL (
 SELECT c.value->>'branch' AS branch FROM jsonb_array_elements(sqlc.arg(replacements)::jsonb) AS c(value)
 WHERE c.value->>'number'=p.number::text AND lower(c.value->>'head')=lower(p.payload->>'headSha')
 LIMIT 1
) current_change ON true
LEFT JOIN LATERAL (
 SELECT w.proof FROM waiting w
 WHERE w.proof->>'url'=p.payload->>'url' AND w.proof->>'headSha'=p.payload->>'headSha'
 LIMIT 1
) linked ON true
WHERE p.project_id='fleet' AND p.tombstoned_at IS NULL AND (
 current_change.branch IS NOT NULL OR a.head IS NOT NULL OR linked.proof IS NOT NULL OR EXISTS (
  SELECT 1 FROM waiting w WHERE
   w.completion_requirements->>'prNumber'=p.number::text
   OR w.completion_requirements->>'pullRequest' IN (p.number::text,'#'||p.number::text)
   OR strpos(lower(w.completion_requirements->>'prUrl'),lower(p.payload->>'url'))>0
   OR strpos(lower(w.completion_requirements->>'pullRequest'),lower(p.payload->>'url'))>0
   OR strpos(lower(w.completion_requirements->>'prUrl'),'taskqorg/fleet#'||p.number::text)>0
   OR strpos(lower(w.completion_requirements->>'pullRequest'),'taskqorg/fleet#'||p.number::text)>0
   OR strpos(lower(w.result_destination),lower(p.payload->>'url'))>0
   OR strpos(lower(w.result_destination),'taskqorg/fleet#'||p.number::text)>0
 )
);

-- name: DeliveryBaselinePayloads :many
SELECT payload FROM delivery_baseline ORDER BY id;

-- name: DeliveryCheckPayload :one
SELECT payload FROM delivery_check LIMIT 1;

-- name: DeliveryUIReleasePayloads :many
-- The UI-only releases the history recorded (deliveryPass).
SELECT payload FROM delivery_release WHERE tag LIKE 'ui-%';

-- name: DeliveryHistoryState :one
SELECT coalesce(backfilled_from, '')::text AS backfilled_from, backfilled, coalesce(through, '')::text AS through,
  coalesce(pulls_updated, '')::text AS pulls_updated, coalesce(installs_from, '')::text AS installs_from,
  coalesce(refreshed_at, '')::text AS refreshed_at, coalesce(problem, '')::text AS problem,
  coalesce(checked_release, '')::text AS checked_release, coalesce(checked_at, '')::text AS checked_at
FROM delivery_history_state LIMIT 1;

-- name: LiveDeliveryHistoryCoverage :one
SELECT coalesce(backfilled_from, '')::text AS backfilled_from, coalesce(installs_from, '')::text AS installs_from,
  coalesce(refreshed_at, '')::text AS refreshed_at, coalesce(problem, '')::text AS problem
FROM delivery_history_state WHERE project_id = @project_id AND id = 'delivery-history';

-- name: DeliveryUISeen :many
SELECT version, seen_at FROM delivery_ui_seen;

-- name: DeliveryRunReads :many
SELECT payload, attempts, coalesce(last_error, '')::text AS last_error FROM delivery_run_read ORDER BY run_id;

-- name: DeliveryPrRetries :many
SELECT number, attempts, next_attempt_at, coalesce(last_error, '')::text AS last_error FROM delivery_pr
WHERE attempts > 0 OR next_attempt_at IS NOT NULL OR last_error IS NOT NULL;

-- name: DeliveryHistoryStateSave :exec
INSERT INTO delivery_history_state(id, backfilled_from, backfilled, through, pulls_updated, installs_from, refreshed_at, problem,
  checked_release, checked_at, project_id)
VALUES ('delivery-history', nullif(@backfilled_from::text, ''), @backfilled, nullif(@through::text, ''), nullif(@pulls_updated::text, ''),
  nullif(@installs_from::text, ''), nullif(@refreshed_at::text, ''), nullif(@problem::text, ''), nullif(@checked_release::text, ''),
  nullif(@checked_at::text, ''), @project_id)
ON CONFLICT (id) DO UPDATE SET backfilled_from = EXCLUDED.backfilled_from, backfilled = EXCLUDED.backfilled, through = EXCLUDED.through,
  pulls_updated = EXCLUDED.pulls_updated, installs_from = EXCLUDED.installs_from, refreshed_at = EXCLUDED.refreshed_at,
  problem = EXCLUDED.problem, checked_release = EXCLUDED.checked_release, checked_at = EXCLUDED.checked_at, updated_at = now()
WHERE (delivery_history_state.backfilled_from, delivery_history_state.backfilled, delivery_history_state.through,
  delivery_history_state.pulls_updated, delivery_history_state.installs_from, delivery_history_state.refreshed_at,
  delivery_history_state.problem, delivery_history_state.checked_release, delivery_history_state.checked_at)
  IS DISTINCT FROM (EXCLUDED.backfilled_from, EXCLUDED.backfilled, EXCLUDED.through, EXCLUDED.pulls_updated, EXCLUDED.installs_from,
  EXCLUDED.refreshed_at, EXCLUDED.problem, EXCLUDED.checked_release, EXCLUDED.checked_at);

-- name: DeliverySiteObservations :many
SELECT first_seen, last_seen, covered_from, coordinator_version, ui_version, project_id, tombstoned_at
FROM delivery_site_observation ORDER BY first_seen;

-- name: DeliverySiteLatest :one
SELECT first_seen, last_seen, covered_from, coordinator_version, ui_version, project_id, tombstoned_at
FROM delivery_site_observation WHERE covered_from IS NOT NULL ORDER BY first_seen DESC LIMIT 1;

-- name: DeliverySiteExtend :exec
UPDATE delivery_site_observation SET last_seen = @last_seen WHERE first_seen = @first_seen;

-- name: DeliverySiteStart :exec
INSERT INTO delivery_site_observation(first_seen, last_seen, covered_from, coordinator_version, ui_version, project_id)
VALUES (@first_seen, @first_seen, @covered_from, @coordinator_version, @ui_version, @project_id);

-- name: DeliveryRunReadsKeep :exec
DELETE FROM delivery_run_read WHERE NOT run_id = ANY (@ids::bigint[]);

-- name: DeliveryRunReadsSave :exec
INSERT INTO delivery_run_read(run_id, payload, attempts, next_attempt_at, last_error, project_id)
SELECT DISTINCT ON (x.i) x.i, x.p, x.t, now(), nullif(x.e, ''), @project_id
FROM jsonb_to_recordset(@reads::jsonb) AS x(i bigint, p jsonb, t int, e text) ORDER BY x.i
ON CONFLICT (run_id) DO UPDATE SET payload = EXCLUDED.payload, attempts = EXCLUDED.attempts, next_attempt_at = EXCLUDED.next_attempt_at,
  last_error = EXCLUDED.last_error
WHERE (delivery_run_read.payload, delivery_run_read.attempts, delivery_run_read.last_error)
  IS DISTINCT FROM (EXCLUDED.payload, EXCLUDED.attempts, EXCLUDED.last_error);

-- name: DeliveryPrRetrySave :exec
-- The PR CI lookup state on the stored pull requests (prs: n, a, t as RFC 3339 or '' for none, e); a pull request left out is reset.
UPDATE delivery_pr p SET attempts = coalesce(x.a, 0), next_attempt_at = nullif(x.t, '')::timestamptz, last_error = nullif(x.e, '')
FROM delivery_pr o LEFT JOIN jsonb_to_recordset(@prs::jsonb) AS x(n bigint, a int, t text, e text) ON x.n = o.number
WHERE p.id = o.id AND (x.n IS NOT NULL OR o.attempts <> 0 OR o.next_attempt_at IS NOT NULL OR o.last_error IS NOT NULL)
  AND (p.attempts, p.next_attempt_at, p.last_error) IS DISTINCT FROM (coalesce(x.a, 0), nullif(x.t, '')::timestamptz, nullif(x.e, ''));

-- name: DeliverySettingsGet :one
SELECT ratio, min_samples, min_delta_ms, baseline FROM delivery_settings LIMIT 1;

-- name: DeliverySettingsPut :exec
INSERT INTO delivery_settings(id, ratio, min_samples, min_delta_ms, baseline, project_id)
VALUES ('delivery-settings', @ratio, @min_samples, @min_delta_ms, @baseline, @project_id)
ON CONFLICT (id) DO UPDATE SET ratio = EXCLUDED.ratio, min_samples = EXCLUDED.min_samples, min_delta_ms = EXCLUDED.min_delta_ms,
  baseline = EXCLUDED.baseline, updated_at = now();

-- name: DeliveryBaselineDelete :exec
DELETE FROM delivery_baseline WHERE name = @name;

-- name: DeliveryBaselineExists :one
SELECT EXISTS (SELECT 1 FROM delivery_baseline WHERE name = @name);

-- name: DeliveryProblemRefresh :exec
-- An open regression problem shows the latest numbers and range, not those of the check that opened it.
UPDATE problem SET text = @text, data = data || @data::jsonb WHERE cause = @cause AND state = 'open' AND text <> @text;

-- name: DeliveryStatePut :exec
INSERT INTO delivery_state(id, project_id, refreshed_at) VALUES (@id, @project_id, @refreshed_at)
ON CONFLICT (id) DO UPDATE SET refreshed_at = EXCLUDED.refreshed_at, updated_at = now();

-- name: DeliverySampleAdd :exec
INSERT INTO delivery_sample(project_id, repo, at, payload) VALUES (@project_id, @repo, @at, @payload::jsonb);

-- name: DeliverySampleChecks :many
-- The hours of finished checks (runners_ci.go), read once at a coordinator start.
SELECT at, payload FROM delivery_sample WHERE project_id = @project_id AND at >= @since AND payload ? 'checks' ORDER BY at, seq;

-- name: DeliverySamplePrune :exec
DELETE FROM delivery_sample WHERE at < now() - interval '7 days';

-- name: DeliverySamples :many
SELECT project_id, repo, at, payload FROM delivery_sample WHERE at >= @since ORDER BY at, seq;

-- name: DeliveryHostsSeen :many
-- Every host's observation as the delivery reads it: last seen (ms, 0 when never), executor version and update.
SELECT id, coalesce((extract(epoch FROM last_seen_at) * 1000)::bigint, 0)::float8 AS last_seen_ms,
  (CASE WHEN jsonb_typeof(payload->'version') = 'string' THEN payload->>'version' ELSE '' END)::text AS version,
  (payload->'update')::jsonb AS update
FROM host_observation ORDER BY seq;

-- name: DeliverySessionTasks :many
-- The task of each named session that has one: a pull request from a session branch is that task's.
SELECT id, task_id::text AS task_id FROM session WHERE id = ANY(@ids::text[]) AND task_id IS NOT NULL;

-- name: DeliverySourceTasks :many
-- The session and task (its own, else its session's) of each named source execution of a publishing record.
SELECT e.id, coalesce(e.session_id, '')::text AS session_id, coalesce(e.task_id, s.task_id)::text AS task_id
FROM execution e LEFT JOIN session s ON s.id = e.session_id
WHERE e.id = ANY(@ids::text[]) AND coalesce(e.task_id, s.task_id) IS NOT NULL;

-- name: DeliveryParkedTasks :many
-- Use the latest successful publication for the exact observed change. A newer
-- publication to another head, even by the same task, invalidates the older link.
-- Materialize the lookup keys so the audit_log RLS policy permits index
-- conditions on publishing_target and publishing_number.
WITH revisions AS MATERIALIZED (
  SELECT (v->>'ordinal')::integer AS ordinal, (v->'projects')::jsonb AS projects, v->>'provider' AS provider,
    v->>'host' AS host, lower('publishing:' || (v->>'repo')) AS target, v->>'number' AS number,
    v->>'branch' AS branch, v->>'head' AS head
  FROM jsonb_array_elements(sqlc.arg(changes)::jsonb) AS changes(v)
), publications AS MATERIALIZED (
  -- Resolve the JSON execution key before the RLS-protected primary-key join.
  SELECT observed.ordinal, published.project_id, published.value->>'sourceExecutionId' AS execution_id
  FROM revisions observed
  JOIN LATERAL (
    SELECT a.value, a.project_id FROM audit_log a
    WHERE a.project_id = ANY(ARRAY(SELECT jsonb_array_elements_text(observed.projects)))
      AND a.publishing_target = observed.target
      AND a.publishing_number = observed.number
      AND a.value->>'provider' = observed.provider AND lower(a.value->>'host') = lower(observed.host)
      AND a.field IN ('publish_draft', 'republish_draft')
      AND coalesce(a.value->>'outcome', 'completed') = 'completed'
      AND coalesce(a.value->>'error', '') = ''
    ORDER BY a.at DESC, a.seq DESC LIMIT 1
  ) published ON published.value->>'headSha' = observed.head AND published.value->>'branch' = observed.branch
)
SELECT published.ordinal::integer AS observed_ordinal, t.state
FROM publications published
JOIN execution e ON e.id = published.execution_id AND e.project_id = published.project_id
LEFT JOIN session s ON s.id = e.session_id AND s.project_id = published.project_id
JOIN task t ON t.id = coalesce(e.task_id, s.task_id) AND t.project_id = published.project_id
WHERE t.tombstoned_at IS NULL AND t.state IN ('failed', 'cancelled');

-- name: DeliverySnapshotPut :exec
-- The pass's last state (deliverySnapshot), kept across restarts.
INSERT INTO delivery_snapshot(id, state) VALUES ('last', @state) ON CONFLICT (id) DO UPDATE SET state = EXCLUDED.state, updated_at = now();

-- name: DeliverySnapshotGet :one
SELECT state FROM delivery_snapshot WHERE id = 'last';

-- name: DeliverySnapshotRepos :one
-- Replaying task delivery only needs repository observations, without the chart history.
SELECT (state->'repos')::jsonb FROM delivery_snapshot WHERE id = 'last';

-- name: RecordSessionMerges :exec
-- Merge evidence only changes when a newer verified merge matches this project's session.
WITH incoming AS (
  SELECT s.id, s.project_id, jsonb_object_agg(x.branch, jsonb_build_object('head', x.head, 'at', x.at)) AS merges
  FROM jsonb_to_recordset(@merges::jsonb) AS x(project text, session text, branch text, head text, at timestamptz)
  JOIN session s ON s.id = x.session AND s.project_id = x.project
  WHERE s.tombstoned_at IS NULL AND
    (s.payload->'cleanupMerge'->x.branch->>'at' IS NULL OR (s.payload->'cleanupMerge'->x.branch->>'at')::timestamptz < x.at)
  GROUP BY s.id, s.project_id
)
UPDATE session s
SET payload = jsonb_set(s.payload, '{cleanupMerge}', coalesce(s.payload->'cleanupMerge', '{}'::jsonb) || incoming.merges)
FROM incoming WHERE s.id = incoming.id AND s.project_id = incoming.project_id;

-- name: DeliveryCleanupBackfillRecorded :one
SELECT EXISTS(SELECT 1 FROM delivery_snapshot WHERE id = 'cleanup-merges-v1');

-- name: DeliveryCleanupBackfillPut :exec
INSERT INTO delivery_snapshot(id, state) VALUES ('cleanup-merges-v1', '{}'::jsonb) ON CONFLICT DO NOTHING;

-- name: DeliveryStageChange :exec
WITH recorded AS (
 INSERT INTO change(kind, id, project_id, op, delivery_watch_stage)
 VALUES ('delivery', @id, @project_id, 'I', @delivery_watch_stage)
 RETURNING seq
)
SELECT fleet_enqueue_wake('fleet_change', '') FROM recorded;

-- name: UnreleasedMerges :many
-- The recorded merges that no release contains, oldest first, each with the task whose execution made its newest receipt
-- (as PublishedChangeTask). Extract the source before the join so RLS allows an indexed lookup on execution.id.
WITH waiting AS MATERIALIZED (
 SELECT number, payload->>'merged' AS merged, coalesce(payload->>'atOnce', '') = 'true' AS at_once
 FROM delivery_pr
 WHERE project_id = @project_id::text AND coalesce(payload->>'release', '') = '' AND coalesce(payload->>'merged', '') <> ''
), receipts AS MATERIALIZED (
 SELECT a.seq, a.publishing_number, coalesce(nullif(a.value->>'sourceExecutionId', ''), a.value->>'executionId') AS source_id
 FROM audit_log a
 WHERE a.project_id = @project_id::text AND a.publishing_target = lower(@target::text)
   AND a.publishing_number = ANY(ARRAY(SELECT number::text FROM waiting))
   AND a.field IN ('publish_draft', 'republish_draft', 'mark_ready', 'request_merge') AND coalesce(a.value->>'error', '') = ''
), links AS (
 SELECT DISTINCT ON (r.publishing_number) r.publishing_number, coalesce(e.task_id, s.task_id) AS task_id
 FROM receipts r JOIN execution e ON e.id = r.source_id LEFT JOIN session s ON s.id = e.session_id
 WHERE coalesce(e.task_id, s.task_id) IS NOT NULL
 ORDER BY r.publishing_number, r.seq DESC
)
SELECT w.number, w.merged::text AS merged, w.at_once::boolean AS at_once, coalesce(l.task_id, '')::text AS task_id
FROM waiting w LEFT JOIN links l ON l.publishing_number = w.number::text
ORDER BY merged, w.number;

-- name: LiveDeliveryTaskLinks :many
-- A successful publication of this repository and PR identifies its task through the recorded source execution.
-- Later commits on the same PR keep that identity. Conflicting task associations are not an established link.
-- Resolve the JSON key before the join so RLS allows an execution primary-key lookup.
WITH publications AS MATERIALIZED (
 SELECT a.publishing_number, a.project_id,
   coalesce(nullif(a.value->>'sourceExecutionId',''),a.value->>'executionId') AS execution_id
 FROM audit_log a
 WHERE a.project_id = @project_id::text AND a.publishing_target = @publishing_target::text
   AND a.publishing_number=ANY(@numbers::text[]) AND a.value->>'provider'='github' AND a.value->>'host'='github.com'
   AND a.field IN ('publish_draft','republish_draft') AND coalesce(a.value->>'outcome','completed')='completed'
   AND coalesce(a.value->>'error','')=''
), sources AS (
 SELECT DISTINCT a.publishing_number AS number, coalesce(e.task_id,s.task_id)::text AS task_id
 FROM publications a
 JOIN execution e ON e.id=a.execution_id AND e.project_id=a.project_id AND e.tombstoned_at IS NULL
 LEFT JOIN session s ON s.id=e.session_id AND s.project_id=a.project_id AND s.tombstoned_at IS NULL
 WHERE coalesce(e.task_id,s.task_id) IS NOT NULL
), links AS (
 SELECT number,min(task_id) AS task_id FROM sources GROUP BY number HAVING count(*)=1
)
SELECT links.number::text AS number, t.code::text AS code, t.title
FROM links JOIN task t ON t.id=links.task_id AND t.project_id = @project_id::text AND t.tombstoned_at IS NULL
WHERE t.code IS NOT NULL;
