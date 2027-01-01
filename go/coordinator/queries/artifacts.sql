-- Artifacts, their copies and the stores that hold them (artifacts.go, artifact_routes.go, artifact_states.go;
-- docs/designs/fleet-data-foundation.md §3).

-- name: ArtStores :many
SELECT * FROM store ORDER BY id;

-- name: ArtStoreHost :one
SELECT host_id FROM store WHERE id=$1;

-- name: ArtStoreUpsert :exec
-- Only the own host replaces it: a store of another host is unchanged.
INSERT INTO store(id,host_id,zone,bucket,endpoint,local_endpoint,capacity_bytes,used_bytes,requires_logon,state,observed_at,holder)
VALUES(@id,@host_id,sqlc.narg(zone),@bucket,@endpoint,sqlc.narg(local_endpoint),sqlc.narg(capacity_bytes),sqlc.narg(used_bytes),@requires_logon,'reachable',now(),sqlc.narg(holder))
ON CONFLICT(id) DO UPDATE SET zone=excluded.zone,bucket=excluded.bucket,endpoint=excluded.endpoint,local_endpoint=excluded.local_endpoint,
 capacity_bytes=excluded.capacity_bytes,used_bytes=excluded.used_bytes,requires_logon=excluded.requires_logon,state='reachable',
 observed_at=now(),registered_at=now(),holder=excluded.holder
WHERE store.host_id=excluded.host_id;

-- name: ArtLockNegativeStoreReport :one
SELECT id FROM store WHERE id=sqlc.arg(id) AND host_id=sqlc.arg(host_id) FOR UPDATE;

-- name: ArtStoreObserve :one
-- The report of a host of one store: full when the capacity left falls below its warning; nothing written when nothing
-- changed (the host timestamp only every 30 seconds). Keep it current independently for coordinator rollback.
-- Capture the prior state under the same row lock that serializes this report with a stale sweep.
WITH prior AS (
 SELECT s.id AS store_id, s.state AS previous_state FROM store s
 WHERE s.id= @id AND s.host_id= @host_id AND (
  state IS DISTINCT FROM CASE WHEN NOT sqlc.arg(reachable)::boolean THEN 'unreachable' WHEN free_space_warning_bytes IS NOT NULL AND coalesce(sqlc.narg(capacity)::bigint,capacity_bytes) < free_space_warning_bytes THEN 'full' ELSE 'reachable' END
  OR capacity_bytes IS DISTINCT FROM coalesce(sqlc.narg(capacity)::bigint,capacity_bytes)
  OR used_bytes IS DISTINCT FROM coalesce(sqlc.narg(used)::bigint,used_bytes)
  OR (sqlc.arg(reachable)::boolean AND (s.observed_at IS NULL OR s.observed_at < now() - interval '30 seconds')))
 FOR NO KEY UPDATE
)
UPDATE store SET
 state=CASE WHEN NOT sqlc.arg(reachable)::boolean THEN 'unreachable' WHEN free_space_warning_bytes IS NOT NULL AND coalesce(sqlc.narg(capacity)::bigint,capacity_bytes) < free_space_warning_bytes THEN 'full' ELSE 'reachable' END,
 capacity_bytes=coalesce(sqlc.narg(capacity)::bigint,capacity_bytes),
 used_bytes=coalesce(sqlc.narg(used)::bigint,used_bytes),
 observed_at=CASE WHEN sqlc.arg(reachable)::boolean THEN now() ELSE observed_at END
FROM prior WHERE store.id=prior.store_id
RETURNING prior.previous_state, store.state,
 greatest(store.observed_at, (SELECT o.observed_at FROM store_object_observation o WHERE o.store_id=store.id))::timestamptz AS observed_at;

-- name: ArtStoreObjectObserved :exec
-- The key-share fence permits metadata updates. A transition to unreachable locks the store FOR UPDATE,
-- so object evidence cannot move its last observed time after that transition.
INSERT INTO store_object_observation (store_id, observed_at)
SELECT id, clock_timestamp() FROM store WHERE id=$1 AND state<>'unreachable' FOR KEY SHARE
ON CONFLICT (store_id) DO UPDATE
SET observed_at=greatest(store_object_observation.observed_at, excluded.observed_at);

-- name: ArtStoreLockState :one
SELECT state, capacity_bytes FROM store WHERE id=$1 FOR UPDATE;

