-- name: BotGet :one
-- Read the qualifying runs in place so the outer query does not scan execution again.
WITH conversation AS (
  SELECT cs.id FROM session cs WHERE cs.bot_id = $1 AND cs.subject IS NULL AND cs.start_request IS NULL AND cs.tombstoned_at IS NULL
  ORDER BY cs.archived_at NULLS FIRST, cs.seq DESC LIMIT 1
), active_execution AS MATERIALIZED (
  -- Read the active-state index before filtering by bot and kind. An idle bot can otherwise scan terminal history.
  SELECT id, session_id, state, started_at, seq, bot_id, kind, tombstoned_at
  FROM execution WHERE state IN ('preparing', 'running', 'waiting') ORDER BY seq DESC
), active_run AS (
  SELECT coalesce(jsonb_agg(jsonb_build_object(
    'executionId', r.id, 'sessionId', r.session_id, 'subject', r.subject,
    'state', CASE WHEN r.state = 'preparing' THEN 'queued' ELSE r.state::text END,
    'startedAt', r.started_at) ORDER BY r.seq DESC), '[]')::jsonb AS runs
  FROM (
    SELECT e.id, e.session_id, e.state, e.started_at, e.seq,
           (SELECT rs.subject FROM session rs WHERE rs.id = e.session_id) AS subject
    FROM active_execution e
    WHERE e.bot_id = $1 AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
      AND e.bot_id = (SELECT rs.bot_id FROM session rs WHERE rs.id = e.session_id AND rs.tombstoned_at IS NULL)
    ORDER BY e.seq DESC LIMIT 20
  ) r
), latest_run AS (
  -- Take one run per visible conversation using execution_session_agent_run before sorting across conversations.
  SELECT r.started_at, r.updated_at, r.state FROM session rs
  CROSS JOIN LATERAL (
    SELECT e.started_at, e.updated_at, e.state, e.seq FROM execution e
    WHERE e.session_id = rs.id AND e.bot_id = $1 AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
    ORDER BY e.seq DESC LIMIT 1
  ) r
  WHERE rs.bot_id = $1
  ORDER BY r.seq DESC LIMIT 1
)
SELECT b.id, b.code, b.project_id, b.director, b.revision, b.memory_revision,
       cv.id AS conversation_id,
       b.paused, b.paused_at, b.paused_by, b.resumed_at,
       s.name, s.purpose, s.profile_id, s.instructions, s.soul, s.duty, s.home_host, s.spare_host,
       s.created_at AS revision_created_at,
       coalesce(m.memory, '')::text AS memory,
       coalesce(ar.runs->0->>'executionId', '')::text AS active_run_id, ar.runs AS active_runs,
       lr.started_at AS last_run_started_at, lr.updated_at AS last_run_at, lr.state AS last_run_state,
       av.id AS avatar_artifact_id, av.media_type AS avatar_media_type, b.avatar_still_artifact_id, b.avatar_glow,
       b.identity_color, b.identity_pattern, coalesce((SELECT ic.colour FROM identity_colour ic WHERE ic.kind = 'bot' AND ic.id = b.id), '')::text AS auto_color,
       (coalesce(ar.runs->0->>'state' = 'waiting', false) OR EXISTS (
         SELECT 1 FROM question q JOIN session qs ON qs.id = q.session_id WHERE q.state = 'open' AND qs.bot_id = b.id
       ))::boolean AS needs_you
FROM bot b
JOIN bot_revision s ON s.bot_id = b.id AND s.revision = b.revision
LEFT JOIN artifact av ON av.id = b.avatar_artifact_id AND av.state = 'stored'
LEFT JOIN bot_memory_revision m ON m.bot_id = b.id AND m.revision = b.memory_revision
LEFT JOIN conversation cv ON true
LEFT JOIN active_run ar ON true
LEFT JOIN latest_run lr ON true
WHERE b.id = $1;

-- name: BotTurnInputs :one
SELECT b.id, b.project_id, b.director, b.revision, b.memory_revision,
       s.profile_id, s.name, s.purpose, s.instructions, s.soul, s.duty, s.home_host, s.spare_host,
       coalesce(m.memory, '')::text AS memory
FROM bot b
JOIN bot_revision s ON s.bot_id = b.id AND s.revision = b.revision
LEFT JOIN bot_memory_revision m ON m.bot_id = b.id AND m.revision = b.memory_revision
WHERE b.id = $1;

-- name: BotAuthorityInputs :one
SELECT b.director, b.project_id, s.profile_id, b.paused
FROM bot b
JOIN bot_revision s ON s.bot_id = b.id AND s.revision = b.revision
WHERE b.id = $1;

-- name: BotList :many
SELECT b.id, b.code, b.project_id, b.revision,
       cv.id AS conversation_id,
       b.paused, s.name, s.purpose,
       coalesce(ar.runs->0->>'executionId', '')::text AS active_run_id, ar.runs AS active_runs, coalesce(lr.state::text, '')::text AS last_run_state, coalesce(lr.started_at, lr.updated_at, 'epoch'::timestamptz)::timestamptz AS last_run_at,
       av.id AS avatar_artifact_id, av.media_type AS avatar_media_type, b.avatar_still_artifact_id, b.avatar_glow,
       b.identity_color, b.identity_pattern, coalesce((SELECT ic.colour FROM identity_colour ic WHERE ic.kind = 'bot' AND ic.id = b.id), '')::text AS auto_color,
       (coalesce(ar.runs->0->>'state' = 'waiting', false) OR EXISTS (
         SELECT 1 FROM question q JOIN session qs ON qs.id = q.session_id WHERE q.state = 'open' AND qs.bot_id = b.id
       ))::boolean AS needs_you
