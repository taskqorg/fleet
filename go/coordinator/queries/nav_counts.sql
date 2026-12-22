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
WHERE state='open' AND question_subject_live(id, task_id, data) AND NOT coalesce(project_id,'-')=ANY(sqlc.arg(ignored)::text[])
 AND coalesce(addressed_to, '') NOT LIKE 'bot:%'
 AND class IN ('owner_action', 'owner_decision')
 AND (task_id IS NULL OR task_recovery_question_cause(kind::text, asked_by, data) IS NULL)
 AND nullif(data->'cause', 'null'::jsonb) IS NULL;

-- name: NavOutsideCount :one
-- Match the focus control's Home question and execution lists, including unassigned work ('-').
SELECT (
 (SELECT count(*) FROM question
  WHERE state = 'open' AND question_subject_live(id, task_id, data) AND NOT coalesce(project_id, '-') = ANY(sqlc.arg(excluded)::text[])
   AND coalesce(addressed_to, '') NOT LIKE 'bot:%' AND class IN ('owner_action', 'owner_decision')
   AND NOT (data ? 'taskFailureTriage')
   AND (task_id IS NULL OR task_recovery_question_cause(kind::text, asked_by, data) IS NULL))
 +
 (SELECT count(*) FROM execution_observation execution
  WHERE NOT coalesce(project_id, '-') = ANY(sqlc.arg(excluded)::text[])
   AND system_actor IS NULL AND problem IS NOT NULL AND problem NOT IN ('unknown:abandoned', 'cancelled') AND kind <> 'tool_run'
   AND NOT EXISTS (SELECT 1 FROM problem_dismissal x WHERE x.execution_id = execution.id)
   AND NOT (state IN ('succeeded', 'failed', 'cancelled') AND (problem LIKE 'unregistered host %' OR problem LIKE 'unregistered account %' OR problem LIKE 'no registered environment of project %'))
   AND NOT (kind = 'pipeline_step' AND EXISTS (SELECT 1 FROM execution r WHERE r.kind = 'pipeline_run' AND r.problem IS NOT NULL AND r.id = coalesce(execution.parent_execution_id, split_part(execution.id, ':step:', 1))))
   AND (project_id IS NULL OR EXISTS (SELECT 1 FROM definition d WHERE d.kind = 'project' AND d.id = execution.project_id)))
)::bigint AS outside;