-- name: ArtStoreMove :exec
UPDATE store SET
 free_space_warning_bytes=CASE WHEN sqlc.arg(set_warning)::boolean THEN sqlc.narg(bytes)::bigint ELSE free_space_warning_bytes END,
 state= @state
WHERE id= @id;

-- name: ArtLockStaleStores :many
-- Lock likely stale stores in a stable order before taking a fresh snapshot of their observations.
SELECT s.id FROM store s JOIN store_freshness f ON f.store_id=s.id
WHERE s.state<>'unreachable'
 AND (f.observed_at IS NULL OR f.observed_at < now() - sqlc.arg(unseen_ms)::bigint * interval '1 millisecond')
ORDER BY s.id FOR UPDATE OF s;

-- name: ArtStoresSweep :many
-- Recheck only the stores fenced by ArtLockStaleStores in this transaction.
WITH prior AS (
 SELECT s.id AS store_id, s.state AS previous_state, f.observed_at
 FROM store s JOIN store_freshness f ON f.store_id=s.id
 WHERE s.id=ANY(sqlc.arg(store_ids)::text[]) AND s.state<>'unreachable'
  AND (f.observed_at IS NULL OR f.observed_at < now() - sqlc.arg(unseen_ms)::bigint * interval '1 millisecond')
)
UPDATE store SET state='unreachable' FROM prior WHERE store.id=prior.store_id
RETURNING store.id, store.host_id, prior.previous_state, store.state, prior.observed_at;

-- name: ArtByID :one
-- A deleted artifact is unknown, whoever asks.
SELECT * FROM artifact WHERE (id=$1 OR legacy_id=$1) AND tombstoned_at IS NULL ORDER BY (id=$1) DESC LIMIT 1;

-- name: ArtByCode :one
-- A live artifact by its current or superseded R- entity code, under the caller's row-level security.
SELECT a.* FROM entity_code e
JOIN artifact a ON e.type='R' AND a.id=e.entity_id
WHERE e.code=$1 AND a.tombstoned_at IS NULL AND a.code IS NOT NULL
  AND (e.code=a.code OR e.superseded_by IS NOT NULL)
LIMIT 1;

-- name: LastAppPackBase :one
SELECT a.id, a.name, e.id AS execution_id
FROM artifact a JOIN execution e ON a.execution_id=e.id
WHERE a.project_id='fleet' AND a.task_id=sqlc.arg(task_id) AND e.session_id=sqlc.arg(session_id)
  AND coalesce(e.data->'dispatch'->>'workspaceKey','')=sqlc.arg(workspace_key)::text
  AND a.state='stored' AND a.tombstoned_at IS NULL AND e.tombstoned_at IS NULL
  AND a.role='diagnostic' AND a.media_type=sqlc.arg(media_type) AND a.name ~ '^publishing-[0-9a-f]{40}\.pack$'
  AND EXISTS (SELECT 1 FROM artifact_copy c WHERE c.artifact_id=a.id AND c.state='verified')
ORDER BY a.seq DESC LIMIT 1;

-- name: ArtReservation :one
SELECT state, execution_id, content_hash, size, role FROM artifact WHERE id=$1;

-- name: ArtLiveCopyStore :one
SELECT store_id FROM artifact_copy WHERE artifact_id=$1 AND state IN ('pending','copying','verified') ORDER BY state LIMIT 1;

-- name: ArtPurged :one
SELECT EXISTS (SELECT 1 FROM purged_hash WHERE project_id=$1 AND scope=$2 AND content_hash=$3);

-- name: ArtVerifiedContent :one
-- A verified copy of this content on the store.
SELECT EXISTS (SELECT 1 FROM artifact a JOIN artifact_copy c ON c.artifact_id=a.id
 WHERE a.project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text AND a.scope= @scope AND a.content_hash= @content_hash AND c.store_id= @store_id AND c.state='verified');

-- name: ArtInsert :exec
INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,task_id,required,role,derived_from_artifact_id,previous_artifact_id,state)
VALUES(@id,sqlc.narg(project_id),@scope,@content_hash,@size,@media_type,@name,sqlc.narg(execution_id),sqlc.narg(task_id),@required,@role,sqlc.narg(derived_from_artifact_id),sqlc.narg(previous_artifact_id),@state);