FROM bot b
JOIN bot_revision s ON s.bot_id = b.id AND s.revision = b.revision
LEFT JOIN artifact av ON av.id = b.avatar_artifact_id AND av.state = 'stored'
LEFT JOIN session cv ON cv.id = (
  SELECT cs.id FROM session cs WHERE cs.bot_id = b.id AND cs.subject IS NULL AND cs.start_request IS NULL AND cs.tombstoned_at IS NULL
  ORDER BY cs.archived_at NULLS FIRST, cs.seq DESC LIMIT 1
)
-- Each bot's active and latest run read in place (LATERAL over execution_bot_seq): joining by an id subquery made the
-- planner hash every run of every bot through the row policies (prod db_explain 2026-11-26, bot_run then). LATERAL
-- columns read as not null to sqlc, so the missing ones come as '' and the epoch. The run's session is asked by a
-- scalar subquery, not a join (as in BotRunsList): joined, the planner read every run of the bot and sorted them to take
-- one (P-4921).
LEFT JOIN LATERAL (
  SELECT coalesce(jsonb_agg(jsonb_build_object(
    'executionId', r.id, 'sessionId', r.session_id, 'subject', r.subject,
    'state', CASE WHEN r.state = 'preparing' THEN 'queued' ELSE r.state::text END,
    'startedAt', r.started_at) ORDER BY r.seq DESC), '[]')::jsonb AS runs
  FROM (
    SELECT e.id, e.session_id, e.state, e.started_at, e.seq,
           (SELECT rs.subject FROM session rs WHERE rs.id = e.session_id) AS subject
    FROM execution e
    WHERE e.bot_id = b.id AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
      AND e.state IN ('preparing', 'running', 'waiting')
      AND e.bot_id = (SELECT rs.bot_id FROM session rs WHERE rs.id = e.session_id AND rs.tombstoned_at IS NULL)
    ORDER BY e.seq DESC LIMIT 20
  ) r
) ar ON true
LEFT JOIN LATERAL (
  SELECT e.state, e.started_at, e.updated_at FROM execution e
  WHERE e.bot_id = b.id AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
    AND e.bot_id = (SELECT rs.bot_id FROM session rs WHERE rs.id = e.session_id)
  ORDER BY e.seq DESC LIMIT 1
) lr ON true
WHERE (sqlc.narg(project_id)::text IS NULL OR b.project_id = sqlc.narg(project_id))
  AND (coalesce(cardinality(sqlc.arg(project_ids)::text[]), 0) = 0 OR b.project_id = ANY (sqlc.arg(project_ids)))
  AND NOT (b.project_id = ANY (coalesce(sqlc.arg(exclude_project_ids)::text[], ARRAY[]::text[])))
ORDER BY lower(s.name), b.id;

-- name: BotCreate :execrows
INSERT INTO bot(id, project_id, director, revision)
VALUES ($1, $2, $3, 1)
ON CONFLICT (id) DO NOTHING;

-- name: BotSettingsRevisionInsert :exec
INSERT INTO bot_revision(bot_id, revision, name, purpose, profile_id, instructions, soul, duty, home_host, spare_host, provenance)
VALUES ($1, $2, $3, $4, $5, $6, $7, @duty::jsonb, @home_host, @spare_host, @provenance);

-- name: BotSettingsAdvance :execrows
UPDATE bot SET revision = revision + 1 WHERE id = $1 AND revision = $2;

-- name: BotSettingsRevisionGet :one
SELECT * FROM bot_revision WHERE bot_id = $1 AND revision = $2;

-- name: BotMemoryRevisionInsert :exec
INSERT INTO bot_memory_revision(bot_id, revision, memory, provenance) VALUES ($1, $2, $3, $4);

-- name: BotMemoryRevisionGet :one
SELECT * FROM bot_memory_revision WHERE bot_id = $1 AND revision = $2;

-- name: BotMemoryAdvance :execrows
UPDATE bot SET memory_revision = memory_revision + 1 WHERE id = $1 AND memory_revision = $2;

-- name: BotDirectiveLatest :one
SELECT revision, body, expires_at, provenance, created_at FROM bot_directive_revision
WHERE bot_id = $1 ORDER BY revision DESC LIMIT 1;

-- name: BotDirectiveInsert :execrows
INSERT INTO bot_directive_revision(bot_id, revision, body, expires_at, provenance) VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (bot_id, revision) DO NOTHING;

-- name: BotDirectiveLastTurn :one
SELECT e.id, e.started_at, coalesce((e.data->'botContext'->'directive'->>'revision')::bigint, 0)::bigint AS revision,
       coalesce((e.data->'botContext'->'directive'->>'until')::bigint, 0)::bigint AS until,
       coalesce(e.data->'botContext'->'directive'->>'text', '')::text AS body
FROM execution e
WHERE e.bot_id = @bot_id::text AND e.kind = 'agent_run' AND e.data->'botContext'->>'botId' = @bot_id::text
ORDER BY e.seq DESC LIMIT 1;

-- name: BotDirectiveOpenApprovals :many
SELECT id FROM question
WHERE state = 'open' AND tombstoned_at IS NULL AND data->'approval'->>'action' = 'bot-directive-change'
  AND starts_with(data->'approval'->>'requestId', 'bot-directive-change:' || @bot_id::text || ':')
