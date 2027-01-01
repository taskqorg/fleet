-- Hosts and their observations (hosts.go, host_remove.go, host_states.go; migration 78). host_states.go alone moves a
-- host's state after the host is registered.

-- name: HostStateOf :one
SELECT state FROM host WHERE id=$1 FOR UPDATE;

-- name: HostMove :exec
UPDATE host SET state= @state, updated_at=now() WHERE id= @id;

-- name: RemovedHostIDs :many
SELECT host_id FROM host WHERE state='removed' ORDER BY seq;

-- name: HostRemovedByHostID :one
SELECT EXISTS (SELECT 1 FROM host WHERE host_id=$1 AND state='removed');

-- name: HostRemovedForArtifactCommand :one
-- Serialize with the tombstone before hosts_remove enumerates open executions and pending commands.
SELECT coalesce((SELECT state='removed' FROM host WHERE id=$1 FOR SHARE NOWAIT), false)::boolean;

-- name: HostKnown :one
-- A host record or an observation names the host.
SELECT EXISTS (SELECT 1 FROM host WHERE host_id= @host_id::text UNION ALL SELECT 1 FROM host_observation WHERE id= @host_id::text);

-- name: HostRegisteredInProject :one
-- task_retry avoidHost: a host record that is not removed and belongs to no other project.
SELECT EXISTS (SELECT 1 FROM host WHERE host_id = @host_id::text AND state <> 'removed' AND coalesce(project_id, '') IN ('', @project_id::text));

-- name: HostRemovedSecretCount :one
SELECT count(*) FROM host WHERE removed_secret_hash=$1;

-- name: HostAutoUpdate :one
SELECT (payload->>'autoUpdate')::text FROM host WHERE id=$1;

-- name: DispatchableHostIDs :many
-- Hosts that take work: not removed, intake not paused.
SELECT host_id FROM host WHERE state<>'removed' AND coalesce(intake,'all')<>'paused' ORDER BY seq;

-- name: PurgeableHosts :many
-- Removed hosts and the first table that still names each (a removed host stays while any row names it).
SELECT h.host_id, (CASE
 WHEN EXISTS (SELECT 1 FROM execution e WHERE e.host_id=h.host_id) THEN 'execution.host_id'
 WHEN EXISTS (SELECT 1 FROM artifact_copy c JOIN store s ON s.id=c.store_id WHERE s.host_id=h.host_id AND c.state<>'deleted') THEN 'artifact_copy on its store'
 WHEN EXISTS (SELECT 1 FROM route_decision r WHERE r.host_id=h.host_id) THEN 'route_decision.host_id'
 WHEN EXISTS (SELECT 1 FROM session x WHERE x.host_id=h.host_id) THEN 'session.host_id'
 WHEN EXISTS (SELECT 1 FROM command x WHERE x.host_id=h.host_id) THEN 'command.host_id' ELSE '' END)::text AS referenced
 FROM host h WHERE h.state='removed' ORDER BY h.seq;

-- name: HostRemoveCounts :one
SELECT
 (SELECT count(*) FROM execution WHERE host_id= @host_id::text AND state IN ('preparing','running','waiting'))::bigint AS running,
 (SELECT count(*) FROM session WHERE host_id= @host_id::text AND archived_at IS NULL)::bigint AS sessions,
 (SELECT count(DISTINCT c.artifact_id) FROM artifact_copy c JOIN store s ON s.id=c.store_id WHERE s.host_id= @host_id::text AND c.state='verified'
  AND NOT EXISTS (SELECT 1 FROM artifact_copy o JOIN store t ON t.id=o.store_id WHERE o.artifact_id=c.artifact_id AND o.state='verified' AND t.host_id<> @host_id::text))::bigint AS lonely;

-- name: DeleteDeletedCopiesOfHost :exec
-- Only deleted copies (the ones hosts_remove dropped) still name a purged host's stores; they go with them.
DELETE FROM artifact_copy WHERE state='deleted' AND store_id IN (SELECT id FROM store WHERE host_id=$1);

-- name: DeleteStoresOfHost :exec
DELETE FROM store WHERE host_id=$1;