-- name: ArtLockDiagnosticExecution :one
SELECT e.state = 'running' AND e.ended_at IS NULL
 AND c.status IN ('accepted','started')
 AND NOT EXISTS (
  SELECT 1 FROM event v WHERE v.execution_id=e.id AND v.type='process.closed'
   AND NOT v.delta AND v.tombstoned_at IS NULL
 ) AS live
FROM execution e
JOIN command c ON c.execution_id=e.id AND c.session_id=e.session_id AND c.host_id=e.host_id
WHERE e.id = @execution_id AND e.host_id = @host_id AND c.id = @command_id
 AND e.kind='agent_run' AND c.kind IN ('start','input')
 AND e.tombstoned_at IS NULL AND c.tombstoned_at IS NULL
FOR UPDATE OF e;

-- name: ArtRunBlockedDiagnostic :one
SELECT id FROM artifact
WHERE execution_id = @execution_id AND role='blocked-diagnostic'
 AND state='stored' AND deleted_at IS NULL AND tombstoned_at IS NULL
ORDER BY seq LIMIT 1;

-- name: ArtInsertStored :exec
-- An object the coordinator wrote itself for an execution.
INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,task_id,state,summary)
VALUES(@id,sqlc.narg(project_id),@scope,@content_hash,@size,@media_type,@name,@execution_id,sqlc.narg(task_id),'stored',sqlc.narg(summary));

-- name: ArtCopyStateForUpdate :one
SELECT state FROM artifact_copy WHERE artifact_id=$1 AND store_id=$2 FOR UPDATE;

-- name: ArtCopyInsertVerified :exec
INSERT INTO artifact_copy(artifact_id,store_id,project_id,state,verified_at) VALUES(@artifact_id,@store_id,sqlc.narg(project_id),'verified',now());

-- name: ArtCopyInsertPending :exec
INSERT INTO artifact_copy(artifact_id,store_id,project_id,state,upload_id,staging_key,lease_expires_at)
VALUES(@artifact_id,@store_id,sqlc.narg(project_id),'pending',@upload_id,@staging_key,now()+ sqlc.arg(lease_ms)::bigint * interval '1 millisecond');

-- name: ArtCopyWorking :one
-- The copy of the given store, else the one in progress.
SELECT store_id,state,upload_id,staging_key FROM artifact_copy
WHERE artifact_id= @artifact_id AND (store_id=sqlc.narg(store_id)::text OR sqlc.narg(store_id)::text IS NULL AND state IN ('pending','copying')) LIMIT 1;

-- name: ArtCopyLockLeaseExpired :one
-- Locks the copy row; whether its lease has run out (lease expiry re-checks it under this lock).
SELECT coalesce(lease_expires_at < now(), false)::boolean FROM artifact_copy WHERE artifact_id= @artifact_id AND store_id= @store_id FOR UPDATE;

-- name: ArtCopyLock :exec
SELECT 1 FROM artifact_copy WHERE artifact_id= @artifact_id AND store_id= @store_id FOR UPDATE;

-- name: ArtCopyLease :exec
-- A lease renewal; clear_upload ends the multipart upload, keep_later never shortens a lease.
UPDATE artifact_copy SET upload_id=CASE WHEN sqlc.arg(clear_upload)::boolean THEN NULL ELSE upload_id END,
 lease_expires_at=CASE WHEN sqlc.arg(keep_later)::boolean THEN greatest(lease_expires_at,now()+ sqlc.arg(lease_ms)::bigint * interval '1 millisecond') ELSE now()+ sqlc.arg(lease_ms)::bigint * interval '1 millisecond' END
WHERE artifact_id= @artifact_id AND store_id= @store_id;

-- name: ArtCopyRenewUploadLease :execrows
-- Extend the lease of an active multipart upload reservation only while the artifact is live and the exact reservation still matches.
UPDATE artifact_copy
SET lease_expires_at = now() + sqlc.arg(lease_ms)::bigint * interval '1 millisecond'
WHERE artifact_id = @artifact_id
  AND store_id = @store_id
  AND state IN ('pending', 'copying')
  AND upload_id = sqlc.arg(upload_id)::text
  AND staging_key = sqlc.arg(staging_key)::text
  AND EXISTS (SELECT 1 FROM artifact a WHERE a.id = artifact_copy.artifact_id AND a.tombstoned_at IS NULL);