ORDER BY id;

-- name: BotSetPaused :exec
UPDATE bot
SET paused = $2,
    paused_at = CASE WHEN $2 THEN now() ELSE paused_at END,
    paused_by = CASE WHEN $2 THEN $3 ELSE paused_by END,
    resumed_at = CASE WHEN NOT $2 THEN now() ELSE resumed_at END,
    unpaused_at = CASE WHEN NOT $2 AND paused THEN now() ELSE unpaused_at END
WHERE id = $1;

-- name: BotPauseActor :one
-- Who paused the bot last, as the audit names it.
SELECT actor FROM audit_log WHERE target = @target::text AND field = 'paused' AND value = 'true' ORDER BY seq DESC LIMIT 1;

-- name: BotRunsList :many
-- Include logged skips without inventing an execution; a shadow wake is a logged comparison, no wake. Both sources use the same
-- creation-time key and project filters before paging.
-- The id is asked inside page: under row security PostgreSQL builds that list in full before a filter outside it, and
-- the read of one new run then loaded the record of every bot run (12 s under GLOBAL and DISPATCH, FLT-114 A11).
WITH page AS (
-- The page of runs is cut before any run is read: execution.data is large and stored out of line, and each read of one
-- of its fields loads the whole value again (16 s over 12.5k runs when every run was projected before the cut). The
-- sort key is execution_bot_run_created's, so the index gives the newest runs first and only the rows walked are read.
-- botRunsList (bots_runtime.go) plans it walkingIndex: under row security the planner estimates one matching
-- run, and then reads and sorts every run instead of walking the index (1.1 s against 8 ms over 13.6k runs).
SELECT e.id,
       (extract(epoch FROM (coalesce(to_timestamp((e.data->>'createdAt')::float8 / 1000), e.started_at, e.updated_at) AT TIME ZONE 'UTC')) * 1000000)::bigint AS seq
FROM execution e
WHERE e.bot_id IS NOT NULL AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
  AND e.bot_id = (SELECT s.bot_id FROM session s WHERE s.id = e.session_id)
  AND (sqlc.narg(id)::text IS NULL OR e.id = sqlc.narg(id))
  AND (sqlc.narg(bot_id)::text IS NULL OR e.bot_id = sqlc.narg(bot_id))
  AND (sqlc.narg(project_id)::text IS NULL OR coalesce(e.project_id, '') = sqlc.narg(project_id))
  AND (coalesce(cardinality(sqlc.arg(project_ids)::text[]), 0) = 0 OR coalesce(e.project_id, '') = ANY (sqlc.arg(project_ids)))
  AND NOT (coalesce(e.project_id, '') = ANY (coalesce(sqlc.arg(exclude_project_ids)::text[], ARRAY[]::text[])))
  AND (sqlc.narg(state)::text IS NULL OR (CASE WHEN e.state = 'preparing' THEN 'queued' ELSE e.state::text END) = sqlc.narg(state))
  AND (sqlc.narg(cause)::text IS NULL OR coalesce(e.data->'botContext'->>'cause', 'message') = sqlc.narg(cause))
  AND (sqlc.narg(observation)::text IS NULL OR e.observation::text = sqlc.narg(observation))
  AND (sqlc.narg(quiet)::boolean IS NULL OR coalesce((e.data->>'automationQuiet')::boolean, (e.data->'botContext'->>'quiet')::boolean) = sqlc.narg(quiet))
  AND (sqlc.narg(trigger_id)::text IS NULL OR (SELECT m.payload->>'triggerId' FROM message m WHERE m.execution_id = e.id ORDER BY m.seq LIMIT 1) = sqlc.narg(trigger_id))
  AND (sqlc.narg(after_seq)::bigint IS NULL
    OR ((extract(epoch FROM (coalesce(to_timestamp((e.data->>'createdAt')::float8 / 1000), e.started_at, e.updated_at) AT TIME ZONE 'UTC')) * 1000000)::bigint, e.id)
     < (sqlc.narg(after_seq)::bigint, sqlc.narg(after_id)::text))
ORDER BY (extract(epoch FROM (coalesce(to_timestamp((e.data->>'createdAt')::float8 / 1000), e.started_at, e.updated_at) AT TIME ZONE 'UTC')) * 1000000)::bigint DESC, e.id DESC
LIMIT sqlc.arg(lim)::int
), wakes AS (
SELECT e.id, e.id AS execution_id, e.bot_id::text AS bot_id, coalesce(e.project_id, '')::text AS project_id, e.session_id,
       coalesce((e.data->'botContext'->>'botRevision')::bigint, 0)::bigint AS bot_revision,
       coalesce((e.data->'botContext'->>'memoryRevision')::bigint, 0)::bigint AS memory_revision,
       coalesce(e.data->'botContext'->>'cause', 'message')::text AS cause,
       (CASE WHEN e.state = 'preparing' THEN 'queued' ELSE e.state::text END)::text AS state,
       e.observation::text AS observation,
       coalesce((e.data->>'automationQuiet')::boolean, (e.data->'botContext'->>'quiet')::boolean) AS verdict,
       coalesce(nullif(e.data->>'error', ''), nullif(e.problem, ''), e.data->>'stopDetail', '')::text AS reason,
       coalesce(m.sent_by, '')::text AS sent_by, coalesce(e.data->>'actingSession', e.data->>'traceActor', '')::text AS trace_actor, coalesce(m.source, '')::text AS source, e.host_id, e.problem,
       coalesce(m.payload->>'triggerId', '')::text AS trigger_id,
       coalesce(m.payload->'botWake'->>'name', '')::text AS trigger_name,
       coalesce((m.payload->'botWake'->>'revision')::int, 0)::int AS trigger_revision,
       coalesce(to_timestamp((e.data->>'createdAt')::float8 / 1000), e.started_at, e.updated_at)::timestamptz AS created_at,
       e.started_at, e.ended_at, p.seq
FROM page p
JOIN execution e ON e.id = p.id
LEFT JOIN LATERAL (SELECT m.sent_by, m.source, m.payload FROM message m WHERE m.execution_id = e.id ORDER BY m.seq LIMIT 1) m ON true
UNION ALL
SELECT 'skip:' || length(l.trigger_id)::text || ':' || l.trigger_id || l.request_id, ''::text,
       b.id, l.project_id, NULL::text, 0::bigint, 0::bigint, coalesce(l.cause, 'trigger'),
       coalesce(l.state, CASE l.reason WHEN 'failed' THEN 'failed' WHEN 'skipped' THEN 'skipped'
         WHEN 'paused' THEN 'skipped' ELSE 'unknown' END),
       CASE WHEN l.state IS NOT NULL OR l.reason IN ('failed', 'skipped', 'paused')
         THEN 'confirmed' ELSE 'unconfirmed' END, NULL::boolean, l.reason, '', '', 'trigger', NULL::text, NULL::text,
       l.trigger_id, coalesce(l.trigger_name, ''), coalesce(l.trigger_revision, 0), l.at, NULL::timestamptz, NULL::timestamptz,
       (extract(epoch FROM l.at) * 1000000)::bigint
FROM trigger_log l
LEFT JOIN trigger t ON t.id = l.trigger_id AND l.at >= t.created_at
JOIN bot b ON b.id = coalesce(l.bot_id, t.bot_id) AND b.tombstoned_at IS NULL
WHERE l.project_id IS NOT NULL AND l.reason <> 'shadow'
  AND (sqlc.narg(id)::text IS NULL OR 'skip:' || length(l.trigger_id)::text || ':' || l.trigger_id || l.request_id = sqlc.narg(id))
), ordered AS (
  SELECT wakes.* FROM wakes
)
SELECT id, execution_id, bot_id, project_id, session_id, bot_revision, memory_revision, cause, state, observation,
       coalesce(verdict, false)::boolean AS quiet, reason, sent_by, trace_actor, source, host_id, problem,
       trigger_id, trigger_name, trigger_revision, created_at, started_at, ended_at, seq