-- name: DeleteHost :exec
-- A purged host: its record and its observation.
WITH h AS (DELETE FROM host WHERE host_id= @host_id::text) DELETE FROM host_observation WHERE id= @host_id::text;

-- name: ObservationHasCapability :one
SELECT EXISTS (SELECT 1 FROM host_observation WHERE id= @host_id::text AND payload->'capabilities' ? @capability::text);

-- name: ObservationHasProblems :one
SELECT EXISTS (SELECT 1 FROM host_observation WHERE id=$1 AND jsonb_array_length(coalesce(payload->'problems','[]'))>0);

-- name: ClearObservationPollError :exec
UPDATE host_observation SET payload=payload-'pollError', updated_at=now() WHERE id=$1 AND payload ? 'pollError';

-- name: DeleteHostSettings :exec
DELETE FROM host_setting WHERE host_id=$1;

-- name: OpenExecutionsOnHost :many
SELECT id FROM execution WHERE host_id=$1 AND state IN ('preparing','running','waiting') ORDER BY seq;

-- name: FailArtifactsOnlyOnHost :exec
-- Artifacts whose only verified copy was on the host's stores are lost (data foundation tombstone rules).
UPDATE artifact a SET state='failed', last_error='host-removed' WHERE a.state='stored'
 AND EXISTS (SELECT 1 FROM artifact_copy c JOIN store s ON s.id=c.store_id WHERE c.artifact_id=a.id AND c.state='verified' AND s.host_id= @host_id::text)
 AND NOT EXISTS (SELECT 1 FROM artifact_copy o JOIN store t ON t.id=o.store_id WHERE o.artifact_id=a.id AND o.state='verified' AND t.host_id<> @host_id::text);

-- name: DeleteCopiesOnHost :exec
UPDATE artifact_copy c SET state='deleted', last_error='host-removed' FROM store s WHERE s.id=c.store_id AND s.host_id=$1 AND c.state<>'deleted';

-- name: StoresOfHostUnreachable :exec
WITH locked AS (
 SELECT s.id FROM store s WHERE s.host_id=$1 ORDER BY s.id FOR UPDATE
)
UPDATE store SET state='unreachable' FROM locked WHERE store.id=locked.id;

-- name: AddressQuestion :exec
UPDATE question SET addressed_to= @holder::text WHERE id= @id::text;

-- name: AddressQuestionToBot :exec
-- A question that holds work and is not the owner's goes to the bot that created or manages its task, when that bot is
-- running without failing wakes, is woken for questions, is not a PM bot and does not ask itself. A PM bot has the project's PM profile and no
-- Problems duty. Without such a bot the coordinator answers (classify_question, question_waiting_since). So he does for a
-- conversation without a task, and for one that the bot itself started: its trigger leaves its children out (triggerChanges).
UPDATE question q SET addressed_to = 'bot:' || b.id
FROM (SELECT c.id FROM bot_task bt JOIN bot c ON c.id = bt.bot_id AND bot_takes_questions(c)
 JOIN bot_revision r ON r.bot_id = c.id AND r.revision = c.revision AND (r.profile_id <> @pm_profile::text OR r.duty ? 'problems')
 WHERE bt.task_id = @task_id::text AND bt.link_kind IN ('created', 'managed') AND bt.tombstoned_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM question own JOIN execution e ON own.asked_by = 'execution:' || e.id WHERE own.id = @id::text AND e.bot_id = c.id)
  AND NOT EXISTS (SELECT 1 FROM question own JOIN session s ON s.id = own.session_id JOIN session by ON by.id = s.created_by_session_id
   WHERE own.id = @id::text AND by.bot_id = c.id)
 ORDER BY bt.created_at LIMIT 1) b
WHERE q.id = @id::text AND q.holds_work AND q.kind IN ('operator_decision', 'agent_question') AND q.class NOT IN ('owner_action', 'owner_decision');

-- name: RunningByHostHarness :many
SELECT host_id::text AS host_id, coalesce(harness,'')::text AS harness, count(*)::int AS n FROM execution
 WHERE kind IN ('agent_run','host_job') AND state IN ('preparing','running') AND host_id IS NOT NULL
 AND (kind <> 'host_job' OR state = 'running') GROUP BY 1,2;

