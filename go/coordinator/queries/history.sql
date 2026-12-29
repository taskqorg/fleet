-- name: HistoryObjectTitle :one
-- The readable name of the one object a history_view request narrows to (its scope chip): a task's code and title, a
-- conversation's title, an experiment's lab group, a bot's code, a host's id.
SELECT coalesce(
  (SELECT coalesce(t.code || ' ', '') || t.title FROM task t WHERE t.id = sqlc.narg(task_id)::text),
  (SELECT coalesce(nullif(nullif(s.title, ''), 'Conversation'),
    nullif(concat_ws(' · ', s.code, coalesce(nullif(concat_ws(' ', t.code, t.title), ''), r.name)), ''))
   FROM session s
   LEFT JOIN task t ON t.id = s.task_id
   LEFT JOIN bot b ON b.id = s.bot_id
   LEFT JOIN bot_revision r ON r.bot_id = b.id AND r.revision = b.revision
   WHERE s.id = sqlc.narg(session_id)::text),
  (SELECT coalesce(x.title, x.lab_group, x.goal, x.kind::text) FROM experiment x WHERE x.id = sqlc.narg(experiment_id)::text),
  (SELECT coalesce(b.code, b.id) FROM bot b WHERE b.id = sqlc.narg(bot_id)::text),
  sqlc.narg(host_id)::text,
  '')::text AS title;

-- name: HistoryBotNames :many
-- Current bot names for resolving raw bot UUID actors in history entries (OR-38).
SELECT b.id::text AS id, r.name::text AS name
FROM bot b
JOIN bot_revision r ON r.bot_id = b.id AND r.revision = b.revision
WHERE b.id = ANY(@ids::text[]);

-- name: HistoryChangedNames :many
-- The names of the things that changed settings, access and hosts are about, by audit target (OR-38). Row security leaves out
-- what the caller may not see. A person group has none: sqlHistoryPage gives only the groups that person_groups gives, and
-- a name is read only for an entry on the page.
SELECT ('bot:' || b.id)::text AS target, r.name::text AS name
FROM bot b JOIN bot_revision r ON r.bot_id = b.id AND r.revision = b.revision WHERE b.id = ANY(@ids::text[])
UNION ALL SELECT 'trigger:' || id, name FROM trigger WHERE id = ANY(@ids::text[])
UNION ALL SELECT 'account:' || id, coalesce(name, '') FROM managed_account WHERE id = ANY(@ids::text[])
UNION ALL SELECT 'host:' || host_id, coalesce(payload->>'name', '') FROM host WHERE host_id = ANY(@ids::text[])
UNION ALL SELECT 'person-group:' || id, name FROM person_group WHERE id = ANY(@ids::text[])
UNION ALL SELECT 'agent-connection:' || id, label FROM agent_connection WHERE id = ANY(@ids::text[])
UNION ALL SELECT 'access-grant:' || id, 'of ' || project_id || ' to ' || kind || coalesce(' on ' || server_id, '')
FROM access_grant WHERE id = ANY(@ids::text[]);

-- name: BotNames :many
SELECT r.name FROM bot b JOIN bot_revision r ON r.bot_id = b.id AND r.revision = b.revision WHERE b.tombstoned_at IS NULL;

-- name: HistoryExecutionActors :many
-- Both execution and bot lookup use the caller's visibility. bot_name: the bot the run works for, as ExecutionBot reads it
-- (an empty works_for_bot_id is nobody), by its name when the run started. bot_talk: the run is the bot's own conversation. number: which run of its task it is,
-- reviews included. The task's id is a CASE: under row security PostgreSQL does not trust coalesce() to be leakproof and read every task for each run.
SELECT e.id, coalesce(e.harness, '')::text AS harness, coalesce(r.name, '')::text AS bot_name, (coalesce(e.bot_id, s.bot_id) IS NOT NULL)::bool AS bot_talk,
 coalesce(e.directed_by, s.directed_by, '')::text AS directed_by, coalesce(t.code, '')::text AS task_code,
 (SELECT count(*) FROM execution n
  WHERE (n.task_id = t.id OR n.review_task_id = t.id) AND n.kind = 'agent_run' AND n.seq <= e.seq)::bigint AS number
FROM execution e
LEFT JOIN session s ON s.id = e.session_id
LEFT JOIN task t ON t.id = CASE WHEN e.task_id IS NOT NULL THEN e.task_id ELSE e.review_task_id END
LEFT JOIN bot b ON b.id = coalesce(e.works_for_bot_id, e.bot_id, e.spend_bot_id, s.bot_id)
LEFT JOIN LATERAL (SELECT v.name FROM bot_revision v WHERE v.bot_id = b.id
 ORDER BY v.created_at <= coalesce(e.started_at, now()) DESC, v.revision DESC LIMIT 1) r ON true
WHERE e.id = ANY(@ids::text[]);

-- name: HistoryRevisions :many
-- The texts of saved definitions, by "<kind>/<id> <revision>": what a saved revision changed is read from it and the one before.
SELECT (kind || '/' || id || ' ' || revision)::text AS saved, content FROM definition_revision
WHERE (kind || '/' || id || ' ' || revision) = ANY(@saved::text[]);

