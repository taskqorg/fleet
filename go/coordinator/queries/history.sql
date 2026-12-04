-- name: HistoryObjectTitle :one
-- The readable name of the one object a history_view request narrows to (its scope chip): a task's code and title, a
-- conversation's title, an experiment's lab group, a bot's code, a host's id.
SELECT coalesce(
  (SELECT coalesce(t.code || ' ', '') || t.title FROM task t WHERE t.id = sqlc.narg(task_id)::text),
  (SELECT coalesce(s.title, s.code) FROM session s WHERE s.id = sqlc.narg(session_id)::text),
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

-- name: HistoryRunTitles :many
-- Refresh only fallback titles, with the usual session and task visibility rules.
SELECT a.seq, left(coalesce(coalesce(t.code || ' ', '') || t.title, nullif(s.title, ''), s.code, a.title), 300)::text AS title
FROM activity a
JOIN session s ON s.id = a.session_id
LEFT JOIN execution e ON e.id = substr(a.subject, length('execution:') + 1)
LEFT JOIN task t ON t.id = coalesce(e.task_id, a.task_id, s.task_id)
WHERE a.seq = ANY(@seqs::bigint[])
  AND (a.title IN ('', s.code)
       OR a.title = CASE coalesce(a.detail->>'executionKind', e.kind::text)
          WHEN 'pipeline_run' THEN coalesce(e.pipeline_id, 'Pipeline') || ' run'
          WHEN 'host_job' THEN 'Host job'
          ELSE coalesce(a.detail->>'harness', e.harness, 'Agent') || ' run'
       END);