FROM ordered
WHERE (sqlc.narg(bot_id)::text IS NULL OR bot_id = sqlc.narg(bot_id))
  AND (sqlc.narg(trigger_id)::text IS NULL OR nullif(trigger_id, '') = sqlc.narg(trigger_id))
  AND (sqlc.narg(project_id)::text IS NULL OR project_id = sqlc.narg(project_id))
  AND (coalesce(cardinality(sqlc.arg(project_ids)::text[]), 0) = 0 OR project_id = ANY (sqlc.arg(project_ids)))
  AND NOT (coalesce(project_id, '') = ANY (coalesce(sqlc.arg(exclude_project_ids)::text[], ARRAY[]::text[])))
  AND (sqlc.narg(state)::text IS NULL OR state = sqlc.narg(state))
  AND (sqlc.narg(cause)::text IS NULL OR cause = sqlc.narg(cause))
  AND (sqlc.narg(observation)::text IS NULL OR observation = sqlc.narg(observation))
  AND (sqlc.narg(quiet)::boolean IS NULL OR verdict = sqlc.narg(quiet))
  AND (sqlc.narg(after_seq)::bigint IS NULL OR (seq, id) < (sqlc.narg(after_seq)::bigint, sqlc.narg(after_id)::text))
ORDER BY seq DESC, id DESC
LIMIT sqlc.arg(lim)::int;

-- name: BotRunByRequest :one
-- The run a bot wake with this request id (its dedup key) started in one of the bot's conversations.
SELECT m.execution_id::text FROM message m JOIN session s ON s.id = m.session_id
WHERE s.bot_id = $1 AND m.request_id = $2 AND m.execution_id IS NOT NULL
LIMIT 1;

-- name: BotRunsActive :many
-- A NULL limit selects every active run for Stop all.
SELECT e.id FROM execution e JOIN session s ON s.id = e.session_id AND s.bot_id = e.bot_id AND s.tombstoned_at IS NULL
WHERE e.bot_id = @bot_id AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL AND e.state IN ('preparing', 'running', 'waiting')
ORDER BY e.seq DESC LIMIT sqlc.narg(lim)::int;

-- name: BotRunSetQuiet :exec
-- A wake's verdict once its run succeeded: quiet when it changed nothing (BotExecutionMutated).
UPDATE execution SET data = jsonb_set(data, '{automationQuiet}', to_jsonb(@quiet::boolean))
WHERE id = @id;

