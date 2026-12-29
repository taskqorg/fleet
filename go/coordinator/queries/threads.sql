-- Conversation threads (threads.go, docs/designs/fleet-conversations.md): a thread is the agent runs of a task (or of a
-- session without a task) read as rows of messages, events, open streams, questions and execution starts by seq.
-- A message or event row is one JSON object (threadRow: id, executionId, type, text, blocks, deltaOf, closes, at, sentBy,
-- attachments); a question row is the question without its data.

-- name: ThreadMembersOfTask :many
-- A task's agent runs, plus the taskless runs of sessions whose first (or attached) task it is.
-- r loads the large out-of-line data once per run: each of its fields read from the table loads the whole value again.
WITH attached AS (SELECT s.id AS session_id FROM session s WHERE s.task_id= @task_id::text),
 first_task AS (SELECT DISTINCT ON (x.session_id) x.session_id, x.task_id FROM execution x WHERE x.task_id IS NOT NULL
  AND x.session_id IN (SELECT y.session_id FROM execution y WHERE y.task_id= @task_id::text) ORDER BY x.session_id, x.seq)
SELECT e.id, e.session_id, e.harness, e.model, to_jsonb(e.config_ref->>'effort')::jsonb AS effort, e.state::text AS state, e.observation, e.project_id, e.started_at, e.ended_at, e.seq,
 e.wait_reason, coalesce(r.data->>'waitDetail','')::text AS wait_detail, coalesce(r.data->>'reviewNote','')::text AS review_note, coalesce(r.data->'dispatch' ? 'reviewer', false)::boolean AS review_pending, coalesce(r.data->>'actingSession',CASE WHEN r.data->'startedBy'->>0='fleet:task' THEN 'fleet' END,r.data->>'traceActor','')::text AS trace_actor,
 CASE WHEN e.state = 'failed' THEN left(split_part(coalesce(nullif(e.problem, ''), nullif(r.data#>>'{error,message}', ''), CASE WHEN jsonb_typeof(r.data->'error') = 'string' THEN nullif(r.data->>'error', '') END, r.data->>'errorMessage', ''), E'\n', 1), 240) ELSE '' END::text AS failure
FROM execution e CROSS JOIN LATERAL (SELECT e.data || '{}'::jsonb AS data OFFSET 0) r WHERE e.kind='agent_run' AND (e.task_id= @task_id::text OR (e.task_id IS NULL AND (e.session_id IN (SELECT f.session_id FROM first_task f WHERE f.task_id= @task_id::text)
 OR e.session_id IN (SELECT a.session_id FROM attached a)))) ORDER BY e.seq;

-- name: ThreadMembersOfSession :many
-- live_only: the confirmed runs that have not ended, all the composer target needs; loading every run's data of a long
-- conversation to find them was most of a second.
SELECT e.id, e.session_id, e.harness, e.model, to_jsonb(e.config_ref->>'effort')::jsonb AS effort, e.state::text AS state, e.observation, e.project_id, e.started_at, e.ended_at, e.seq,
 e.wait_reason, coalesce(r.data->>'waitDetail','')::text AS wait_detail, coalesce(r.data->>'reviewNote','')::text AS review_note, coalesce(r.data->'dispatch' ? 'reviewer', false)::boolean AS review_pending, coalesce(r.data->>'actingSession',CASE WHEN r.data->'startedBy'->>0='fleet:task' THEN 'fleet' END,r.data->>'traceActor','')::text AS trace_actor,
 CASE WHEN e.state = 'failed' THEN left(split_part(coalesce(nullif(e.problem, ''), nullif(r.data#>>'{error,message}', ''), CASE WHEN jsonb_typeof(r.data->'error') = 'string' THEN nullif(r.data->>'error', '') END, r.data->>'errorMessage', ''), E'\n', 1), 240) ELSE '' END::text AS failure
FROM execution e CROSS JOIN LATERAL (SELECT e.data || '{}'::jsonb AS data OFFSET 0) r WHERE e.kind='agent_run' AND e.session_id= @session_id
 AND (NOT @live_only::boolean OR (e.state NOT IN ('succeeded','failed','cancelled') AND e.observation = 'confirmed')) ORDER BY e.seq;

-- name: ThreadMemberOf :many
-- One execution as a thread member (its reply text), of any kind.
SELECT e.id, e.session_id, e.harness, e.model, to_jsonb(e.config_ref->>'effort')::jsonb AS effort, e.state::text AS state, e.observation, e.project_id, e.started_at, e.ended_at, e.seq,
 e.wait_reason, coalesce(e.data->>'waitDetail','')::text AS wait_detail, coalesce(e.data->>'reviewNote','')::text AS review_note, coalesce(e.data->'dispatch' ? 'reviewer', false)::boolean AS review_pending, coalesce(e.data->>'actingSession',CASE WHEN e.data->'startedBy'->>0='fleet:task' THEN 'fleet' END,e.data->>'traceActor','')::text AS trace_actor,
 CASE WHEN e.state = 'failed' THEN left(split_part(coalesce(nullif(e.problem, ''), nullif(e.data#>>'{error,message}', ''), CASE WHEN jsonb_typeof(e.data->'error') = 'string' THEN nullif(e.data->>'error', '') END, e.data->>'errorMessage', ''), E'\n', 1), 240) ELSE '' END::text AS failure
FROM execution e WHERE e.id=$1;

-- name: ThreadComposerSessions :many
-- Visible sessions still associated with the thread, including attached sessions without an execution.
SELECT s.id FROM session s
WHERE s.project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text
  AND s.archived_at IS NULL
  AND (s.task_id = @task_id::text OR (s.task_id IS NULL AND s.id = ANY(@session_ids::text[])))
ORDER BY s.created_at DESC NULLS LAST, s.id DESC;

-- name: ThreadMoves :many
-- The host change each of these runs started with, as dispatch stored it on the chosen route (placementMove).
-- with_reason is false for a reader with a project scope: the reason can name accounts and paths of others (viewerWait).
SELECT d.execution_id, ('Moved from ' || (d.winner#>>'{move,fromHost}') || ' to ' || (d.winner->>'host')
  || CASE WHEN @with_reason::boolean THEN ': ' || left(split_part(d.winner#>>'{move,reason}', E'\n', 1), 240) ELSE '' END)::text AS note
FROM (SELECT DISTINCT ON (r.execution_id) r.execution_id, r.winner FROM route_decision r
  WHERE r.execution_id = ANY(@ids::text[]) AND r.winner IS NOT NULL ORDER BY r.execution_id, r.at DESC) d
WHERE d.winner#>>'{move,fromHost}' <> d.winner->>'host';

-- name: ThreadSessionExists :one
SELECT EXISTS (SELECT 1 FROM session WHERE id=$1);

-- name: ThreadTaskExists :one
SELECT EXISTS (SELECT 1 FROM task WHERE id=$1);

-- name: ThreadSessionTask :many
-- The task a session is attached to (none when the session is missing or has none).
SELECT task_id FROM session WHERE id=$1 AND task_id IS NOT NULL;

-- name: ThreadSessionFirstTask :many
-- The task of a session's first run that has one.
SELECT task_id FROM execution WHERE session_id=$1 AND task_id IS NOT NULL ORDER BY seq LIMIT 1;

-- name: ThreadRowsAfter :many
-- The rows of executions @ids from seq @from_seq up, nearest first, at most @lim per kind and execution and @lim in all.
-- Two steps: the page's rows are chosen by seq alone, then only those are built (a session of 250 runs built every
-- run's rows before the limit; event_thread_rows serves the event filter from the index).
-- session_id: set when @ids are every agent run of that session. Its messages and events are then walked by seq and
-- stop at the page: a page per run read 71k event rows of a session with 3.6k runs to keep 51 (10 s).
-- event-delta: OFFSET 0 keeps the open streams on event_delta_block; walkingIndex plans with sorting off, which
-- would else read every event of every run for its seq order.
WITH pick AS (
 SELECT x.seq, x.src, x.rid FROM (
  SELECT d.seq, 'message'::text AS src, d.id AS rid FROM unnest(@ids::text[]) AS m(id), LATERAL (
   SELECT mm.seq, mm.id FROM message mm WHERE mm.execution_id=m.id AND sqlc.narg(session_id)::text IS NULL AND mm.seq >= @from_seq::bigint ORDER BY mm.seq ASC LIMIT @lim::int) d
  UNION ALL
  SELECT d.seq, 'event'::text, d.id FROM unnest(@ids::text[]) AS m(id), LATERAL (
   SELECT ev.seq, ev.id FROM event ev WHERE ev.execution_id=m.id AND sqlc.narg(session_id)::text IS NULL AND ev.seq >= @from_seq::bigint AND NOT ev.delta
   AND (ev.type='execution.ended' OR jsonb_array_length(coalesce(ev.payload->'data'->'fleetNormalized'->'blocks','[]'::jsonb))>0)
   ORDER BY ev.seq ASC LIMIT @lim::int) d
  UNION ALL
  SELECT d.seq, 'message'::text, d.id FROM (
   SELECT mm.seq, mm.id FROM (SELECT seq, id, execution_id FROM message WHERE session_id = sqlc.narg(session_id)::text AND seq >= @from_seq::bigint ORDER BY seq ASC OFFSET 0) mm
   WHERE mm.execution_id = ANY (@ids::text[]) LIMIT @lim::int) d
  UNION ALL
  SELECT d.seq, 'event'::text, d.id FROM (
   SELECT ev.seq, ev.id FROM (SELECT seq, id, execution_id, delta, type, payload FROM event WHERE session_id = sqlc.narg(session_id)::text AND seq >= @from_seq::bigint ORDER BY seq ASC OFFSET 0) ev
   WHERE ev.execution_id = ANY (@ids::text[]) AND NOT ev.delta
   AND (ev.type='execution.ended' OR jsonb_array_length(coalesce(ev.payload->'data'->'fleetNormalized'->'blocks','[]'::jsonb))>0)
   LIMIT @lim::int) d
  UNION ALL
  SELECT d.seq, 'event-delta'::text, d.id FROM unnest(@ids::text[]) AS m(id), LATERAL (
   SELECT o.seq, o.id FROM (SELECT ev.seq, ev.id FROM event ev WHERE ev.execution_id=m.id AND ev.seq >= @from_seq::bigint AND ev.delta AND ev.payload->'data'->'fleetNormalized'->>'opens'='true' OFFSET 0) o
   ORDER BY o.seq ASC LIMIT @lim::int) d
  UNION ALL
  SELECT q.seq, 'question'::text, q.id FROM question q WHERE q.execution_id = ANY (@ids::text[]) AND q.seq >= @from_seq::bigint
  UNION ALL
  SELECT e.seq, 'execution'::text, e.id FROM execution e WHERE e.id = ANY (@ids::text[]) AND e.seq >= @from_seq::bigint
 ) x ORDER BY x.seq ASC LIMIT @lim::int
)
SELECT p.seq, p.src, (CASE p.src
  WHEN 'message' THEN (SELECT jsonb_build_object('id',mm.id,'executionId',mm.execution_id,'type',NULL,'text',to_jsonb(mm.text),'blocks',NULL,'deltaOf',NULL,'closes',NULL,'at',mm.updated_at,'sentBy',mm.sent_by,'writer',mm.payload->>'writer','attachments',mm.payload->'attachments') FROM message mm WHERE mm.id=p.rid)
  WHEN 'event' THEN (SELECT jsonb_build_object('id',ev.id,'executionId',ev.execution_id,'type',ev.type,'text',ev.payload->'text','blocks',ev.payload->'data'->'fleetNormalized'->'blocks','toolError',ev.payload->'data'->'error','toolItem',jsonb_build_object('server',ev.payload#>'{data,item,server}','error',ev.payload#>'{data,item,error}'),'deltaOf',ev.payload->'data'->'fleetNormalized'->'deltaOf','closes',ev.payload->'data'->'fleetNormalized'->'closes','at',ev.updated_at,'sentBy',ev.payload->>'sentBy','attachments',ev.payload->'attachments') FROM event ev WHERE ev.id=p.rid)
  WHEN 'event-delta' THEN (SELECT jsonb_build_object('id',ev.id,'executionId',ev.execution_id,'type',ev.type,'text',ev.payload->'text','blocks',ev.payload->'data'->'fleetNormalized'->'blocks','toolError',ev.payload->'data'->'error','toolItem',jsonb_build_object('server',ev.payload#>'{data,item,server}','error',ev.payload#>'{data,item,error}'),'deltaOf',ev.payload->'data'->'fleetNormalized'->'deltaOf','closes',ev.payload->'data'->'fleetNormalized'->'closes','at',ev.updated_at,'sentBy',ev.payload->>'sentBy','attachments',ev.payload->'attachments') FROM event ev WHERE ev.id=p.rid)
  WHEN 'question' THEN (SELECT to_jsonb(q)-'data' FROM question q WHERE q.id=p.rid)
  ELSE jsonb_build_object('id',p.rid) END)::jsonb AS v
FROM pick p ORDER BY p.seq ASC;

-- name: ThreadRowsBefore :many
-- The rows of executions @ids from seq @from_seq down, nearest first, at most @lim per kind and execution and @lim in all.
-- Two steps: the page's rows are chosen by seq alone, then only those are built (a session of 250 runs built every
-- run's rows before the limit; event_thread_rows serves the event filter from the index).
-- session_id: set when @ids are every agent run of that session. Its messages and events are then walked by seq and
-- stop at the page: a page per run read 71k event rows of a session with 3.6k runs to keep 51 (10 s).
-- event-delta: OFFSET 0 keeps the open streams on event_delta_block; walkingIndex plans with sorting off, which
-- would else read every event of every run for its seq order.
WITH pick AS (
 SELECT x.seq, x.src, x.rid FROM (
  SELECT d.seq, 'message'::text AS src, d.id AS rid FROM unnest(@ids::text[]) AS m(id), LATERAL (
   SELECT mm.seq, mm.id FROM message mm WHERE mm.execution_id=m.id AND sqlc.narg(session_id)::text IS NULL AND mm.seq <= @from_seq::bigint ORDER BY mm.seq DESC LIMIT @lim::int) d
  UNION ALL
  SELECT d.seq, 'event'::text, d.id FROM unnest(@ids::text[]) AS m(id), LATERAL (
   SELECT ev.seq, ev.id FROM event ev WHERE ev.execution_id=m.id AND sqlc.narg(session_id)::text IS NULL AND ev.seq <= @from_seq::bigint AND NOT ev.delta
   AND (ev.type='execution.ended' OR jsonb_array_length(coalesce(ev.payload->'data'->'fleetNormalized'->'blocks','[]'::jsonb))>0)
   ORDER BY ev.seq DESC LIMIT @lim::int) d
  UNION ALL
  SELECT d.seq, 'message'::text, d.id FROM (
   SELECT mm.seq, mm.id FROM (SELECT seq, id, execution_id FROM message WHERE session_id = sqlc.narg(session_id)::text AND seq <= @from_seq::bigint ORDER BY seq DESC OFFSET 0) mm
   WHERE mm.execution_id = ANY (@ids::text[]) LIMIT @lim::int) d
  UNION ALL
  SELECT d.seq, 'event'::text, d.id FROM (
   SELECT ev.seq, ev.id FROM (SELECT seq, id, execution_id, delta, type, payload FROM event WHERE session_id = sqlc.narg(session_id)::text AND seq <= @from_seq::bigint ORDER BY seq DESC OFFSET 0) ev
   WHERE ev.execution_id = ANY (@ids::text[]) AND NOT ev.delta
   AND (ev.type='execution.ended' OR jsonb_array_length(coalesce(ev.payload->'data'->'fleetNormalized'->'blocks','[]'::jsonb))>0)
   LIMIT @lim::int) d
  UNION ALL
  SELECT d.seq, 'event-delta'::text, d.id FROM unnest(@ids::text[]) AS m(id), LATERAL (
   SELECT o.seq, o.id FROM (SELECT ev.seq, ev.id FROM event ev WHERE ev.execution_id=m.id AND ev.seq <= @from_seq::bigint AND ev.delta AND ev.payload->'data'->'fleetNormalized'->>'opens'='true' OFFSET 0) o
   ORDER BY o.seq DESC LIMIT @lim::int) d
  UNION ALL
  SELECT q.seq, 'question'::text, q.id FROM question q WHERE q.execution_id = ANY (@ids::text[]) AND q.seq <= @from_seq::bigint
  UNION ALL
  SELECT e.seq, 'execution'::text, e.id FROM execution e WHERE e.id = ANY (@ids::text[]) AND e.seq <= @from_seq::bigint
 ) x ORDER BY x.seq DESC LIMIT @lim::int
)
SELECT p.seq, p.src, (CASE p.src
  WHEN 'message' THEN (SELECT jsonb_build_object('id',mm.id,'executionId',mm.execution_id,'type',NULL,'text',to_jsonb(mm.text),'blocks',NULL,'deltaOf',NULL,'closes',NULL,'at',mm.updated_at,'sentBy',mm.sent_by,'writer',mm.payload->>'writer','attachments',mm.payload->'attachments') FROM message mm WHERE mm.id=p.rid)
  WHEN 'event' THEN (SELECT jsonb_build_object('id',ev.id,'executionId',ev.execution_id,'type',ev.type,'text',ev.payload->'text','blocks',ev.payload->'data'->'fleetNormalized'->'blocks','toolError',ev.payload->'data'->'error','toolItem',jsonb_build_object('server',ev.payload#>'{data,item,server}','error',ev.payload#>'{data,item,error}'),'deltaOf',ev.payload->'data'->'fleetNormalized'->'deltaOf','closes',ev.payload->'data'->'fleetNormalized'->'closes','at',ev.updated_at,'sentBy',ev.payload->>'sentBy','attachments',ev.payload->'attachments') FROM event ev WHERE ev.id=p.rid)
  WHEN 'event-delta' THEN (SELECT jsonb_build_object('id',ev.id,'executionId',ev.execution_id,'type',ev.type,'text',ev.payload->'text','blocks',ev.payload->'data'->'fleetNormalized'->'blocks','toolError',ev.payload->'data'->'error','toolItem',jsonb_build_object('server',ev.payload#>'{data,item,server}','error',ev.payload#>'{data,item,error}'),'deltaOf',ev.payload->'data'->'fleetNormalized'->'deltaOf','closes',ev.payload->'data'->'fleetNormalized'->'closes','at',ev.updated_at,'sentBy',ev.payload->>'sentBy','attachments',ev.payload->'attachments') FROM event ev WHERE ev.id=p.rid)
  WHEN 'question' THEN (SELECT to_jsonb(q)-'data' FROM question q WHERE q.id=p.rid)
  ELSE jsonb_build_object('id',p.rid) END)::jsonb AS v
FROM pick p ORDER BY p.seq DESC;

-- name: ThreadRowsSearch :many
-- ThreadRowsBefore with only the messages and events whose text matches the ILIKE pattern @pattern (thread_search): a
-- message by its text, an event by its blocks' text, names and tool input and output.
SELECT x.seq, x.src, x.v FROM (
 SELECT d.seq, d.src, d.v FROM unnest(@ids::text[]) AS m(id), LATERAL (
  SELECT mm.seq, 'message'::text AS src, jsonb_build_object('id',mm.id,'executionId',mm.execution_id,'type',NULL,'text',to_jsonb(mm.text),'blocks',NULL,'deltaOf',NULL,'closes',NULL,'at',mm.updated_at,'sentBy',mm.sent_by,'writer',mm.payload->>'writer','attachments',mm.payload->'attachments') AS v
  FROM message mm WHERE mm.execution_id=m.id AND mm.seq <= @from_seq::bigint AND mm.text ILIKE @pattern::text ORDER BY mm.seq DESC LIMIT @lim::int) d
 UNION ALL
 SELECT d.seq, d.src, d.v FROM unnest(@ids::text[]) AS m(id), LATERAL (
  SELECT ev.seq, 'event'::text AS src, jsonb_build_object('id',ev.id,'executionId',ev.execution_id,'type',ev.type,'text',ev.payload->'text','blocks',ev.payload->'data'->'fleetNormalized'->'blocks','toolError',ev.payload->'data'->'error','toolItem',jsonb_build_object('server',ev.payload#>'{data,item,server}','error',ev.payload#>'{data,item,error}'),'deltaOf',ev.payload->'data'->'fleetNormalized'->'deltaOf','closes',ev.payload->'data'->'fleetNormalized'->'closes','at',ev.updated_at,'sentBy',ev.payload->>'sentBy','attachments',ev.payload->'attachments') AS v
  FROM event ev WHERE ev.execution_id=m.id AND ev.seq <= @from_seq::bigint AND NOT ev.delta
   AND (ev.type='execution.ended' OR jsonb_array_length(coalesce(ev.payload->'data'->'fleetNormalized'->'blocks','[]'::jsonb))>0)
  AND (SELECT string_agg(concat_ws(' ',b->>'markdown',b->>'name',(b->'input')::text,(b->'output')::text),' ')
   FROM jsonb_array_elements(coalesce(ev.payload->'data'->'fleetNormalized'->'blocks','[]'::jsonb)) b) ILIKE @pattern::text
  ORDER BY ev.seq DESC LIMIT @lim::int) d

) x ORDER BY x.seq DESC LIMIT @lim::int;

-- name: ThreadRowsSearchSession :many
-- Session-scoped thread_search: walk message_session and event_session backward with an OFFSET 0 fence
-- so Postgres stops at @lim matches instead of scanning every execution in large bot sessions.
SELECT x.seq, x.src, x.v FROM (
 (
  SELECT mm.seq, 'message'::text AS src, jsonb_build_object('id',mm.id,'executionId',mm.execution_id,'type',NULL,'text',to_jsonb(mm.text),'blocks',NULL,'deltaOf',NULL,'closes',NULL,'at',mm.updated_at,'sentBy',mm.sent_by,'writer',mm.payload->>'writer','attachments',mm.payload->'attachments') AS v
  FROM (SELECT * FROM message WHERE session_id = sqlc.arg(session_id)::text AND seq <= @from_seq::bigint ORDER BY seq DESC OFFSET 0) mm
  WHERE mm.execution_id = ANY(@ids::text[]) AND mm.text ILIKE @pattern::text
  LIMIT @lim::int
 )
 UNION ALL
 (
  SELECT ev.seq, 'event'::text AS src, jsonb_build_object('id',ev.id,'executionId',ev.execution_id,'type',ev.type,'text',ev.payload->'text','blocks',ev.payload->'data'->'fleetNormalized'->'blocks','toolError',ev.payload->'data'->'error','toolItem',jsonb_build_object('server',ev.payload#>'{data,item,server}','error',ev.payload#>'{data,item,error}'),'deltaOf',ev.payload->'data'->'fleetNormalized'->'deltaOf','closes',ev.payload->'data'->'fleetNormalized'->'closes','at',ev.updated_at,'sentBy',ev.payload->>'sentBy','attachments',ev.payload->'attachments') AS v
  FROM (SELECT * FROM event WHERE session_id = sqlc.arg(session_id)::text AND seq <= @from_seq::bigint ORDER BY seq DESC OFFSET 0) ev
  WHERE ev.execution_id = ANY(@ids::text[]) AND NOT ev.delta
   AND (ev.type='execution.ended' OR jsonb_array_length(coalesce(ev.payload->'data'->'fleetNormalized'->'blocks','[]'::jsonb))>0)
   AND (SELECT string_agg(concat_ws(' ',b->>'markdown',b->>'name',(b->'input')::text,(b->'output')::text),' ')
    FROM jsonb_array_elements(coalesce(ev.payload->'data'->'fleetNormalized'->'blocks','[]'::jsonb)) b) ILIKE @pattern::text
  LIMIT @lim::int
 )
) x ORDER BY x.seq DESC LIMIT @lim::int;

-- name: ThreadStreamClosed :one
-- An event of the execution closes stream @delta_of.
SELECT EXISTS (SELECT 1 FROM event WHERE NOT delta AND execution_id= @execution_id::text AND payload->'data'->'fleetNormalized'->'closes' ? @delta_of::text);

-- name: ThreadStreamBlocks :many
-- The blocks of each delta of stream @delta_of, in order.
SELECT (payload->'data'->'fleetNormalized'->'blocks')::jsonb AS blocks FROM event
WHERE delta AND execution_id= @execution_id::text AND payload->'data'->'fleetNormalized'->>'deltaOf'= @delta_of::text ORDER BY seq;

-- name: ThreadReplyRows :many
-- Read the reply parts for a handoff in one batch. An open stream sorts at its first delta, like the thread view.
SELECT execution_id, coalesce(markdown, '')::text AS markdown, delta_of FROM (
 SELECT e.execution_id::text AS execution_id, e.seq, b.ord, b.block->>'markdown' AS markdown, NULL::text AS delta_of
 FROM event e
 CROSS JOIN LATERAL jsonb_path_query(e.payload, '$.data.fleetNormalized.blocks[*] ? (@.kind == "text")') WITH ORDINALITY b(block, ord)
 WHERE NOT e.delta AND e.execution_id = ANY(@ids::text[])
   AND b.block->'kind' = '"text"'::jsonb
   AND jsonb_typeof(b.block->'markdown') = 'string' AND b.block->>'markdown' <> ''
   AND (jsonb_typeof(b.block->'role') IS DISTINCT FROM 'string' OR b.block->>'role' IN ('', 'agent'))
 UNION ALL
 SELECT e.execution_id::text, e.seq, 0, NULL::text,
   coalesce(CASE WHEN jsonb_typeof(e.payload->'data'->'fleetNormalized'->'deltaOf') = 'string'
     THEN e.payload->'data'->'fleetNormalized'->>'deltaOf' END, '')
 FROM event e WHERE e.delta AND e.execution_id = ANY(@ids::text[])
   AND e.payload->'data'->'fleetNormalized'->>'opens' = 'true'
) parts ORDER BY seq, ord;

-- name: ThreadTotal :one
-- The blocks of executions @ids, without the execution starts and open streams: messages, event blocks, questions and
-- the result block of each ended execution with stored artifacts or a linked publishing observation.
-- An event's block count is stored in the event_blocks_one and event_blocks_many indexes (thread_block_indexes.go),
-- so the sum reads no payload of a one-block event: opening every payload of a session of 240k events took 48 s.
-- Probe the sparse multi-block index per member to avoid a bitmap heap scan over a large array.
-- A scalar artifact probe can stop at the first visible match instead of hashing stored artifacts across executions.
-- A linked observation is found by its indexed source key, one probe per ended execution.
SELECT ((SELECT count(*) FROM message WHERE execution_id = ANY (@ids::text[]))
 +(SELECT count(*) FROM event WHERE NOT delta AND type IS DISTINCT FROM 'execution.ended' AND execution_id = ANY (@ids::text[]) AND jsonb_array_length(coalesce(payload->'data'->'fleetNormalized'->'blocks','[]'::jsonb)) = 1)
 +(SELECT coalesce(sum((
   SELECT sum(jsonb_array_length(coalesce(payload->'data'->'fleetNormalized'->'blocks','[]'::jsonb)))
   FROM event WHERE NOT delta AND type IS DISTINCT FROM 'execution.ended' AND execution_id = member.id
     AND jsonb_array_length(coalesce(payload->'data'->'fleetNormalized'->'blocks','[]'::jsonb)) > 1
 )),0) FROM (SELECT DISTINCT id FROM unnest(@ids::text[]) AS member(id)) member)
 +(SELECT count(*) FROM question WHERE execution_id = ANY (@ids::text[]))
 +(SELECT count(*) FROM event v WHERE NOT v.delta AND v.type='execution.ended' AND v.execution_id = ANY (@ids::text[])
   AND ((SELECT true FROM artifact a WHERE a.execution_id=v.execution_id AND a.state='stored' LIMIT 1) IS TRUE
     OR EXISTS (SELECT 1 FROM execution e JOIN audit_log p ON p.publishing_observed_source_key=md5(e.id) AND p.project_id=e.project_id AND p.value->>'sourceExecutionId'=e.id
       WHERE e.id=v.execution_id))))::bigint AS n;

-- name: ThreadOpenStreams :many
-- The streams executions @ids opened (their first delta).
SELECT execution_id::text AS execution_id, (payload->'data'->'fleetNormalized'->'deltaOf')::jsonb AS delta_of FROM event
WHERE delta AND execution_id = ANY (@ids::text[]) AND payload->'data'->'fleetNormalized'->>'opens'='true';

-- name: ThreadStoredArtifacts :many
-- An execution's results: its stored files but previews and diagnostic files; preview_id is the newest stored preview
-- of each (its thumbnail, else a video's poster), the picture the thread shows inline.
SELECT coalesce(a.legacy_id,a.id)::text AS id, a.name, a.media_type, a.size,
 coalesce((SELECT p.id FROM artifact p WHERE p.execution_id=a.execution_id AND p.derived_from_artifact_id=a.id AND p.state='stored' AND p.role IN ('thumbnail','poster')
  ORDER BY p.role='thumbnail' DESC, p.seq DESC LIMIT 1),'')::text AS preview_id
FROM artifact a WHERE a.execution_id=$1 AND a.state='stored' AND a.role NOT IN ('thumbnail','poster','diagnostic')
 AND a.name !~ '(^|/)mcp-lifecycle-' ORDER BY a.seq;

-- name: ThreadQuestion :many
-- Question @id when it belongs to one of executions @ids, as a thread row.
SELECT seq, (to_jsonb(q)-'data')::jsonb AS v FROM question q WHERE id= @id::text AND execution_id = ANY (@ids::text[]);

-- name: ThreadQuestionsSearch :many
-- The questions of executions @ids up to seq @from_seq whose text or answer matches @pattern, newest first.
SELECT seq, (to_jsonb(q)-'data')::jsonb AS v FROM question q WHERE execution_id = ANY (@ids::text[]) AND seq <= @from_seq::bigint
 AND (text ILIKE @pattern::text OR coalesce(answer,'') ILIKE @pattern::text) ORDER BY seq DESC LIMIT @lim::int;

-- name: ThreadArtifactExecution :many
SELECT execution_id FROM artifact WHERE id=$1 OR legacy_id=$1 LIMIT 1;

-- name: ThreadEventRows :many
-- Event @id (not a delta) as a thread row.
SELECT seq, CASE WHEN delta THEN 'event-delta' ELSE 'event' END::text AS src,
 jsonb_build_object('id',id,'executionId',execution_id,'type',type,'text',payload->'text','blocks',payload->'data'->'fleetNormalized'->'blocks','toolError',payload->'data'->'error','toolItem',jsonb_build_object('server',payload#>'{data,item,server}','error',payload#>'{data,item,error}'),'deltaOf',payload->'data'->'fleetNormalized'->'deltaOf','closes',payload->'data'->'fleetNormalized'->'closes','at',updated_at,'sentBy',payload->>'sentBy','attachments',payload->'attachments') AS v
FROM event WHERE id= @id::text AND NOT delta;

-- name: ThreadRowsByID :many
-- Event or message @id of executions @ids as thread rows.
SELECT seq, CASE WHEN delta THEN 'event-delta' ELSE 'event' END::text AS src,
 jsonb_build_object('id',id,'executionId',execution_id,'type',type,'text',payload->'text','blocks',payload->'data'->'fleetNormalized'->'blocks','toolError',payload->'data'->'error','toolItem',jsonb_build_object('server',payload#>'{data,item,server}','error',payload#>'{data,item,error}'),'deltaOf',payload->'data'->'fleetNormalized'->'deltaOf','closes',payload->'data'->'fleetNormalized'->'closes','at',updated_at,'sentBy',payload->>'sentBy','attachments',payload->'attachments') AS v
FROM event WHERE id= @id::text AND execution_id = ANY (@ids::text[])
UNION ALL
SELECT seq, 'message'::text AS src,
 jsonb_build_object('id',id,'executionId',execution_id,'type',NULL,'text',to_jsonb(text),'blocks',NULL,'deltaOf',NULL,'closes',NULL,'at',updated_at,'sentBy',sent_by,'writer',payload->>'writer','attachments',payload->'attachments') AS v
FROM message WHERE id= @id::text AND execution_id = ANY (@ids::text[]);

-- name: ThreadStreamOpenRows :many
-- The delta that opened stream @delta_of of an execution, as a thread row.
SELECT seq, 'event-delta'::text AS src,
 jsonb_build_object('id',id,'executionId',execution_id,'type',type,'text',payload->'text','blocks',payload->'data'->'fleetNormalized'->'blocks','toolError',payload->'data'->'error','toolItem',jsonb_build_object('server',payload#>'{data,item,server}','error',payload#>'{data,item,error}'),'deltaOf',payload->'data'->'fleetNormalized'->'deltaOf','closes',payload->'data'->'fleetNormalized'->'closes','at',updated_at,'sentBy',payload->>'sentBy','attachments',payload->'attachments') AS v
FROM event WHERE delta AND execution_id= @execution_id::text AND payload->'data'->'fleetNormalized'->>'deltaOf'= @delta_of::text AND payload->'data'->'fleetNormalized'->>'opens'='true';

-- name: ThreadPublishingResults :many
-- The newest observed request linked to each execution, refreshed from observations of that exact request.
-- A live read restricts the result to requests affected by the supplied publishing audit rows.
WITH linked AS (
  SELECT e.id AS execution_id, o.project_id, o.request_key, o.identity
  FROM execution e
  CROSS JOIN LATERAL (
    SELECT p.project_id, p.publishing_request_key AS request_key,
      jsonb_build_array(p.value->>'provider', lower(p.value->>'host'), lower(p.value->>'repo'), p.value->'number') AS identity
    FROM audit_log p
    WHERE p.project_id=e.project_id AND p.publishing_observed_source_key=md5(e.id) AND p.value->>'sourceExecutionId'=e.id
    ORDER BY p.publishing_observed_source_key, p.project_id, p.seq DESC LIMIT 1
  ) o
  WHERE e.id=ANY(@ids::text[])
)
SELECT l.execution_id, p.value FROM linked l
CROSS JOIN LATERAL (
  SELECT x.value FROM audit_log x
  WHERE x.project_id=l.project_id AND x.publishing_request_key=l.request_key
    AND jsonb_build_array(x.value->>'provider', lower(x.value->>'host'), lower(x.value->>'repo'), x.value->'number')=l.identity
  ORDER BY x.seq DESC LIMIT 1
) p
WHERE cardinality(@changed::text[])=0 OR EXISTS (
  SELECT 1 FROM audit_log c WHERE c.id=ANY(@changed::text[])
    AND c.project_id=l.project_id AND c.publishing_request_key=l.request_key
    AND jsonb_build_array(c.value->>'provider', lower(c.value->>'host'), lower(c.value->>'repo'), c.value->'number')=l.identity
);