-- name: HostRuns :many
-- The runs on hosts the caller may see (row-level security), per host oldest start first: the order slot tiles fill.
-- A host job shows once it runs (work-allocation B7), as dispatch counts it.
-- phase: preparing, running, or finishing (the start command completed, so the agent's process closed, and the run
-- waits for its settlement); phase_at: when that phase began: the handoff to the host (data.handoffPlacedAt) while
-- preparing, the start while running, the start command's completion while finishing; null when not recorded.
SELECT e.host_id::text AS host_id, e.id, e.state::text AS state, e.started_at, e.project_id, e.task_id, e.session_id,
 coalesce(t.code, s.code) AS code, coalesce(nullif(t.title,''), s.title, CASE WHEN e.kind = 'host_job' THEN 'host job' END) AS title,
 (CASE WHEN e.state = 'running' AND fin.at IS NOT NULL THEN 'finishing' ELSE e.state::text END)::text AS phase,
 (CASE WHEN e.state = 'running' AND fin.at IS NOT NULL THEN fin.at WHEN e.state = 'running' THEN e.started_at
  WHEN e.data->>'handoffPlacedAt' ~ '^[0-9]{1,15}$' THEN to_timestamp((e.data->>'handoffPlacedAt')::bigint/1000.0) END)::timestamptz AS phase_at
 FROM execution e LEFT JOIN task t ON t.id = e.task_id LEFT JOIN session s ON s.id = e.session_id
 LEFT JOIN LATERAL (SELECT min(c.updated_at) AS at FROM command c WHERE c.execution_id = e.id AND c.kind = 'start' AND c.status = 'completed') fin ON true
 WHERE e.state IN ('preparing','running') AND e.host_id IS NOT NULL AND (e.kind <> 'host_job' OR e.state = 'running')
 ORDER BY e.host_id, e.started_at NULLS LAST, e.seq;

-- name: HostStartRefusalWaits :many
-- The recorded per-host placement refusals of every agent run that waits for a host (preparing, none assigned), under row-level security:
-- hosts_list derives from it which hosts refuse every start. A stopped task's run (paused, held, finishing outside Fleet) is not dispatched: its last
-- refusals are stale and it is no stall in work_stalls_view, so it neither marks nor clears a host.
SELECT coalesce(e.data->'dispatchHostRefusals','{}'::jsonb)::jsonb AS refusals
FROM execution e
WHERE e.kind='agent_run' AND e.state='preparing' AND e.host_id IS NULL AND e.tombstoned_at IS NULL AND task_primary_attempt(e)
  AND NOT EXISTS (SELECT 1 FROM task t WHERE t.id=e.task_id AND (t.state='paused' OR t.held_by IS NOT NULL
   OR coalesce(t.wait_reason,'') LIKE 'finishing outside Fleet%'));

-- name: PendingCommandsByHost :many
SELECT host_id::text AS host_id, count(*)::int AS n FROM command WHERE status='pending' AND host_id IS NOT NULL GROUP BY 1;

-- name: RouteDecisionsOf :many
SELECT execution_id, at, host_id, candidates, winner FROM route_decision WHERE execution_id=$1 ORDER BY at;

-- name: HostRecords :many
-- Every host record, removed ones too, in record order; payload holds the fields that are not columns (typed_records.go).
SELECT host_id, holder, state, intake, secret_hash, removed_secret_hash, project_id, payload FROM host ORDER BY seq;

-- name: HostRecordOf :one
SELECT host_id, holder, state, intake, secret_hash, removed_secret_hash, project_id, payload FROM host WHERE id=$1;

-- name: HostRegister :exec
-- A registered host: a new row starts active; a removed one's row is written afresh (its state moves in host_states.go).
INSERT INTO host(id, host_id, holder, intake, secret_hash, payload) VALUES(@id, @host_id, @holder, @intake, @secret_hash, @payload)
 ON CONFLICT(id) DO UPDATE SET host_id=excluded.host_id, holder=excluded.holder, intake=excluded.intake, secret_hash=excluded.secret_hash,
 removed_secret_hash=NULL, project_id=NULL, payload=excluded.payload, updated_at=now();

