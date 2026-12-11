-- Navigation counters (nav_counts.go).

-- name: NavResultsCount :one
-- The Results counter: results created since, not tombstoned, outside the ignored projects ('-' is no project); in_focus
-- counts those in the focus (every one without a focus).
SELECT (count(*) FILTER (WHERE cardinality(sqlc.arg(focus)::text[])=0 OR coalesce(project_id,'-')=ANY(sqlc.arg(focus)::text[])))::bigint AS in_focus,
 count(*)::bigint AS total
FROM artifact WHERE tombstoned_at IS NULL AND created_at>=sqlc.arg(since) AND NOT coalesce(project_id,'-')=ANY(sqlc.arg(ignored)::text[]);

-- name: NavQuestionsCount :one
-- Match TaskQuestions with people_only and include_failure_triage, plus the Questions page's exclusion of operational problems (cause).
-- Read under the caller's question policies, including the direct addressee's visibility.
SELECT (count(*) FILTER (WHERE cardinality(sqlc.arg(focus)::text[])=0 OR coalesce(project_id,'-')=ANY(sqlc.arg(focus)::text[])))::bigint AS in_focus,
 count(*)::bigint AS total
FROM question
WHERE state='open' AND NOT coalesce(project_id,'-')=ANY(sqlc.arg(ignored)::text[])
 AND coalesce(addressed_to, '') NOT LIKE 'bot:%'
 AND class IN ('owner_action', 'owner_decision')
 AND kind <> 'acceptance'
 AND (task_id IS NULL OR task_recovery_question_cause(kind::text, asked_by, data) IS NULL)
 AND nullif(data->'cause', 'null'::jsonb) IS NULL;