-- name: HistoryRunTitles :many
-- Refresh only fallback titles, with the usual session and task visibility rules.
WITH picked AS MATERIALIZED (
  SELECT a.seq, a.title, a.detail, a.session_id, a.experiment_id, a.task_id, a.bot_id,
    substr(a.subject, length('execution:') + 1) AS run_id
  FROM activity a WHERE a.seq = ANY(@seqs::bigint[])
)
SELECT a.seq, left(CASE
  WHEN a.experiment_id IS NOT NULL THEN coalesce(coalesce(x.title, x.lab_group, x.goal, x.kind::text) || ' trial', 'Trial')
  WHEN nullif(nullif(s.title, ''), 'Conversation') IS NULL
  THEN coalesce(nullif(concat_ws(' · ', s.code, coalesce(nullif(concat_ws(' ', t.code, t.title), ''), r.name)), ''),
                nullif(nullif(a.title, ''), 'Conversation'), 'Agent run')
  ELSE coalesce(coalesce(t.code || ' ', '') || t.title, s.title)
END, 300)::text AS title
FROM picked a
LEFT JOIN session s ON s.id = a.session_id
LEFT JOIN experiment x ON x.id = a.experiment_id
-- Read each execution and bot by key under row security. An inline substr() or coalesce() prevents the index lookup.
LEFT JOIN LATERAL (
  SELECT run.task_id, run.bot_id, run.kind, run.pipeline_id, run.harness FROM execution run WHERE run.id = a.run_id LIMIT 1
) e ON true
LEFT JOIN task t ON t.id = CASE WHEN e.task_id IS NOT NULL THEN e.task_id WHEN a.task_id IS NOT NULL THEN a.task_id ELSE s.task_id END
LEFT JOIN LATERAL (
  SELECT bot.id, bot.revision FROM bot
  WHERE bot.id = CASE WHEN e.bot_id IS NOT NULL THEN e.bot_id WHEN a.bot_id IS NOT NULL THEN a.bot_id ELSE s.bot_id END
  LIMIT 1
) b ON true
LEFT JOIN bot_revision r ON r.bot_id = b.id AND r.revision = b.revision
WHERE (nullif(nullif(s.title, ''), 'Conversation') IS NULL OR a.title IN ('', 'Conversation', s.code)
       OR a.title = CASE coalesce(a.detail->>'executionKind', e.kind::text)
          WHEN 'pipeline_run' THEN coalesce(e.pipeline_id, 'Pipeline') || ' run'
          WHEN 'host_job' THEN 'Host job'
          ELSE coalesce(a.detail->>'harness', e.harness, 'Agent') || ' run'
       END);

-- name: HistoryCallFacts :many
-- Stored HTTP status and duration, and the requested code when the caller may see what it names. A code that names
-- nothing visible is told only to a caller who sees every project.
SELECT e.id, coalesce(e.data->>'status', '')::text AS status,
 coalesce(e.data->>'ms', '')::text AS ms,
 (CASE WHEN fleet_visible(NULL) OR EXISTS (SELECT 1 FROM entity_code c WHERE c.code = e.data->>'asked' AND fleet_visible(c.project_id))
  OR EXISTS (SELECT 1 FROM problem p WHERE p.seq = (CASE WHEN e.data->>'asked' LIKE 'P-%' THEN substr(e.data->>'asked', 3)::bigint END))
  THEN coalesce(e.data->>'asked', '') ELSE '' END)::text AS asked
FROM execution e WHERE e.id = ANY(@ids::text[]);

-- name: HistoryOutsideSessions :many
SELECT id, person_email, client_claim FROM agent_connection WHERE id = ANY(@ids::text[]);

-- name: HistorySessionStated :many
SELECT DISTINCT ON (target) target, (value #>> '{}')::text AS stated FROM audit_log
WHERE target = ANY(@targets::text[]) AND field = @field::text ORDER BY target, seq DESC;

-- name: SessionStated :many
-- What outside sessions stated and the signatures they had, oldest first (signature.go).
SELECT target, field, at, value FROM audit_log
WHERE target = ANY(@targets::text[]) AND field IN ('title', 'machine', 'signature') ORDER BY seq;

-- name: LiveSignatures :many
-- The sessions that called in the last hour, with the signature each has now: what a started coordinator does not know yet.
SELECT c.session::text AS session, (s.value->>'text')::text AS text, c.last::timestamptz AS last
FROM (SELECT (e.data->>'agentConnectionId') || '/' || split_part(e.data->>'mcpSessionId', '.', 1) AS session, max(e.ended_at) AS last FROM execution e
 WHERE e.ended_at > now() - interval '1 hour' AND e.kind = 'tool_run' AND e.data ? 'agentConnectionId' GROUP BY 1) c
JOIN LATERAL (SELECT a.value FROM audit_log a WHERE a.target = 'agent-session:' || c.session AND a.field = 'signature' ORDER BY a.seq DESC LIMIT 1) s ON true;

-- name: HistoryOutsideActs :many
-- The newest act of each kind that an outside session or a run did to these tasks and their questions, and who asked and answered
-- these subjects: questions, also those without a task, and access grants. If a closed question or task can ever be opened again, the newest act of anyone
-- must come first.
SELECT DISTINCT ON (subject, verb) subject, verb, actor::text AS actor, at::timestamptz AS at FROM (
 SELECT subject, verb, actor, at, seq FROM activity WHERE task_id = ANY(@task_ids::text[]) AND kind IN ('task', 'question')
 UNION ALL
 SELECT subject, verb, actor, at, seq FROM activity WHERE subject = ANY(@subjects::text[]) AND kind = 'question'
 UNION ALL
 SELECT target, value #>> '{}', actor, at, seq FROM audit_log WHERE target = ANY(@subjects::text[]) AND field = 'state' AND value IN ('"asked"', '"answered"')
) act WHERE actor LIKE 'agent-connection:%' OR actor LIKE 'execution:%'
ORDER BY subject, verb, seq DESC;