-- name: ArtVerifyFailures :one
-- Count failures of the current staging object within the lease window, including pre-key verifier commands.
SELECT count(*)::int FROM command
WHERE kind='artifact-verify' AND host_id= @host_id AND status='failed' AND updated_at > now() - interval '1 hour'
 AND payload->'payload'->>'artifactId'= sqlc.arg(artifact_id)::text AND payload->'payload'->>'storeId'= sqlc.arg(store_id)::text
 AND coalesce(payload->'payload'->>'stagingKey'= sqlc.arg(staging_key)::text,
  right(split_part(payload->'payload'->>'url', '?', 1), length(sqlc.arg(path_suffix)::text))= sqlc.arg(path_suffix)::text);

-- name: ArtVerifyQueued :one
SELECT (EXISTS (SELECT 1 FROM command WHERE kind='artifact-verify' AND host_id= @host_id AND status IN ('pending','accepted','started')
 AND payload->'payload'->>'artifactId'= sqlc.arg(artifact_id)::text AND payload->'payload'->>'storeId'= sqlc.arg(store_id)::text)
 OR EXISTS (SELECT 1 FROM artifact_verify_work w JOIN artifact_copy c USING (artifact_id, store_id, staging_key)
 WHERE w.artifact_id= @artifact_id AND w.store_id= @store_id))::boolean;

-- name: ArtVerifyWorkAdd :execrows
INSERT INTO artifact_verify_work(id, artifact_id, store_id, staging_key, digest)
VALUES(@id, @artifact_id, @store_id, @staging_key, @digest) ON CONFLICT(artifact_id, store_id, staging_key, digest) DO NOTHING;

-- name: ArtVerifyWorkDue :many
SELECT id, attempts FROM artifact_verify_work
WHERE next_attempt_at <= sqlc.arg(now)::pg_catalog.timestamptz ORDER BY next_attempt_at, id LIMIT sqlc.arg(lim);

-- name: ArtVerifyWorkGet :one
SELECT artifact_id, store_id, staging_key, digest FROM artifact_verify_work WHERE id=$1;

-- name: ArtVerifyWorkDelete :exec
DELETE FROM artifact_verify_work WHERE id=$1;

-- name: ArtCopyReject :exec
-- A failed copy retries after 1 minute doubling, up to the retry window.
UPDATE artifact_copy SET state='failed',last_error= @why,upload_id=NULL,lease_expires_at=NULL,attempts=attempts+1,
 next_attempt_at=now()+least(sqlc.arg(retry_window_ms)::float8,60000*power(2,least(attempts,30))) * interval '1 millisecond'
WHERE artifact_id= @artifact_id AND store_id= @store_id;

-- name: ArtFailUnstored :exec
UPDATE artifact SET state='failed',last_error= @why
WHERE id= @id AND state='pending' AND NOT EXISTS (SELECT 1 FROM artifact_copy WHERE artifact_id= @id AND state='verified');

-- name: ArtCopiesInProgress :many
SELECT store_id,upload_id,staging_key FROM artifact_copy WHERE artifact_id=$1 AND state IN ('pending','copying');

-- name: ArtCopyVerified :exec
UPDATE artifact_copy SET state='verified',verified_at=now(),upload_id=NULL,staging_key=NULL,lease_expires_at=NULL,last_error=NULL
WHERE artifact_id=$1 AND store_id=$2;

-- name: ArtStoredNow :exec
UPDATE artifact SET state='stored',last_error=NULL WHERE id=$1 AND state='pending';

-- name: ArtDeclareRequired :exec
-- The required declaration: on the execution record and on its artifacts of that name.
UPDATE execution SET data=jsonb_set(data,'{requiredArtifacts}',(SELECT coalesce(jsonb_agg(DISTINCT v),'[]')
 FROM jsonb_array_elements_text(coalesce(data->'requiredArtifacts','[]')||to_jsonb(sqlc.arg(name)::text)) v)) WHERE id= @execution_id;

-- name: ArtMarkRequired :exec
UPDATE artifact SET required=true WHERE execution_id= @execution_id AND name= @name AND role<>'blocked-diagnostic';

-- name: ArtOriginals :many
-- Of these artifacts the originals: no thumbnail, no diagnostic.
SELECT id,content_hash FROM artifact WHERE id=ANY(@ids::text[]) AND role='original';