-- name: HostPatch :exec
-- hosts_update: intake when given, payload fields merged.
UPDATE host SET intake=coalesce(sqlc.narg(intake)::text, intake), payload=payload || @patch::jsonb, updated_at=now() WHERE id= @id;

-- name: HostSetSecret :exec
UPDATE host SET secret_hash= @secret_hash, updated_at=now() WHERE id= @id;

-- name: HostTombstone :exec
-- hosts_remove: the secret hash moves to removed_secret_hash, harnesses go, removedAt is kept (host_remove.go).
UPDATE host SET removed_secret_hash=secret_hash, secret_hash=NULL, payload=(payload - 'harnesses') || jsonb_build_object('removedAt', @removed_at::bigint),
 updated_at=now() WHERE id= @id;

-- name: HostObservations :many
-- Every host observation in record order; payload holds what the host reported (host_poll.go).
SELECT id, holder, last_seen_at, payload FROM host_observation ORDER BY seq;

-- name: HostLastSeen :many
-- Non-removed hosts and any unremoved observed hosts with their last_seen_at, for nav_counts offline check.
SELECT h.host_id AS id, o.last_seen_at
FROM host h
LEFT JOIN host_observation o ON o.id = h.host_id
WHERE h.state <> 'removed'
UNION ALL
SELECT o.id, o.last_seen_at
FROM host_observation o
WHERE NOT EXISTS (SELECT 1 FROM host h WHERE h.host_id = o.id);

-- name: HostObservationOf :one
SELECT id, holder, last_seen_at, project_id, payload FROM host_observation WHERE id=$1;

-- name: HostObservationPut :exec
INSERT INTO host_observation(id, holder, last_seen_at, project_id, payload)
VALUES (@id, sqlc.narg(holder), sqlc.narg(last_seen_at), sqlc.narg(project_id), @payload)
ON CONFLICT(id) DO UPDATE SET payload=excluded.payload || jsonb_strip_nulls(jsonb_build_object(
 'inventory', host_observation.payload->'inventory',
 'lastCompleteOutbox', CASE WHEN jsonb_typeof(excluded.payload->'outbox'->'executions') IS DISTINCT FROM 'array'
  THEN CASE WHEN jsonb_typeof(host_observation.payload->'outbox'->'executions')='array'
   THEN host_observation.payload->'outbox' ELSE host_observation.payload->'lastCompleteOutbox' END END,
 'lastCompleteOutboxAt', CASE WHEN jsonb_typeof(excluded.payload->'outbox'->'executions') IS DISTINCT FROM 'array'
  THEN CASE WHEN jsonb_typeof(host_observation.payload->'outbox'->'executions')='array'
   THEN to_jsonb(host_observation.last_seen_at) ELSE host_observation.payload->'lastCompleteOutboxAt' END END)), updated_at=now(),
 holder=excluded.holder, last_seen_at=excluded.last_seen_at, project_id=excluded.project_id;

-- name: RouteDecisionsOfSubscription :many
-- The newest route decisions since a time in which a candidate of the subscription was skipped.
SELECT execution_id, at, host_id, candidates, winner FROM route_decision
WHERE at >= sqlc.arg(since)::timestamptz
  AND jsonb_path_exists(candidates, '$[*] ? (@.subscription.id == $sub && exists(@.skipped))', jsonb_build_object('sub', sqlc.arg(subscription_id)::text))
ORDER BY at DESC LIMIT 50;

-- name: HostDiagnosisAsk :exec
-- host_diagnose asks the host for a report on its next poll (PollReply.diagnose).
INSERT INTO host_diagnosis(host_id, requested_at) VALUES (@host_id::text, now())
ON CONFLICT (host_id) DO UPDATE SET requested_at = now();

-- name: HostDiagnosisWanted :one
-- Whether a report was asked for after the latest one, in the last two minutes (an older executor never answers: its
-- polls must not stop waiting for ever).
SELECT EXISTS (SELECT 1 FROM host_diagnosis WHERE host_id = @host_id::text AND requested_at > now() - interval '2 minutes'
 AND (reported_at IS NULL OR reported_at < requested_at))::bool;