-- name: BotExecutionMutated :one
SELECT (
  EXISTS (SELECT 1 FROM session s WHERE s.created_by_execution_id = @execution_id::text AND s.tombstoned_at IS NULL)
  OR EXISTS (SELECT 1 FROM question qu WHERE qu.execution_id = @execution_id::text AND qu.tombstoned_at IS NULL)
  OR EXISTS (SELECT 1 FROM audit_log al WHERE al.actor = 'execution:' || @execution_id::text
      AND (al.target IS DISTINCT FROM 'trigger:' || (SELECT data->>'launchTriggerId' FROM execution WHERE id = @execution_id::text)
           OR al.field <> 'revision' OR al.previous IS NOT DISTINCT FROM '0'::jsonb))
  OR EXISTS (SELECT 1 FROM change ch WHERE ch.actor = 'execution:' || @execution_id::text AND ch.kind IN ('task', 'question', 'session', 'bot', 'board', 'delivery', 'problem'))
)::boolean AS mutated;

-- name: BotLastSessionDispatch :one
SELECT id,
       coalesce(project_id, data->'dispatch'->>'projectId', '')::text AS project_id,
       coalesce(host_id, '')::text AS host_id,
       coalesce(harness, data->'dispatch'->>'harness', '')::text AS harness,
       coalesce(profile_id, data->'agentConfig'->>'id', '')::text AS profile_id,
       coalesce(data->'dispatch'->>'workspaceKey', '')::text AS workspace_key,
       coalesce(data->'dispatch'->>'workingDirectory', data->'workspaceSnapshot'->>'workingDirectory', '')::text AS working_directory,
       coalesce(data->'workspaceSnapshot'->'project', '{}'::jsonb)::jsonb AS workspace_project,
       coalesce(data->'effectiveAccount'->>'binding', '')::text AS account_binding
FROM execution
WHERE session_id = @session_id AND id <> @id AND tombstoned_at IS NULL AND kind = 'agent_run' AND host_id IS NOT NULL
  AND (@home_harness::text = '' OR coalesce(nullif(harness, ''), data->'dispatch'->>'harness', 'codex') = @home_harness)
ORDER BY seq DESC
LIMIT 1;

-- name: BotAccountLastDispatch :one
-- The account binding's latest run of the conversation, as BotLastSessionDispatch reads a run, with its native thread.
-- A run records the thread it was asked to resume even when the resume was refused, so the caller needs succeeded.
SELECT id,
       coalesce(project_id, data->'dispatch'->>'projectId', '')::text AS project_id,
       coalesce(host_id, '')::text AS host_id,
       coalesce(harness, data->'dispatch'->>'harness', '')::text AS harness,
       coalesce(data->'dispatch'->>'workspaceKey', '')::text AS workspace_key,
       coalesce(data->'dispatch'->>'workingDirectory', data->'workspaceSnapshot'->>'workingDirectory', '')::text AS working_directory,
       coalesce(data->'workspaceSnapshot'->'project', '{}'::jsonb)::jsonb AS workspace_project,
       coalesce(data->>'nativeSessionId', '')::text AS native_session_id,
       (state = 'succeeded' AND observation = 'confirmed')::boolean AS succeeded
FROM execution
WHERE session_id = @session_id AND id <> @id AND tombstoned_at IS NULL AND kind = 'agent_run' AND host_id IS NOT NULL
  AND data->'effectiveAccount'->>'binding' = @binding::text
  AND seq >= @since_seq::bigint
ORDER BY seq DESC
LIMIT 1;

-- name: BotNativeWorkspaceSession :one
-- The retained execution snapshot names the session directory used by the host.
-- Migration 117 moved the relational session IDs while leaving the launch snapshot intact.
-- Dispatch runs this under the global write queue, and a conversation that holds no match is walked whole (P-5116).
-- NOT v.delta (a thread.started is no stream chunk) lets event_type find a run's thread.started without reading its
-- other events; OFFSET 0 keeps the large execution data unread for runs without a match.
SELECT coalesce((
  SELECT started.data->>'sessionId'
  FROM (
    SELECT e.data, e.seq
    FROM execution e
    WHERE e.session_id = sqlc.narg(session_id) AND e.kind = 'agent_run'
      AND e.started_at IS NOT NULL AND e.tombstoned_at IS NULL
      AND EXISTS (
        SELECT 1 FROM event v
        WHERE v.execution_id = e.id AND v.type = 'thread.started' AND NOT v.delta AND v.tombstoned_at IS NULL
          AND v.payload#>>'{data,thread_id}' = sqlc.arg(native_id)::text
      )
    OFFSET 0
  ) started
  WHERE nullif(started.data->>'sessionId', '') IS NOT NULL
  ORDER BY started.seq DESC
  LIMIT 1
), '')::text AS workspace_session_id;

-- name: BotTaskUpsert :exec
INSERT INTO bot_task(bot_id, task_id, project_id, session_id, execution_id, link_kind, created_by)
VALUES ($1, $2, $3, sqlc.narg(session_id), sqlc.narg(execution_id), $4, $5)
ON CONFLICT (bot_id, task_id) DO UPDATE SET
  project_id = excluded.project_id,
  session_id = coalesce(excluded.session_id, bot_task.session_id),
  execution_id = coalesce(excluded.execution_id, bot_task.execution_id),
  link_kind = CASE WHEN bot_task.tombstoned_at IS NULL AND bot_task.link_kind = 'created' THEN bot_task.link_kind ELSE excluded.link_kind END,
  tombstoned_at = NULL,
  updated_at = now();

-- name: BotTaskGetByTask :one
SELECT bt.bot_id, br.name AS bot_name, bt.task_id, bt.project_id, bt.session_id, bt.execution_id,
       bt.link_kind, bt.created_by, bt.created_at