-- name: ArtMarkResult :exec
-- A run's result file carries the run's task, or the task that an outside agent's call named, and one line that names it; a
-- task or a line it already has stays.
UPDATE artifact SET task_id=coalesce(artifact.task_id,sqlc.narg(task_id)::text,
  (SELECT c.data->>'hubTaskId' FROM execution c WHERE c.id=sqlc.narg(parent_execution_id)::text)),summary=coalesce(artifact.summary,sqlc.narg(summary)::text)
WHERE artifact.id= @id;

-- name: ArtReadableStores :many
-- Stores with a verified copy; a store with a purge pending serves nothing.
SELECT c.store_id FROM artifact_copy c WHERE c.artifact_id=$1 AND c.state='verified'
 AND c.store_id NOT IN (SELECT p.store_id FROM artifact_copy p WHERE p.state='purge_pending');

-- name: ArtReadableStoreRows :many
-- Store rows with a verified copy of this artifact; a store with a purge pending serves nothing.
SELECT s.* FROM store s
JOIN artifact_copy c ON c.store_id = s.id
WHERE c.artifact_id = $1 AND c.state = 'verified'
  AND NOT EXISTS (SELECT 1 FROM artifact_copy p WHERE p.state = 'purge_pending' AND p.store_id = c.store_id)
ORDER BY s.id;

-- name: ArtCopyStates :many
SELECT store_id,state FROM artifact_copy WHERE artifact_id=$1 ORDER BY store_id;

