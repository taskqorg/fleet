-- name: LiveEvidenceItems :many
-- Both selectors use the same RLS snapshot as the point. A related read receives
-- only an anchor verified as a sample in the requested group by LiveCompletedTaskSeries.
WITH runs AS MATERIALIZED (
    SELECT e.id, e.task_id, e.project_id, e.host_id, e.harness, e.state, e.started_at
    FROM execution e JOIN task t ON t.id = sqlc.narg(task_id)::text AND e.task_id = t.id
        AND e.project_id IS NOT DISTINCT FROM t.project_id
    WHERE e.kind = 'agent_run' AND e.tombstoned_at IS NULL
    UNION ALL
    SELECT e.id, t.id, e.project_id, e.host_id, e.harness, e.state, e.started_at
    FROM task t JOIN session s ON s.task_id=t.id AND s.project_id IS NOT DISTINCT FROM t.project_id
    JOIN execution e ON e.session_id=s.id AND e.project_id IS NOT DISTINCT FROM s.project_id
    WHERE t.id = sqlc.narg(task_id)::text AND s.tombstoned_at IS NULL
      AND e.task_id IS NULL AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
    UNION ALL
    SELECT e.id, t.id, e.project_id, e.host_id, e.harness, e.state, e.started_at
    FROM execution e
    LEFT JOIN session s ON e.task_id IS NULL AND s.id=e.session_id
        AND s.project_id IS NOT DISTINCT FROM e.project_id AND s.tombstoned_at IS NULL
    LEFT JOIN task t ON t.id=coalesce(e.task_id,s.task_id) AND t.project_id IS NOT DISTINCT FROM e.project_id
        AND t.tombstoned_at IS NULL
    WHERE e.id=sqlc.narg(execution_id)::text AND e.tombstoned_at IS NULL
), disk_decisions AS (
    SELECT r.id, r.execution_id, r.project_id, r.at, e.task_id, c->>'host' AS host_id
    FROM runs e JOIN route_decision r ON r.execution_id = e.id
        AND r.project_id IS NOT DISTINCT FROM e.project_id
    CROSS JOIN LATERAL jsonb_array_elements(r.candidates) c
    WHERE c->>'cause' = 'host:' || (c->>'host') || ':disk_budget'
    UNION ALL
    SELECT r.id, r.execution_id, r.project_id, r.at, t.id, c->>'host'
    FROM route_decision r JOIN execution e ON e.id = r.execution_id
        AND e.project_id IS NOT DISTINCT FROM r.project_id AND e.tombstoned_at IS NULL
    LEFT JOIN session s ON sqlc.narg(host_id)::text IS NOT NULL AND e.task_id IS NULL
        AND s.id=e.session_id AND s.project_id IS NOT DISTINCT FROM e.project_id AND s.tombstoned_at IS NULL
    LEFT JOIN task t ON sqlc.narg(host_id)::text IS NOT NULL AND t.id=coalesce(e.task_id,s.task_id)
        AND t.project_id IS NOT DISTINCT FROM e.project_id AND t.tombstoned_at IS NULL
    CROSS JOIN LATERAL jsonb_array_elements(r.candidates) c
    WHERE sqlc.narg(task_id)::text IS NULL AND sqlc.narg(execution_id)::text IS NULL AND r.at >= sqlc.arg(from_at)::timestamptz AND r.at < sqlc.arg(to_at)::timestamptz
        AND (sqlc.narg(host_id)::text IS NULL OR c->>'host'=sqlc.narg(host_id)::text)
        AND c->>'cause' = 'host:' || (c->>'host') || ':disk_budget'
        AND NOT coalesce(r.project_id, '-') = ANY(sqlc.arg(ignored)::text[])
        AND (sqlc.narg(agent_projects)::text[] IS NULL OR coalesce(r.project_id, '-') = ANY(sqlc.narg(agent_projects)::text[]))
        AND (cardinality(sqlc.arg(focus)::text[]) = 0 OR coalesce(r.project_id, '-') = ANY(sqlc.arg(focus)::text[])) <> sqlc.arg(outside_group)::boolean
), publications AS (
    SELECT a.at, a.project_id, e.task_id, e.id AS execution_id, a.value
    FROM runs e JOIN audit_log a ON a.publishing_receipt_source_key = md5(e.id)
        AND a.project_id = e.project_id
        AND coalesce(nullif(a.value->>'sourceExecutionId',''),a.value->>'executionId') = e.id
    WHERE a.field IN ('publish_draft','republish_draft','publish_draft_superseded','republish_draft_superseded')
    UNION ALL
    SELECT a.at, a.project_id, NULL::text, NULL::text, a.value
    FROM audit_log a
    WHERE sqlc.narg(host_id)::text IS NULL AND sqlc.narg(task_id)::text IS NULL AND sqlc.narg(execution_id)::text IS NULL AND a.at >= sqlc.arg(from_at)::timestamptz AND a.at < sqlc.arg(to_at)::timestamptz
        AND split_part(a.target,':',1)='publishing'
        -- Audit holders can see their old receipt. Series evidence still requires the current project grant.
        AND fleet_visible(a.project_id)
        AND a.field IN ('publish_draft','republish_draft','publish_draft_superseded','republish_draft_superseded')
        AND NOT coalesce(a.project_id, '-') = ANY(sqlc.arg(ignored)::text[])
        AND (sqlc.narg(agent_projects)::text[] IS NULL OR coalesce(a.project_id, '-') = ANY(sqlc.narg(agent_projects)::text[]))
        AND (cardinality(sqlc.arg(focus)::text[]) = 0 OR coalesce(a.project_id, '-') = ANY(sqlc.arg(focus)::text[])) <> sqlc.arg(outside_group)::boolean
), changes AS (
    SELECT 'publication' AS source, at, project_id, task_id, execution_id,
        lower(value->>'host') AS host, lower(value->>'repo') AS repo, value->>'url' AS url,
        value->>'headSha' AS head, CASE WHEN pg_input_is_valid(value->>'number','bigint') THEN (value->>'number')::bigint END AS number
    FROM publications
    WHERE coalesce(value->>'outcome','completed')='completed' AND coalesce(value->>'error','')=''
    UNION ALL
    SELECT 'task_delivery', d.stage_since, t.project_id,
        CASE WHEN coalesce(sqlc.narg(task_id)::text,sqlc.narg(execution_id)::text) IS NOT NULL THEN t.id END, NULL,
        lower(split_part(d.proof->>'url', '/', 3)), lower(d.proof->>'repo'), d.proof->>'url',
        d.proof->>'headSha', CASE WHEN pg_input_is_valid(d.proof->>'number','bigint') THEN (d.proof->>'number')::bigint END
    FROM task t JOIN task_delivery_result d ON d.task_id = t.id AND d.project_id = t.project_id
    WHERE (t.id = sqlc.narg(task_id)::text OR t.id IN (SELECT task_id FROM runs) OR (
        sqlc.narg(host_id)::text IS NULL AND sqlc.narg(task_id)::text IS NULL AND sqlc.narg(execution_id)::text IS NULL AND d.stage_since >= sqlc.arg(from_at)::timestamptz AND d.stage_since < sqlc.arg(to_at)::timestamptz
        AND NOT t.project_id = ANY(sqlc.arg(ignored)::text[])
        AND (sqlc.narg(agent_projects)::text[] IS NULL OR t.project_id = ANY(sqlc.narg(agent_projects)::text[]))
        AND (cardinality(sqlc.arg(focus)::text[]) = 0 OR t.project_id = ANY(sqlc.arg(focus)::text[])) <> sqlc.arg(outside_group)::boolean
    )) AND d.proof->>'stage' IS DISTINCT FROM 'ambiguous'
        AND d.proof->>'url' LIKE 'https://%' AND pg_input_is_valid(d.proof->>'number','bigint')
    UNION ALL
    SELECT 'delivery_history', timing.at, p.project_id, NULL, NULL,
        'github.com', 'taskqorg/fleet', p.payload->>'url', p.payload->>'headSha', p.number
    FROM delivery_pr p
    CROSS JOIN LATERAL (VALUES (p.payload->>'merged'), (p.payload->>'prCiDone'), (p.payload->>'mqCiDone'),
        (p.payload->>'released'), (p.payload->'installed'->>'coordinator')) AS events(stamp)
    CROSS JOIN LATERAL (SELECT CASE WHEN pg_input_is_valid(events.stamp,'timestamp with time zone')
        THEN events.stamp::timestamptz END AS at) timing
    WHERE sqlc.narg(host_id)::text IS NULL AND sqlc.narg(task_id)::text IS NULL AND sqlc.narg(execution_id)::text IS NULL
      AND sqlc.arg(fleet_history)::boolean AND p.project_id = 'fleet'
      AND timing.at >= sqlc.arg(from_at)::timestamptz AND timing.at < sqlc.arg(to_at)::timestamptz
    UNION ALL
    SELECT 'delivery_history', timing.at, r.project_id, NULL, NULL,
        'github.com', 'taskqorg/fleet', p.payload->>'url', p.payload->>'headSha', subject.number
    FROM delivery_run r
    CROSS JOIN LATERAL (SELECT CASE WHEN pg_input_is_valid(r.payload->>'pr','bigint')
        THEN (r.payload->>'pr')::bigint END AS number) subject
    LEFT JOIN delivery_pr p ON p.project_id=r.project_id AND p.number=subject.number
    CROSS JOIN LATERAL (SELECT CASE WHEN pg_input_is_valid(r.payload->>'completed','timestamp with time zone')
        THEN (r.payload->>'completed')::timestamptz END AS at) timing
    WHERE sqlc.narg(host_id)::text IS NULL AND sqlc.narg(task_id)::text IS NULL AND sqlc.narg(execution_id)::text IS NULL
      AND sqlc.arg(fleet_history)::boolean AND r.project_id = 'fleet' AND subject.number > 0
      AND timing.at >= sqlc.arg(from_at)::timestamptz AND timing.at < sqlc.arg(to_at)::timestamptz
), unique_changes AS (
    SELECT DISTINCT ON (host,repo,number) * FROM changes
    WHERE host <> '' AND repo <> '' AND number > 0
    ORDER BY host,repo,number, CASE source WHEN 'delivery_history' THEN 0 WHEN 'task_delivery' THEN 1 ELSE 2 END, at DESC NULLS LAST, project_id, execution_id
), items AS (
    SELECT 'execution:' || e.id AS key, jsonb_build_object('kind','execution','source','execution',
        'at',e.started_at,'projectId',e.project_id,'taskId',e.task_id,'executionId',e.id,
        'hostId',h.host_id,'harness',e.harness,'status',e.state) AS item
    FROM runs e LEFT JOIN host h ON h.host_id = e.host_id
    UNION ALL
    SELECT DISTINCT 'refusal:' || d.id || ':' || h.host_id, jsonb_build_object('kind','disk_refusal','source','route_decision',
        'at',d.at,'projectId',d.project_id,'taskId',d.task_id,'executionId',d.execution_id,'hostId',h.host_id,'status','disk_budget')
    FROM disk_decisions d JOIN host h ON h.host_id = d.host_id
    UNION ALL
    SELECT 'pr:' || c.host || ':' || c.repo || ':' || c.number, jsonb_build_object('kind','pull_request','source',c.source,
        'at',c.at,'projectId',c.project_id,'taskId',c.task_id,'url',c.url,'headSha',c.head,
        'change',jsonb_build_object('host',c.host,'repo',c.repo,'number',c.number))
    FROM unique_changes c
    UNION ALL
    SELECT 'gap:change', jsonb_build_object('kind','gap','source','task_delivery','name','pull_request',
        'status',CASE WHEN d.proof->>'stage' = 'ambiguous' THEN 'ambiguous' ELSE 'unavailable' END,
        'taskId',t.id,'projectId',t.project_id)
    FROM task t LEFT JOIN task_delivery_result d ON d.task_id = t.id AND d.project_id = t.project_id
    WHERE (t.id = sqlc.narg(task_id)::text OR t.id IN (SELECT task_id FROM runs))
        AND (d.proof->>'stage' = 'ambiguous' OR NOT EXISTS (SELECT 1 FROM unique_changes))
)
SELECT key::text, jsonb_strip_nulls(item)::jsonb AS item
FROM items WHERE key COLLATE "C" > sqlc.arg(after_key)::text
    AND (sqlc.narg(only_key)::text IS NULL OR key = sqlc.narg(only_key)::text)