FROM bot_task bt
JOIN bot b ON b.id = bt.bot_id AND b.tombstoned_at IS NULL
JOIN bot_revision br ON br.bot_id = b.id AND br.revision = b.revision
WHERE bt.task_id = $1 AND bt.tombstoned_at IS NULL
ORDER BY bt.seq DESC
LIMIT 1;

-- name: BotTaskGet :one
SELECT bt.bot_id, br.name AS bot_name, bt.task_id, bt.project_id, bt.session_id, bt.execution_id,
       bt.link_kind, bt.created_by, bt.created_at, bt.seq,
       t.code AS task_code, t.title,
       t.state::text AS state, t.wait_reason, t.pause_reason, t.priority,
       t.accepted_at, t.accepted_by, t.updated_at,
       (SELECT coalesce(jsonb_agg(a.e ORDER BY a.o), '[]') FROM jsonb_array_elements(v.open_questions) WITH ORDINALITY a(e, o) JOIN question lq ON lq.id = a.e->>'id' WHERE question_subject_live(lq.id, lq.task_id, lq.data))::jsonb AS open_questions, v.execution_count, v.executions_by_state
FROM bot_task bt
JOIN bot b ON b.id = bt.bot_id AND b.tombstoned_at IS NULL
JOIN bot_revision br ON br.bot_id = b.id AND br.revision = b.revision
JOIN task t ON t.id = bt.task_id AND t.tombstoned_at IS NULL
JOIN task_view v ON v.task_id = t.id
WHERE bt.bot_id = $1 AND bt.task_id = $2 AND bt.tombstoned_at IS NULL;

-- name: BotTaskListProject :one
-- Check that the bot and its current revision are visible without reading its run history or settings.
SELECT b.project_id
FROM bot b JOIN bot_revision br ON br.bot_id = b.id AND br.revision = b.revision
WHERE b.id = $1;

-- name: BotTasksList :many
-- Pick the page before aggregating related rows under the caller's RLS.
WITH current_bot AS MATERIALIZED (
  SELECT b.id, br.name
  FROM bot b
  JOIN bot_revision br ON br.bot_id = b.id AND br.revision = b.revision
  WHERE b.id = @bot_id::text AND b.tombstoned_at IS NULL
), ordered_links AS (
  SELECT bt.bot_id, bt.task_id, bt.project_id, bt.session_id, bt.execution_id,
         bt.link_kind, bt.created_by, bt.created_at, bt.seq
  FROM bot_task bt
  WHERE bt.bot_id = @bot_id::text
    AND bt.tombstoned_at IS NULL
    AND (sqlc.narg(after_seq)::bigint IS NULL OR (bt.seq, bt.task_id) < (sqlc.narg(after_seq)::bigint, sqlc.narg(after_task_id)::text))
  ORDER BY bt.seq DESC, bt.task_id DESC
), page AS MATERIALIZED (
  SELECT bt.bot_id, bt.task_id, bt.project_id, bt.session_id, bt.execution_id,
         bt.link_kind, bt.created_by, bt.created_at, bt.seq,
         t.code AS task_code, t.title, t.state::text AS state,
         t.wait_reason, t.pause_reason, t.priority, t.accepted_at, t.accepted_by, t.updated_at
  FROM ordered_links bt
  JOIN LATERAL (
    SELECT t.code, t.title, t.state, t.wait_reason, t.pause_reason, t.priority, t.accepted_at, t.accepted_by, t.updated_at
    FROM task t
    WHERE t.id = bt.task_id AND t.tombstoned_at IS NULL
      AND (sqlc.narg(state)::text IS NULL OR (CASE WHEN t.state = 'paused' AND t.pause_reason = 'held' THEN 'held' ELSE t.state::text END) = sqlc.narg(state))
    OFFSET 0 -- Keep this lookup on the ordered link path so LIMIT can stop it.
  ) t ON true
  ORDER BY bt.seq DESC, bt.task_id DESC
  LIMIT sqlc.arg(lim)::int
)
SELECT p.*, b.name AS bot_name,
       (SELECT count(*) FROM question q WHERE q.task_id = p.task_id AND q.state = 'open' AND question_subject_live(q.id, q.task_id, q.data))::bigint AS open_questions,
       x.execution_count, x.executions_by_state
FROM current_bot b
JOIN page p ON p.bot_id = b.id
CROSS JOIN LATERAL (
  SELECT coalesce(sum(s.n), 0)::bigint AS execution_count,
         coalesce(jsonb_object_agg(s.state, s.n), '{}')::jsonb AS executions_by_state
  FROM (
    SELECT e.state, count(*) AS n FROM execution e
    WHERE e.task_id = p.task_id AND e.task_id IS NOT NULL AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
    GROUP BY e.state
  ) s
) x
ORDER BY p.seq DESC, p.task_id DESC;

-- name: BotTasksByRunIDs :many
SELECT execution_id::text AS execution_id, task_id
FROM bot_task
WHERE execution_id = ANY(@run_ids::text[]) AND tombstoned_at IS NULL
ORDER BY seq;

-- name: BotAvatarSet :execrows
-- The bot's avatar (bot_avatar_set, bot_avatar_clear): NULL artifact clears it back to the letter.
UPDATE bot SET avatar_artifact_id = sqlc.narg(avatar_artifact_id), avatar_still_artifact_id = sqlc.narg(avatar_still_artifact_id),
       avatar_glow = sqlc.arg(avatar_glow)