-- name: ArtList :many
-- artifact_list: every filter optional; newest first (the seq index serves a page's limit), the caller reverses an
-- unpaged list. Stream ordered page keys by backward index-only scan under RLS before fetching full rows and applying
-- non-indexed filters (media_type, name), stopping at row_limit.
SELECT a.* FROM (
 SELECT id, seq FROM artifact
 WHERE tombstoned_at IS NULL
  AND (sqlc.narg(execution_id)::text IS NULL OR execution_id=sqlc.narg(execution_id)::text)
  AND (sqlc.narg(task_id)::text IS NULL OR task_id=sqlc.narg(task_id)::text)
  AND (sqlc.narg(project_id)::text IS NULL OR project_id=sqlc.narg(project_id)::text)
  AND (sqlc.narg(project_ids)::text[] IS NULL OR project_id=ANY(sqlc.narg(project_ids)::text[]) OR sqlc.arg(project_ids_null)::boolean AND project_id IS NULL)
  AND (sqlc.narg(exclude_ids)::text[] IS NULL OR NOT coalesce(project_id=ANY(sqlc.narg(exclude_ids)::text[]),false))
  AND (NOT sqlc.arg(exclude_null)::boolean OR project_id IS NOT NULL)
  AND (sqlc.narg(states)::text[] IS NULL OR state=ANY(sqlc.narg(states)::text[]))
  AND (sqlc.narg(since)::timestamptz IS NULL OR created_at>=sqlc.narg(since)::timestamptz)
  AND (sqlc.narg(project_like)::text IS NULL OR lower(coalesce(project_id,'')) LIKE sqlc.narg(project_like)::text)
  AND (sqlc.narg(search_state)::text IS NULL OR state=sqlc.narg(search_state)::text)
  AND NOT sqlc.arg(never)::boolean
  AND (NOT sqlc.arg(no_examples)::boolean OR role<>'example')
  AND role<>'diagnostic' AND name !~ '(^|/)mcp-lifecycle-'
  AND (sqlc.narg(before)::bigint IS NULL OR seq<sqlc.narg(before)::bigint)
 ORDER BY seq DESC
 OFFSET 0
) page
JOIN artifact a ON a.id = page.id
WHERE (sqlc.narg(media_type)::text IS NULL OR a.media_type=sqlc.narg(media_type)::text
       OR strpos(sqlc.narg(media_type)::text, ';')=0 AND rtrim(split_part(a.media_type,';',1))=sqlc.narg(media_type)::text)
 AND (sqlc.narg(media_like)::text IS NULL OR a.media_type LIKE sqlc.narg(media_like)::text)
 AND (sqlc.narg(words)::text[] IS NULL OR NOT EXISTS (SELECT 1 FROM unnest(sqlc.narg(words)::text[]) w WHERE NOT lower(a.name) LIKE w))
ORDER BY page.seq DESC
LIMIT sqlc.narg(row_limit)::bigint;

-- name: ArtStateCounts :many
-- Counts per state matching the artifact_list filters without states, before or limit.
SELECT state, count(*)::bigint AS n FROM artifact
WHERE tombstoned_at IS NULL
 AND (sqlc.narg(execution_id)::text IS NULL OR execution_id=sqlc.narg(execution_id)::text)
 AND (sqlc.narg(task_id)::text IS NULL OR task_id=sqlc.narg(task_id)::text)
 AND (sqlc.narg(project_id)::text IS NULL OR project_id=sqlc.narg(project_id)::text)
 AND (sqlc.narg(media_type)::text IS NULL OR media_type=sqlc.narg(media_type)::text
      OR strpos(sqlc.narg(media_type)::text, ';')=0 AND rtrim(split_part(media_type,';',1))=sqlc.narg(media_type)::text)
 AND (sqlc.narg(media_like)::text IS NULL OR media_type LIKE sqlc.narg(media_like)::text)
 AND (sqlc.narg(project_ids)::text[] IS NULL OR project_id=ANY(sqlc.narg(project_ids)::text[]) OR sqlc.arg(project_ids_null)::boolean AND project_id IS NULL)
 AND (sqlc.narg(exclude_ids)::text[] IS NULL OR NOT coalesce(project_id=ANY(sqlc.narg(exclude_ids)::text[]),false))
 AND (NOT sqlc.arg(exclude_null)::boolean OR project_id IS NOT NULL)
 AND (sqlc.narg(since)::timestamptz IS NULL OR created_at>=sqlc.narg(since)::timestamptz)
 AND (sqlc.narg(words)::text[] IS NULL OR NOT EXISTS (SELECT 1 FROM unnest(sqlc.narg(words)::text[]) w WHERE NOT lower(name) LIKE w))
 AND (sqlc.narg(project_like)::text IS NULL OR lower(coalesce(project_id,'')) LIKE sqlc.narg(project_like)::text)
 AND (sqlc.narg(search_state)::text IS NULL OR state=sqlc.narg(search_state)::text)
 AND NOT sqlc.arg(never)::boolean
 AND (NOT sqlc.arg(no_examples)::boolean OR role<>'example')
 AND role<>'diagnostic' AND name !~ '(^|/)mcp-lifecycle-'
GROUP BY state;

-- name: ArtTaskCodes :many
SELECT id,code FROM task WHERE id=ANY(sqlc.arg(ids)::text[]);

-- name: ArtOfContent :many
-- The artifacts of one content hash, in a project and scope when given (a purge).
SELECT * FROM artifact WHERE content_hash= @content_hash
 AND (sqlc.narg(project_id)::text IS NULL OR project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text)
 AND (sqlc.narg(scope)::text IS NULL OR scope=sqlc.narg(scope)::text) ORDER BY seq;

-- name: ArtPurgedInsert :exec
INSERT INTO purged_hash(project_id,scope,content_hash,reason) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING;

-- name: ArtCopiesLive :many
SELECT store_id,staging_key FROM artifact_copy WHERE artifact_id=$1 AND state<>'deleted';

-- name: ArtCopySetState :exec
UPDATE artifact_copy SET state= @state WHERE artifact_id= @artifact_id AND store_id= @store_id;

-- name: ArtMarkDeleted :exec
UPDATE artifact SET state='deleted',deleted_at=now(),deleted_by= @deleted_by WHERE id= @id;

-- name: ArtLeasesExpired :many
SELECT artifact_id,store_id,state,upload_id,staging_key FROM artifact_copy WHERE state IN ('pending','copying') AND lease_expires_at < now();

-- name: ArtExecution :one
-- The execution an artifact belongs to: its host, project, task, experiment and declared required names.
SELECT id, coalesce(host_id,'')::text AS host_id, project_id, task_id, experiment_id,
 coalesce(data->'requiredArtifacts','[]'::jsonb)::jsonb AS required_artifacts,
 coalesce(data->'refusedArtifacts','[]'::jsonb)::jsonb AS refused_artifacts,
 coalesce(data->'siteBinding','null'::jsonb)::jsonb AS site_binding
FROM execution WHERE id=$1;

-- name: ArtTaskArtifactRules :one
SELECT completion_requirements FROM task WHERE id=$1;

-- name: ArtOfExecution :many
-- An execution's originals, oldest first; only stored ones when stored_only.
SELECT * FROM artifact WHERE execution_id= @execution_id AND role='original'
 AND (CASE WHEN sqlc.arg(stored_only)::boolean THEN state='stored' ELSE state<>'deleted' END) ORDER BY seq;

-- name: ArtCommandOf :one
-- A command as a host reads it: its kind, status, host and payload.
SELECT kind, status::text AS status, coalesce(host_id,payload->>'hostId','')::text AS host_id,
 coalesce(payload->'payload','{}'::jsonb)::jsonb AS payload FROM command WHERE id=$1;

-- name: ArtStartPayloads :many
-- The start and script commands of an execution on a host.
SELECT coalesce(payload->'payload','{}'::jsonb)::jsonb AS payload FROM command
WHERE execution_id= @execution_id AND host_id= @host_id AND kind IN ('start','script') ORDER BY seq;

-- name: ArtLimitReadings :many
-- Choose the latest visible usage separately from an active grouped quota stop.
-- Claude reports "allowed" without a percent on most runs. Such a reading keeps the newest percent of the same window,
-- known by its reset time, which older readings gave with some milliseconds of difference.
WITH visible AS (
 SELECT l.*,
  coalesce(l.period IN ('5h-gemini-models', '5h-claude-and-gpt-models') AND l.payload->>'status' = 'rejected', false) AS grouped_rejection
 FROM limit_reading_latest l
), rejection AS (
 SELECT DISTINCT ON (account_id, period) account_id, period, host_id, updated_at, event_seq, payload
 FROM visible WHERE grouped_rejection
 AND CASE WHEN jsonb_typeof(payload->'resetsAt') = 'number'
          THEN (payload->>'resetsAt')::numeric > extract(epoch FROM now()) * 1000 ELSE false END
 ORDER BY account_id, period, (payload->>'resetsAt')::numeric DESC, updated_at DESC, event_seq DESC
), used AS (
 SELECT DISTINCT ON (account_id, period) account_id, period, payload->'pct' AS pct,
  CASE WHEN jsonb_typeof(payload->'resetsAt') = 'number' THEN (payload->>'resetsAt')::numeric END AS resets_at
 FROM visible WHERE NOT grouped_rejection AND jsonb_typeof(payload->'pct') = 'number'
 ORDER BY account_id, period, event_seq DESC
)
SELECT DISTINCT ON (l.account_id, l.period) l.account_id::text AS account_id, l.host_id,
 (CASE WHEN u.pct IS NULL THEN l.payload ELSE l.payload || jsonb_build_object('pct', u.pct) END)::jsonb AS reading,
 l.updated_at, l.event_seq, r.payload AS rejection, r.updated_at AS rejected_at, r.host_id AS rejected_on, r.event_seq AS rejection_seq
FROM visible l LEFT JOIN rejection r ON r.account_id = l.account_id AND r.period = l.period
 LEFT JOIN used u ON u.account_id = l.account_id AND u.period = l.period AND l.payload->>'status' = 'allowed'
  AND jsonb_typeof(l.payload->'pct') IS DISTINCT FROM 'number'
  AND CASE WHEN jsonb_typeof(l.payload->'resetsAt') = 'number'
           THEN abs((l.payload->>'resetsAt')::numeric - u.resets_at) < 60000 ELSE false END
ORDER BY l.account_id, l.period, l.grouped_rejection, l.event_seq DESC;

-- name: ArtStoredAll :many
-- Every stored artifact, for the placement pass (placement.go).
SELECT * FROM artifact WHERE state='stored' ORDER BY seq;

-- name: ArtWorkFacts :many
-- The work facts of a results page (controls/work-facts.md): per run, its harness, its Lab variant and its task's
-- executions so far.
SELECT e.id,e.harness,e.variant,coalesce(d.executions,0)::bigint AS task_attempts FROM execution e LEFT JOIN task_derived d ON d.task_id=e.task_id
WHERE e.id=ANY(@ids::text[]);

-- name: ArtTaskAttempts :many
-- Executions so far of the tasks of a results page whose rows have no run.
SELECT d.task_id,d.executions::bigint AS task_attempts FROM task_derived d WHERE d.task_id=ANY(@ids::text[]);


-- name: ClosedDiagnosticArtifacts :many
-- Placement retries deleting diagnostic bytes after the work that owns them is closed.
SELECT a.id FROM artifact a
LEFT JOIN execution e ON e.id = a.execution_id
LEFT JOIN task t ON t.id = coalesce(a.task_id, e.task_id)
WHERE a.role = 'diagnostic' AND a.state = 'stored' AND a.tombstoned_at IS NULL
  AND NOT (a.media_type = @pack_media_type::text AND starts_with(a.name, 'publishing-') AND right(a.name, 5) = '.pack')
  AND (t.state IN ('completed','failed','cancelled')
       OR (coalesce(a.task_id, e.task_id) IS NULL AND e.state IN ('succeeded','failed','cancelled')
           AND e.observation = 'confirmed'
           AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.status IN ('pending','accepted','started'))
           AND NOT EXISTS (SELECT 1 FROM question q WHERE q.execution_id = e.id AND q.state = 'open')
           AND NOT EXISTS (SELECT 1 FROM artifact pending WHERE pending.execution_id = e.id AND pending.state = 'pending'
                           AND pending.tombstoned_at IS NULL)));

