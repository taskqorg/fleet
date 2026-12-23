-- Project operations (projects.go): project codes, project questions, pipeline history and the prepared-read gate.
-- A project question (question_ask, or a key request) is an operator decision or secret question with the asker's request id.

-- name: ProjectsCurrentCodes :many
SELECT project_id, code FROM project_code WHERE current;

-- name: ProjectsDecisionByRequest :many
-- A project's operator decision by the asker's request id (question_ask is idempotent on it).
SELECT * FROM question WHERE kind='operator_decision' AND project_id=sqlc.arg(project_id)::text AND request_id=sqlc.arg(request_id)::text;

-- name: ProjectBlockerPMs :many
-- A recorded publishing Problem or task ownership can qualify a duty bot, whatever its profile.
WITH candidates AS (
  SELECT b.id, b.director, r.duty ? 'problems' AS problems_duty, CASE WHEN EXISTS (
    SELECT 1 FROM problem p
    WHERE p.project_id=b.project_id AND p.owner_bot_id=b.id
     AND p.source='publishing-blocker' AND p.state='open' AND p.tombstoned_at IS NULL
     AND p.data#>>'{delivery,taskId}'=sqlc.arg(task_id)::text
     AND p.data#>>'{delivery,sessionId}'=sqlc.arg(session_id)::text
     AND p.data#>>'{delivery,executionId}'=sqlc.arg(execution_id)::text
     AND nullif(p.data#>>'{delivery,headSha}', '') IS NOT NULL
  ) THEN 3 WHEN EXISTS (
    SELECT 1 FROM bot_task bt WHERE bt.task_id=sqlc.arg(task_id)::text AND bt.bot_id=b.id AND bt.project_id=b.project_id
     AND bt.link_kind IN ('created','managed') AND bt.tombstoned_at IS NULL
  ) THEN 2 WHEN EXISTS (
    SELECT 1 FROM youtrack_task yt JOIN youtrack_binding yb ON yb.id=yt.binding_id
    WHERE yt.task_id=sqlc.arg(task_id)::text AND yt.project_id=b.project_id AND yt.tombstoned_at IS NULL
     AND yb.bot_id=b.id AND yb.project_id=b.project_id AND yb.tombstoned_at IS NULL AND NOT yb.disconnected
  ) THEN 1 ELSE 0 END::integer AS affinity
  FROM bot b JOIN bot_revision r ON r.bot_id=b.id AND r.revision=b.revision
  WHERE b.project_id=sqlc.arg(project_id)::text AND (r.profile_id=sqlc.arg(profile_id)::text OR r.duty ? 'problems')
   AND b.tombstoned_at IS NULL AND NOT b.paused
)
SELECT id, director, affinity FROM candidates
WHERE affinity > 0 OR NOT problems_duty
ORDER BY affinity DESC;

-- name: ProjectsQuestionByID :many
SELECT * FROM question WHERE id=sqlc.arg(id) AND kind IN ('operator_decision','secret') AND request_id IS NOT NULL;

-- name: ProjectsQuestionHistory :many
SELECT * FROM question WHERE kind IN ('operator_decision','secret') AND request_id IS NOT NULL AND project_id=sqlc.arg(project_id)::text ORDER BY seq;

-- name: ProjectsPipelineRunPage :many
-- A project's recorded pipeline runs, oldest first, with one lookahead row.
SELECT id, seq FROM execution
WHERE kind='pipeline_run' AND data ? 'pipelineId' AND data->>'projectId'=sqlc.arg(project_id)::text
  AND seq > sqlc.arg(after_seq)::bigint
ORDER BY seq LIMIT sqlc.arg(page_size)::integer;

-- name: ProjectsLiveDefinition :one
SELECT EXISTS(SELECT 1 FROM definition WHERE kind='project' AND id=sqlc.arg(id) AND retired_at IS NULL);

-- name: ProjectCatalogueRecommendations :many
-- Read legacy and scoped recommendations for the projects in a catalogue view.
SELECT project_id, id, ''::text AS capability, method_id
FROM project_recommendation WHERE project_id = ANY(sqlc.arg(project_ids)::text[])
UNION ALL
SELECT project_id, id, capability, method_id
FROM project_recommendation_by_capability
WHERE project_id = ANY(sqlc.arg(project_ids)::text[]) AND capability <> '';

-- name: ProjectRecommendationSet :exec
INSERT INTO project_recommendation(id, project_id, method_id, actor) VALUES (@id::text, @project_id::text, @method_id::text, @actor::text)
ON CONFLICT (id) DO UPDATE SET method_id=excluded.method_id, selected_at=now(), actor=excluded.actor, updated_at=now();

-- name: ProjectCapabilityRecommendationSet :exec
INSERT INTO project_recommendation_by_capability(id, project_id, capability, method_id, actor)
VALUES (@id::text, @project_id::text, @capability::text, @method_id::text, @actor::text)
ON CONFLICT (project_id, capability) DO UPDATE
SET id=excluded.id, method_id=excluded.method_id, selected_at=now(), actor=excluded.actor, updated_at=now();

-- name: RecommendationChanges :many
-- Recommendations projects selected in the last @days days, newest first (recommendation_changes).
SELECT project_id, method_id, (extract(epoch FROM selected_at) * 1000)::bigint AS selected_at_ms, actor, capability, scoped
FROM (
 SELECT project_id, method_id, selected_at, actor, ''::text AS capability, false AS scoped
 FROM project_recommendation WHERE tombstoned_at IS NULL
 UNION ALL
 SELECT project_id, method_id, selected_at, actor, capability, true AS scoped
 FROM project_recommendation_by_capability WHERE tombstoned_at IS NULL
) recommendations
WHERE selected_at > now() - make_interval(days => @days::integer)
ORDER BY selected_at DESC, project_id;

-- name: ProjectHostPreparationLatest :many
-- Latest prepare_checkout and readiness host jobs per host for a project, with the readiness event payload when present.
SELECT DISTINCT ON (c.host_id, c.kind)
  c.host_id,
  c.kind,
  c.execution_id,
  c.status AS command_status,
  c.payload AS command_payload,
  e.state AS execution_state,
  coalesce(e.problem, '') AS execution_error,
  (extract(epoch FROM coalesce(e.ended_at, e.updated_at)) * 1000)::bigint AS observed_at_ms,
  (extract(epoch FROM coalesce(e.started_at, e.updated_at)) * 1000)::bigint AS created_at_ms,
  (
    SELECT ev.payload->'data'
    FROM event ev
    WHERE NOT ev.delta AND ev.execution_id = c.execution_id AND ev.type = 'readiness'
    ORDER BY ev.event_seq DESC, ev.seq DESC
    LIMIT 1
  )::jsonb AS readiness_data
FROM command c
JOIN execution e ON e.id = c.execution_id
WHERE c.project_id = @project_id::text
  AND c.kind IN ('prepare-checkout', 'readiness')
  AND c.payload->'payload'->>'forgeMergeProbe' IS NULL
  AND c.host_id IS NOT NULL
  AND c.tombstoned_at IS NULL
  AND e.tombstoned_at IS NULL
ORDER BY c.host_id, c.kind, c.seq DESC;

-- name: ProjectsReadinessRetryCandidates :many
-- Projects of @project_ids whose latest readiness check on some host is a finished placement check that failed: the
-- only ones the unknown-forge retry reads in full. One query for all projects, none for a project with no such check.
SELECT DISTINCT l.project_id::text AS project_id FROM (
  SELECT DISTINCT ON (c.project_id, c.host_id) c.project_id, c.payload, e.state
  FROM command c
  JOIN execution e ON e.id = c.execution_id
  WHERE c.project_id = ANY(@project_ids::text[])
    AND c.kind = 'readiness'
    AND c.payload->'payload'->>'forgeMergeProbe' IS NULL
    AND c.host_id IS NOT NULL
    AND c.tombstoned_at IS NULL
    AND e.tombstoned_at IS NULL
  ORDER BY c.project_id, c.host_id, c.seq DESC
) l
WHERE l.state = 'failed'
  AND coalesce(l.payload->'payload'->>'verifyBeforePlacement', l.payload->>'verifyBeforePlacement') = 'true';

-- name: ProjectPreparationOpenQuestion :many
-- Open owner_action preparation questions for a project (at most one by invariant).
SELECT * FROM question
WHERE project_id = @project_id::text
  AND state = 'open'
  AND tombstoned_at IS NULL
  AND data->>'ownerActionReason' = 'project_preparation'
ORDER BY seq DESC
FOR UPDATE;

-- name: ProjectPreparationQuestionUpdate :exec
UPDATE question SET text = @text::text, data = @data::jsonb WHERE id = @id::text AND state = 'open';

-- name: ProjectPreparationPendingProjects :many
-- Projects with a recent prepare_checkout or readiness command whose preparation wave may need grace reconciliation.
SELECT DISTINCT c.project_id
FROM command c
JOIN execution e ON e.id = c.execution_id
WHERE c.kind IN ('prepare-checkout', 'readiness')
  AND c.project_id IS NOT NULL
  AND c.tombstoned_at IS NULL
  AND e.tombstoned_at IS NULL
  AND e.updated_at >= now() - interval '15 minutes';