WHERE id = sqlc.arg(id) AND tombstoned_at IS NULL;

-- name: BotIdentitySet :execrows
-- The bot's own identity colour and pattern (bot_identity_set): '' is automatic and solid.
UPDATE bot SET identity_color = sqlc.arg(identity_color), identity_pattern = sqlc.arg(identity_pattern)
WHERE id = sqlc.arg(id) AND tombstoned_at IS NULL;

-- name: BotConversationBySubject :one
-- A bot's conversation for one subject (fleet-conversations.md#rules), an open one before an archived one; no
-- subject: its legacy conversation for bot-addressed messages and Run now.
SELECT id FROM session
WHERE bot_id = @bot_id AND subject IS NOT DISTINCT FROM sqlc.narg(subject)::text
  AND start_request IS NULL AND tombstoned_at IS NULL
ORDER BY archived_at NULLS FIRST, seq DESC
LIMIT 1;

-- name: BotRenameConversations :exec
-- A renamed bot's conversations without a subject that still carry its name.
UPDATE session SET title = @title::text WHERE bot_id = @bot_id::text AND subject IS NULL AND title_by = 'bot' AND tombstoned_at IS NULL;

-- name: SessionSetSubject :exec
UPDATE session SET subject = $2 WHERE id = $1;

-- name: BotSessionIDs :many
-- Every conversation of a bot: its Home and one per subject.
SELECT id FROM session WHERE bot_id = $1 AND tombstoned_at IS NULL;

-- name: BotTriggerWakeQueued :one
-- A message of this trigger still queued in one of the bot's conversations.
SELECT EXISTS (SELECT 1 FROM queued_message qm JOIN session s ON s.id = qm.session_id
 WHERE s.bot_id = $1 AND qm.state = 'queued' AND qm.payload->>'triggerId' = $2::text);

-- name: BotDuties :many
-- Live bots with a problem duty (problems.go problemOwner), oldest first so a tie keeps its owner.
SELECT b.id, b.project_id, b.director, s.duty, b.paused FROM bot b JOIN bot_revision s ON s.bot_id = b.id AND s.revision = b.revision
WHERE b.tombstoned_at IS NULL AND s.duty ? 'problems' ORDER BY b.id;

-- name: BotTurnAutomation :one
-- Share the pause row with concurrent admissions and host starts. A pause write fences both.
SELECT b.paused, (sqlc.arg(trigger_id)::text = '' OR EXISTS (
  SELECT 1 FROM trigger t WHERE t.id = sqlc.arg(trigger_id)::text AND t.enabled
    AND (sqlc.arg(queued_at)::bigint = 0 OR b.resumed_at IS NULL OR b.resumed_at <= to_timestamp(sqlc.arg(queued_at)::bigint / 1000.0))
))::boolean AS rule_enabled
FROM bot b WHERE b.id = sqlc.arg(bot_id)::text AND b.tombstoned_at IS NULL
FOR SHARE OF b;

-- name: BotTurnMessage :one
SELECT sqlc.embed(m), coalesce(e.data->>'traceActor', '')::text AS trace_actor
FROM message m JOIN execution e ON e.id = m.execution_id
WHERE m.execution_id = $1 ORDER BY m.seq LIMIT 1;

-- name: BotResumeRules :exec
-- Rebase both target kinds to current state and fence sends selected before resume.
UPDATE trigger t SET change_cursor = @cursor::bigint, effective_since = now(),
  scheduled_fires = '{}',
  next_at = CASE WHEN t.when_kind = 'every' THEN now() + t.every_ms * interval '1 millisecond' ELSE t.next_at END,
  last_error = NULL
WHERE (t.bot_id = @bot_id::text OR EXISTS (
  SELECT 1 FROM session s WHERE s.id = t.session_id AND s.bot_id = @bot_id::text
)) AND t.enabled;