-- name: ClosedPublishingPacks :many
-- The next pack to delete of a completed task in which the newest pack of every writer's history (session and
-- workspace) is a merged head. Only a pack no other one builds on is due, so a failed delete never strands a child.
-- Deleted packs still count, so later calls finish a task. Any unfinished publishing command stops all of it: a
-- close by PR number names no task. Random order: a stuck pack must not block the rest.
WITH pack AS (
 SELECT a.id, a.state, a.seq, a.derived_from_artifact_id AS parent, substr(a.name, 12, 40) AS head,
   coalesce(a.task_id, e.task_id) AS task_id, e.session_id, e.data->'dispatch'->>'workspaceKey' AS workspace
 FROM artifact a LEFT JOIN execution e ON e.id = a.execution_id
 WHERE a.project_id = 'fleet' AND a.role = 'diagnostic' AND a.media_type = @pack_media_type::text
   AND a.name ~ '^publishing-[0-9a-f]{40}\.pack$' AND a.state <> 'failed' AND a.tombstoned_at IS NULL
), history AS (
 SELECT task_id, bool_or(state = 'stored') AS stored,
   (array_agg(head ORDER BY seq DESC))[1] IN (SELECT d.payload->>'headSha' FROM delivery_pr d
     WHERE d.project_id = 'fleet' AND d.payload->>'merged' <> '' AND d.tombstoned_at IS NULL) AS merged
 FROM pack GROUP BY task_id, session_id, workspace
), due AS (
 SELECT h.task_id FROM history h JOIN task t ON t.id = h.task_id AND t.state = 'completed' AND t.tombstoned_at IS NULL
 WHERE NOT EXISTS (SELECT 1 FROM command c WHERE c.kind = 'publishing' AND c.status IN ('pending','accepted','started','unknown'))
 GROUP BY h.task_id HAVING bool_and(h.merged) AND bool_or(h.stored)
)
SELECT p.id FROM pack p WHERE p.state = 'stored' AND p.task_id = ANY(ARRAY(SELECT task_id FROM due))
  -- due is read once into an array and the parents are hashed: joins over these unindexed CTEs compared every pair.
  AND p.id NOT IN (SELECT parent FROM pack WHERE parent IS NOT NULL AND state IN ('pending','stored'))
ORDER BY random() LIMIT 1;

-- name: ArtDesignCaptureBase :one
-- The retained design capture base of a release: a stored Fleet original with the pinned digest and name.
SELECT id FROM artifact WHERE project_id = 'fleet' AND scope = 'prod' AND role = 'original' AND state = 'stored'
  AND deleted_at IS NULL AND content_hash = @content_hash AND name = @name
ORDER BY seq DESC LIMIT 1;

-- name: ArtTaskKeyLock :exec
-- The lock the artifact's task reference takes at commit, taken before the execution row: task before execution.
SELECT 1 FROM task WHERE id=$1 FOR KEY SHARE;

-- name: ArtExecutionRequiredLock :one
SELECT coalesce(data->'requiredArtifacts','[]'::jsonb)::jsonb AS required_artifacts FROM execution WHERE id=$1 FOR UPDATE;