ORDER BY key COLLATE "C" LIMIT sqlc.arg(page_size)::integer;

-- name: LiveEvidenceChange :many
-- Resolve all explicit bindings for one change. The materialized receipt lookup
-- extracts the source ID before the join so RLS can use the execution PK.
WITH publications AS MATERIALIZED (
    SELECT a.at, a.project_id, a.value,
        coalesce(nullif(a.value->>'sourceExecutionId',''),a.value->>'executionId') AS execution_id
    FROM audit_log a
    WHERE a.publishing_target='publishing:' || sqlc.arg(repo)::text
      AND a.publishing_number=sqlc.arg(number_text)::text AND lower(a.value->>'host')=sqlc.arg(host)::text
      AND a.field IN ('publish_draft','republish_draft','publish_draft_superseded','republish_draft_superseded')
      AND coalesce(a.value->>'outcome','completed')='completed' AND coalesce(a.value->>'error','')=''
      AND NOT coalesce(a.project_id, '-') = ANY(sqlc.arg(ignored)::text[])
      AND (sqlc.narg(agent_projects)::text[] IS NULL OR coalesce(a.project_id, '-') = ANY(sqlc.narg(agent_projects)::text[]))
      AND (cardinality(sqlc.arg(focus)::text[]) = 0 OR coalesce(a.project_id, '-') = ANY(sqlc.arg(focus)::text[])) <> sqlc.arg(outside_group)::boolean
), links AS (
    SELECT t.id AS task_id, p.project_id, e.id AS execution_id, p.at, p.value AS receipt, NULL::jsonb AS proof
    FROM publications p JOIN execution e ON e.id=p.execution_id AND e.project_id=p.project_id
    LEFT JOIN session s ON s.id=e.session_id AND s.project_id=p.project_id AND s.tombstoned_at IS NULL
    LEFT JOIN task t ON t.id=coalesce(e.task_id,s.task_id) AND t.project_id=p.project_id AND t.tombstoned_at IS NULL
    WHERE e.tombstoned_at IS NULL
      AND (sqlc.narg(task_id)::text IS NULL OR t.id=sqlc.narg(task_id)::text)
    UNION ALL
    SELECT t.id, t.project_id, NULL, d.stage_since, NULL, d.proof
    FROM task_delivery_result d JOIN task t ON t.id=d.task_id AND t.project_id=d.project_id
    WHERE d.proof->>'stage' IS DISTINCT FROM 'ambiguous'
      AND d.proof->>'url' LIKE 'https://%' AND lower(split_part(d.proof->>'url','/',3))=sqlc.arg(host)::text
      AND lower(d.proof->>'repo')=sqlc.arg(repo)::text AND d.proof->>'number'=sqlc.arg(number_text)::text
      AND NOT t.project_id = ANY(sqlc.arg(ignored)::text[])
      AND (sqlc.narg(agent_projects)::text[] IS NULL OR t.project_id = ANY(sqlc.narg(agent_projects)::text[]))
      AND (cardinality(sqlc.arg(focus)::text[]) = 0 OR t.project_id = ANY(sqlc.arg(focus)::text[])) <> sqlc.arg(outside_group)::boolean
      AND (sqlc.narg(task_id)::text IS NULL OR t.id=sqlc.narg(task_id)::text)
)
SELECT DISTINCT ON (links.task_id,links.execution_id)
       coalesce(links.task_id,'')::text AS task_id, coalesce(project_id,'-')::text AS project_id, coalesce(links.execution_id,'')::text AS execution_id, at, receipt, proof
FROM links ORDER BY links.task_id, links.execution_id, at DESC;

-- name: LiveEvidenceDelivery :many
WITH pull AS (
    SELECT p.payload FROM delivery_pr p WHERE p.project_id = sqlc.arg(project_id)::text AND p.number=sqlc.arg(number)::bigint
)
SELECT 'pull'::text AS kind, payload FROM pull
UNION ALL
SELECT 'run', r.payload FROM delivery_run r
WHERE r.project_id = sqlc.arg(project_id)::text AND r.payload->>'pr'=sqlc.arg(number)::bigint::text
UNION ALL
SELECT 'release', r.payload FROM delivery_release r CROSS JOIN pull p
WHERE r.project_id = sqlc.arg(project_id)::text AND r.tag=p.payload->>'release';

-- name: LiveEvidenceHosts :many
SELECT host_id FROM host WHERE host_id=ANY(sqlc.arg(host_ids)::text[]);