-- name: PausedBotRequests :many
-- Use the caller's normal bot, session, message and Problem visibility. Trigger activity is not a request.
WITH paused AS (
  SELECT b.id, b.code, r.name FROM bot b JOIN bot_revision r ON (r.bot_id, r.revision) = (b.id, b.revision)
  WHERE (b.paused OR @resuming::boolean) AND b.tombstoned_at IS NULL
    AND (sqlc.narg(bot_id)::text IS NULL OR b.id = sqlc.narg(bot_id))
), requests AS (
  SELECT s.bot_id, regexp_replace(coalesce(q.text, 'Conversation request'), '[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}', '[Fleet reference]', 'gi')::text AS summary, q.seq
  FROM queued_message q JOIN session s ON s.id = q.session_id
  JOIN paused b ON b.id = s.bot_id
  WHERE s.tombstoned_at IS NULL AND (q.state = 'queued' OR q.state = 'steering' AND EXISTS (
    SELECT 1 FROM command c WHERE c.id = q.steer_command_id AND c.handed_out = false AND c.status = 'pending'
  ))
    AND (q.source IN ('wake', 'trigger', 'agent', 'problem', 'transition')
      OR coalesce(q.source, '') = '' AND q.payload->>'traceActor' LIKE 'execution:%') AND (NOT (q.payload ? 'triggerId') OR q.payload #>> '{botWake,addressed}' = 'true' OR q.request_id LIKE 'youtrack:%')
    AND (q.payload #>> '{botWake,cause}') IS DISTINCT FROM 'manual'
  UNION ALL
  SELECT s.bot_id, regexp_replace(coalesce(m.text, 'Conversation request'), '[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}', '[Fleet reference]', 'gi')::text, m.seq
  FROM message m JOIN execution e ON e.id = m.execution_id AND e.state = 'preparing'
  JOIN session s ON s.id = e.session_id
  JOIN paused b ON b.id = s.bot_id
  WHERE s.tombstoned_at IS NULL AND (m.source IN ('wake', 'trigger', 'agent', 'problem', 'transition')
      OR coalesce(m.source, '') = '' AND e.data->>'traceActor' LIKE 'execution:%')
    AND (NOT (m.payload ? 'triggerId') OR m.payload #>> '{botWake,addressed}' = 'true' OR m.request_id LIKE 'youtrack:%') AND (m.payload #>> '{botWake,cause}') IS DISTINCT FROM 'manual'
  UNION ALL
  SELECT s.bot_id, ('Child result from ' || coalesce(nullif(cs.title, ''), nullif(cs.code, ''), 'a delegated conversation'))::text, e.seq
  FROM execution e
  JOIN session s ON s.id = e.delegation->>'parentSessionId'
  JOIN paused b ON b.id = s.bot_id
  LEFT JOIN session cs ON cs.id = e.session_id
  WHERE e.delegation->>'state' = 'result-retained' AND s.tombstoned_at IS NULL
  UNION ALL
  SELECT p.owner_bot_id, ('P-' || p.seq || ' · ' || p.text)::text, p.seq
  FROM problem p JOIN paused b ON b.id = p.owner_bot_id
  WHERE p.state = 'open' AND p.phase <> 'snoozed' AND p.held_at IS NULL
    AND (p.wake_reason IS NOT NULL OR p.phase = 'new' OR (p.stall_stage = 'diagnosis' AND p.stall_pass_id IS NULL))
  UNION ALL
  SELECT substr(q.addressed_to, 5), (coalesce(q.code, 'Question') || ' · ' || q.text)::text, q.seq
  FROM question q JOIN paused b ON b.id = substr(q.addressed_to, 5)
  WHERE q.state = 'open' AND q.tombstoned_at IS NULL AND q.addressed_to LIKE 'bot:%'
    AND NOT EXISTS (
      SELECT 1 FROM queued_message qm JOIN session s ON s.id = qm.session_id
      WHERE s.bot_id = b.id AND s.tombstoned_at IS NULL
        AND qm.request_id = 'blocker:' || q.id
        AND (qm.state = 'queued' OR qm.state = 'steering' AND EXISTS (
          SELECT 1 FROM command c WHERE c.id = qm.steer_command_id AND c.handed_out = false AND c.status = 'pending'
        ))
    )
    AND NOT EXISTS (
      SELECT 1 FROM message m JOIN execution e ON e.id = m.execution_id AND e.state = 'preparing'
      JOIN session s ON s.id = e.session_id
      WHERE s.bot_id = b.id AND s.tombstoned_at IS NULL
        AND m.request_id = 'blocker:' || q.id
    )
)
SELECT b.id, b.code, b.name, r.summary FROM requests r JOIN paused b ON b.id = r.bot_id
ORDER BY lower(b.name), b.id, r.seq;

-- name: BotRequestChange :exec
WITH published AS (
  INSERT INTO change (kind, id, project_id, session_id, op)
  SELECT 'bot', b.id, b.project_id, s.id, 'U'
  FROM session s JOIN bot b ON b.id = s.bot_id WHERE s.id = $1
  RETURNING id
)
SELECT fleet_enqueue_wake('fleet_change', '') WHERE EXISTS (SELECT 1 FROM published);

-- name: BotTurnPlaced :one
SELECT EXISTS (
  SELECT 1 FROM execution
  WHERE session_id = @session_id AND id <> @id AND kind IN ('agent_run','host_job')
    AND (state IN ('running','waiting') OR (state = 'preparing' AND host_id IS NOT NULL AND wait_reason IS DISTINCT FROM 'bot-paused'))
    AND tombstoned_at IS NULL
    -- CASE: data is loaded only for an open run (ExecutionActiveOfSession).
    AND CASE WHEN state IN ('preparing','running','waiting') THEN NOT (data ? 'receiptHistoryOnly') ELSE false END
);

-- name: BotResumeTaskState :many
SELECT coalesce(t.code, '')::text AS code, t.title, t.state
FROM task t
WHERE t.project_id = $1 AND t.tombstoned_at IS NULL AND t.state NOT IN ('completed','failed','cancelled')
ORDER BY t.seq;

-- name: BotAnsweredModel :one
-- The bot's last run that reported the model that answered it, with the model it asked for.
SELECT coalesce(e.model, '')::text AS requested, t.model::text AS answered FROM execution e JOIN execution_totals t ON t.execution_id=e.id
WHERE e.bot_id= @bot_id::text AND e.kind='agent_run' AND e.tombstoned_at IS NULL AND t.model<>''
ORDER BY e.started_at DESC NULLS LAST LIMIT 1;

-- name: ModelLineAnswered :many
-- The models that answered the runs of a model line's trial.
SELECT DISTINCT t.model::text FROM experiment x JOIN execution e ON e.experiment_id=x.id JOIN execution_totals t ON t.execution_id=e.id
WHERE x.lab_group= @lab_group::text AND t.model<>'';