-- name: HostDiagnosisPut :exec
-- The report a host sent in its poll (PollRequest.diagnosis).
INSERT INTO host_diagnosis(host_id, reported_at, report) VALUES (@host_id::text, @reported_at, @report::jsonb)
ON CONFLICT (host_id) DO UPDATE SET reported_at = EXCLUDED.reported_at, report = EXCLUDED.report
WHERE host_diagnosis.reported_at IS NULL OR EXCLUDED.reported_at >= host_diagnosis.reported_at;

-- name: HostDiagnosisGet :one
SELECT host_id, requested_at, reported_at, report FROM host_diagnosis WHERE host_id = @host_id::text;

-- name: HostDiagnoseObservation :one
-- host_diagnose: the host's holder, last poll and observation payload.
SELECT holder, last_seen_at, payload FROM host_observation WHERE id = @id::text AND tombstoned_at IS NULL;

-- name: HostDiagnoseCommands :many
-- host_diagnose: commands for the host it has not confirmed as settled, of work still open (a command of an execution
-- the coordinator settled meanwhile, by reconcile or abandon, is history, not held), oldest first.
SELECT c.id, c.kind, c.execution_id, c.status::text AS status, c.updated_at FROM command c
WHERE c.host_id = @host_id::text AND c.status IN ('pending', 'accepted', 'started', 'unknown') AND c.tombstoned_at IS NULL
  AND (c.execution_id IS NULL OR EXISTS (SELECT 1 FROM execution e WHERE e.id = c.execution_id AND e.state IN ('preparing', 'running', 'waiting')))
ORDER BY c.seq LIMIT 50;

-- name: HostDiagnoseWaiting :many
-- host_diagnose: queued agent runs no host took, with their first and latest dispatch decision (ms, 0: none).
SELECT e.id, e.session_id, e.project_id, e.wait_reason, coalesce(e.data->>'waitDetail', '')::text AS wait_detail, e.updated_at,
 coalesce((SELECT (extract(epoch FROM min(r.at)) * 1000)::bigint FROM route_decision r WHERE r.execution_id = e.id), 0)::bigint AS first_ms,
 coalesce((SELECT (extract(epoch FROM r.at) * 1000)::bigint FROM route_decision r WHERE r.execution_id = e.id ORDER BY r.id DESC LIMIT 1), 0)::bigint AS last_ms,
 coalesce((SELECT r.candidates FROM route_decision r WHERE r.execution_id = e.id ORDER BY r.id DESC LIMIT 1), '[]'::jsonb)::jsonb AS candidates
FROM execution e
WHERE e.kind = 'agent_run' AND e.state = 'preparing' AND e.host_id IS NULL AND e.tombstoned_at IS NULL
ORDER BY e.seq LIMIT 100;

-- name: HostDiagnosisAskOnline :exec
-- The background ask: every host that polled in the last two minutes reports on its next poll.
INSERT INTO host_diagnosis(host_id, requested_at)
SELECT id, now() FROM host_observation WHERE last_seen_at > now() - interval '2 minutes' AND tombstoned_at IS NULL
ON CONFLICT (host_id) DO UPDATE SET requested_at = now();

-- name: HostProjectDrainCounts :one
SELECT
 (SELECT count(*) FROM execution e WHERE e.host_id=sqlc.arg(host_id)::text AND e.project_id=sqlc.arg(project_id)::text
   AND e.state IN ('preparing','running','waiting') AND e.id<>sqlc.arg(cleanup_execution)::text)::bigint AS active_runs,
 (SELECT count(*) FROM command c WHERE c.host_id=sqlc.arg(host_id)::text AND c.project_id=sqlc.arg(project_id)::text
   AND c.status IN ('pending','accepted','started','unknown')
   AND c.execution_id IS DISTINCT FROM sqlc.arg(cleanup_execution)::text)::bigint AS active_commands;

-- name: HostProjectDrainWork :many
SELECT value FROM system_setting
WHERE starts_with(key, 'host_project_drain:') AND value->>'state' = 'draining'
ORDER BY key;

-- name: HostProjectCleanupHosts :many
SELECT coalesce(value->>'hostId', '')::text AS host_id FROM system_setting
WHERE starts_with(key, 'host_project_drain:') AND value->>'state' IN ('cleaning', 'unconfirmed');
