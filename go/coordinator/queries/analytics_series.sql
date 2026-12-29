-- name: LiveExecutionSeries :many
-- Apply current execution RLS and exclusions before either side of a Focus, observation joins or evidence.
WITH bounds AS (
 SELECT 'hour'::text AS kind, hour AS from_at, hour + interval '1 hour' AS to_at
 FROM generate_series(sqlc.arg(win_from)::timestamptz,
     sqlc.arg(win_to)::timestamptz - interval '1 hour', interval '1 hour') AS b(hour)
 UNION ALL
 SELECT 'current', date_bin('1 hour', sqlc.arg(as_of)::timestamptz, 'epoch'::timestamptz), sqlc.arg(as_of)::timestamptz
 WHERE sqlc.narg(after_execution_id)::text IS NULL
 UNION ALL
 SELECT 'recent', sqlc.arg(as_of)::timestamptz - interval '15 minutes', sqlc.arg(as_of)::timestamptz
 WHERE sqlc.narg(after_execution_id)::text IS NULL
), edges AS (
 -- Replay windows and the current observations can be far apart.
 SELECT min(from_at) AS lo, max(to_at) AS hi FROM bounds GROUP BY kind
), observation_edges AS MATERIALIZED (
 SELECT lo, hi, date_bin('1 hour', lo, 'epoch'::timestamptz) AS first_hour
 FROM edges WHERE sqlc.arg(metric)::text = 'tokens_observed'
), observed_execution_ids AS MATERIALIZED (
 -- Find observable executions once. Correlated lookups here would repeat source RLS for each execution and window.
 SELECT v.execution_id
 FROM observation_edges w JOIN event v ON v.at >= w.lo AND v.at < w.hi
 -- Raw usage frames are on the existing event_payload_pending index.
 WHERE NOT v.delta AND v.type = 'usage.observation' AND v.frame_digest IS NULL AND v.archive_sha256 IS NULL
 UNION
 SELECT v.execution_id
 FROM observation_edges w JOIN event v ON v.at >= w.lo AND v.at < w.hi
 WHERE NOT v.delta AND v.type = 'usage.observation' AND v.archive_sha256 IS NOT NULL
   AND date_bin('1 hour', v.at, 'epoch'::timestamptz) <> date_bin('1 hour', v.updated_at, 'epoch'::timestamptz)
 UNION
 SELECT a.execution_id
 FROM observation_edges w JOIN usage_observation_hour a ON a.hour >= w.first_hour AND a.hour < w.hi
), eligible AS MATERIALIZED (
 SELECT DISTINCT e.id, e.project_id, e.kind, e.started_at, e.ended_at, e.observation,
   (e.kind='tool_run' AND e.data ? 'usageKey') AS provider_job,
   (cardinality(sqlc.arg(focus)::text[]) = 0 OR coalesce(e.project_id, '-') = ANY(sqlc.arg(focus)::text[])) AS in_focus,
   CASE
     WHEN e.ended_at IS NOT NULL AND e.observation = 'confirmed' THEN e.ended_at
     WHEN e.last_seen_at IS NOT NULL AND (e.ended_at IS NOT NULL OR (e.state = 'running' AND e.observation = 'confirmed'))
     THEN least(e.ended_at, e.last_seen_at)
   END AS observed_end
 FROM execution e LEFT JOIN observed_execution_ids o ON o.execution_id = e.id
 CROSS JOIN edges w
 WHERE e.tombstoned_at IS NULL AND e.system_actor IS NULL
   -- The metric's own interval test below cannot use an index. Every metric needs a run that started, ended or was
   -- observed since the earliest edge, or is still open, so read only those.
   AND (e.started_at >= least(sqlc.arg(win_from)::timestamptz, date_bin('1 hour', sqlc.arg(as_of)::timestamptz, 'epoch'::timestamptz), sqlc.arg(as_of)::timestamptz - interval '15 minutes')
     OR e.ended_at >= least(sqlc.arg(win_from)::timestamptz, date_bin('1 hour', sqlc.arg(as_of)::timestamptz, 'epoch'::timestamptz), sqlc.arg(as_of)::timestamptz - interval '15 minutes')
     OR e.ended_at IS NULL OR e.id = ANY (ARRAY(SELECT execution_id FROM observed_execution_ids)))
   AND NOT coalesce(e.project_id, '-') = ANY(sqlc.arg(ignored)::text[])
   AND (sqlc.narg(agent_projects)::text[] IS NULL OR coalesce(e.project_id, '-') = ANY(sqlc.narg(agent_projects)::text[]))
   AND CASE sqlc.arg(metric)::text
    WHEN 'executions_working' THEN e.kind = 'agent_run' AND e.started_at < w.hi AND (e.ended_at > w.lo OR e.ended_at IS NULL)
    WHEN 'spend_observed' THEN e.kind NOT IN ('pipeline_run','pipeline_step')
      AND e.started_at < w.hi AND (e.ended_at > w.lo OR e.ended_at IS NULL OR e.started_at >= w.lo)
    WHEN 'tokens_observed' THEN e.kind NOT IN ('pipeline_run','pipeline_step')
      AND (e.started_at < w.hi AND (e.ended_at >= w.lo OR e.ended_at IS NULL)
        OR o.execution_id IS NOT NULL)
    ELSE e.kind NOT IN ('pipeline_run','pipeline_step') AND e.started_at >= w.lo AND e.started_at < w.hi
   END
), counts AS (
 SELECT b.kind, b.from_at, e.id, e.in_focus, e.started_at, e.ended_at, e.observed_end
 FROM bounds b JOIN eligible e ON CASE sqlc.arg(metric)::text
   WHEN 'executions_working' THEN e.started_at < b.to_at AND e.observed_end > greatest(e.started_at, b.from_at)
   ELSE false END
), usage_source AS MATERIALIZED (
 SELECT e.id, e.project_id, e.started_at, e.ended_at,
   (e.kind='tool_run' AND NOT e.provider_job AND e.observation='confirmed' AND e.ended_at >= e.started_at) IS TRUE AS synchronous_call,
   (e.ended_at IS NOT NULL AND e.observation='confirmed') AS final,
   t.tokens_input AS tin, t.tokens_output AS tout, t.tokens_cache_read AS cr, t.tokens_cache_write AS cw
 FROM eligible e
 LEFT JOIN execution_totals t ON t.execution_id=e.id AND t.project_id IS NOT DISTINCT FROM e.project_id
 LEFT JOIN execution_spend s ON s.execution_id=e.id AND s.project_id IS NOT DISTINCT FROM e.project_id
 WHERE sqlc.arg(metric)::text IN ('tokens_started','tokens_observed') AND e.in_focus
   AND (e.kind = 'agent_run' OR (e.kind = 'child_agent' AND t.execution_id IS NOT NULL)
        OR s.model IS NOT NULL OR num_nonnulls(t.tokens_input,t.tokens_output,t.tokens_cache_read,t.tokens_cache_write) > 0)
), rebucket AS MATERIALIZED (
 -- Legacy archive buckets use receipt time. Replay the retained summaries for executions whose clocks cross an hour.
 SELECT DISTINCT u.id FROM usage_source u JOIN event v
   ON v.execution_id=u.id AND v.project_id IS NOT DISTINCT FROM u.project_id
 WHERE NOT v.delta AND v.type='usage.observation' AND v.archive_sha256 IS NOT NULL
   AND date_bin('1 hour',v.at,'epoch'::timestamptz) <> date_bin('1 hour',v.updated_at,'epoch'::timestamptz)
), observations AS MATERIALIZED (
 -- For each execution, archived frames supply either retained summaries or the archive buckets.
 SELECT u.id, v.at AS observed_at, false AS archived, c.input_tokens, c.output_tokens, c.cache_read_tokens, c.cache_write_tokens
 FROM usage_source u JOIN event v ON v.execution_id=u.id AND v.project_id IS NOT DISTINCT FROM u.project_id
 CROSS JOIN LATERAL fleet_usage_counts(v.payload #> '{data,fleetNormalized,nativeUsage,last}') AS c(input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens)
 WHERE NOT v.delta AND v.type='usage.observation'
   AND (v.archive_sha256 IS NULL OR u.id IN (SELECT id FROM rebucket))
   AND v.payload #>> '{data,fleetNormalized,lifecycle}' = 'usage.observation'
   AND jsonb_typeof(v.payload #> '{data,fleetNormalized,nativeUsage,last}')='object'
 UNION ALL
 SELECT u.id, a.hour, true, a.input_tokens, a.output_tokens, a.cache_read_tokens, a.cache_write_tokens
 FROM usage_source u JOIN usage_observation_hour a ON a.execution_id=u.id
 WHERE u.id NOT IN (SELECT id FROM rebucket)
 UNION ALL
 SELECT u.id,u.ended_at,false,u.tin,u.tout,u.cr,u.cw
 FROM usage_source u WHERE u.synchronous_call
), reconciled AS MATERIALIZED (
 SELECT u.id,u.started_at,u.ended_at,u.final,u.tin,u.tout,u.cr,u.cw,
   sum(o.input_tokens)::bigint AS observed_input, sum(o.output_tokens)::bigint AS observed_output,
   sum(o.cache_read_tokens)::bigint AS observed_read, sum(o.cache_write_tokens)::bigint AS observed_write
 FROM usage_source u LEFT JOIN observations o ON o.id=u.id
 GROUP BY u.id,u.started_at,u.ended_at,u.final,u.tin,u.tout,u.cr,u.cw
), observed_in_interval AS (
 SELECT b.kind, b.from_at, o.id,
   sum(o.input_tokens)::bigint AS tin, sum(o.output_tokens)::bigint AS tout,
   sum(o.cache_read_tokens)::bigint AS cr, sum(o.cache_write_tokens)::bigint AS cw
 FROM bounds b JOIN observations o ON o.observed_at >= b.from_at AND o.observed_at < b.to_at
   AND (NOT o.archived OR o.observed_at + interval '1 hour' <= b.to_at)
 WHERE sqlc.arg(metric)::text = 'tokens_observed'
 GROUP BY b.kind, b.from_at, o.id
), token_samples AS MATERIALIZED (
 SELECT b.kind, b.from_at, u.id,
   CASE WHEN sqlc.arg(metric)::text = 'tokens_started' THEN u.tin WHEN u.observed_input <= u.tin OR u.tin IS NULL THEN o.tin END AS tin,
   CASE WHEN sqlc.arg(metric)::text = 'tokens_started' THEN u.tout WHEN u.observed_output <= u.tout OR u.tout IS NULL THEN o.tout END AS tout,
   CASE WHEN sqlc.arg(metric)::text = 'tokens_started' THEN u.cr WHEN u.observed_read <= u.cr OR u.cr IS NULL THEN o.cr END AS cr,
   CASE WHEN sqlc.arg(metric)::text = 'tokens_started' THEN u.cw WHEN u.observed_write <= u.cw OR u.cw IS NULL THEN o.cw END AS cw,
   rem.tin AS untimed_input, rem.tout AS untimed_output, rem.cr AS untimed_read, rem.cw AS untimed_write,
   (u.tin IS NULL OR u.tout IS NULL OR NOT u.final
     OR u.observed_input > u.tin OR u.observed_output > u.tout OR u.observed_read > u.cr OR u.observed_write > u.cw) IS TRUE AS incomplete_total,
   (u.tin IS NULL OR u.tout IS NULL OR NOT u.final
     OR u.observed_input > u.tin OR u.observed_output > u.tout OR u.observed_read > u.cr OR u.observed_write > u.cw
     OR coalesce(rem.tin,0) > 0 OR coalesce(rem.tout,0) > 0 OR coalesce(rem.cr,0) > 0 OR coalesce(rem.cw,0) > 0) IS TRUE AS incomplete_time
 FROM bounds b JOIN reconciled u ON true
 LEFT JOIN observed_in_interval o ON o.kind=b.kind AND o.from_at=b.from_at AND o.id=u.id
 CROSS JOIN LATERAL (
  SELECT CASE WHEN u.tin >= coalesce(u.observed_input,0) THEN u.tin - coalesce(u.observed_input,0) END AS tin,
         CASE WHEN u.tout >= coalesce(u.observed_output,0) THEN u.tout - coalesce(u.observed_output,0) END AS tout,
         CASE WHEN u.cr >= coalesce(u.observed_read,0) THEN u.cr - coalesce(u.observed_read,0) END AS cr,
         CASE WHEN u.cw >= coalesce(u.observed_write,0) THEN u.cw - coalesce(u.observed_write,0) END AS cw
 ) rem
 WHERE CASE sqlc.arg(metric)::text
   WHEN 'tokens_started' THEN u.started_at >= b.from_at AND u.started_at < b.to_at
   ELSE o.id IS NOT NULL OR (u.started_at < b.to_at AND (u.ended_at >= b.from_at OR u.ended_at IS NULL)) END
), money_leaves AS MATERIALIZED (
 SELECT e.id,e.started_at,e.ended_at,
   (NOT e.provider_job AND e.observation='confirmed' AND e.ended_at >= e.started_at) IS TRUE AS confirmed_interval,
   (e.kind IN ('agent_run','child_agent') AND (e.ended_at IS NULL OR e.observation <> 'confirmed')) AS provisional,
   s.execution_id,s.cost_currency,s.cost_basis,s.cost_value,s.cost_unpriced,s.stale,s.payload
 FROM eligible e
 LEFT JOIN execution_spend s ON s.execution_id=e.id AND s.project_id IS NOT DISTINCT FROM e.project_id
 WHERE sqlc.arg(metric)::text IN ('spend_started','spend_observed') AND e.in_focus
   AND (e.kind <> 'child_agent' OR s.execution_id IS NOT NULL)
), money_values AS (
 SELECT m.id,m.cost_currency AS currency,m.cost_basis AS basis,m.cost_value AS value,m.cost_unpriced AS unpriced
 FROM money_leaves m WHERE m.payload IS NULL
 UNION ALL
 SELECT m.id,f.currency,f.basis,f.value,f.unpriced
 FROM money_leaves m CROSS JOIN LATERAL jsonb_to_recordset(m.payload) f(currency text,basis text,value float8,unpriced bigint)
), leaf_usd AS MATERIALIZED (
 SELECT l.id,l.started_at,l.ended_at,l.confirmed_interval,
   sum(f.value) FILTER (WHERE f.currency='USD' AND f.basis='measured') AS measured,
   sum(f.value) FILTER (WHERE f.currency='USD' AND f.basis='estimated') AS estimated,
   sum(f.value) FILTER (WHERE f.currency='USD' AND f.basis='subscription') AS subscription,
   (l.execution_id IS NULL OR l.provisional OR l.stale OR l.cost_unpriced > 0 OR
    bool_or(f.unpriced > 0 OR (f.currency IS NOT NULL AND
      (f.currency <> 'USD' OR f.value IS NULL OR f.basis IS NULL OR f.basis NOT IN ('measured','estimated','subscription'))))) IS TRUE AS incomplete
 FROM money_leaves l LEFT JOIN money_values f ON f.id=l.id
 GROUP BY l.id,l.started_at,l.ended_at,l.confirmed_interval,l.provisional,l.execution_id,l.stale,l.cost_unpriced
), money_samples AS MATERIALIZED (
 SELECT b.kind,b.from_at,l.id,
   CASE WHEN visibility.include_value THEN l.measured END AS measured,
   CASE WHEN visibility.include_value THEN l.estimated END AS estimated,
   CASE WHEN visibility.include_value THEN l.subscription END AS subscription,
   (l.incomplete OR (NOT visibility.include_value AND num_nonnulls(l.measured,l.estimated,l.subscription)>0)) AS incomplete,
   (NOT l.confirmed_interval OR l.ended_at > date_bin('1 hour', l.started_at, 'epoch'::timestamptz) + interval '1 hour') AS untimed
 FROM bounds b JOIN leaf_usd l ON l.started_at < b.to_at
 CROSS JOIN LATERAL (
   SELECT (sqlc.arg(metric)::text='spend_started'
       OR (l.confirmed_interval AND l.started_at >= b.from_at AND l.ended_at <= b.to_at)) AS include_value
 ) visibility
 WHERE CASE sqlc.arg(metric)::text WHEN 'spend_started' THEN l.started_at >= b.from_at
       ELSE (l.ended_at > b.from_at OR l.ended_at IS NULL OR l.started_at >= b.from_at)
         AND (l.incomplete OR num_nonnulls(l.measured,l.estimated,l.subscription)>0 OR visibility.include_value)
 END
), samples AS MATERIALIZED (
 SELECT c.kind, c.from_at, c.id, c.in_focus, true AS known, false AS incomplete,
   jsonb_build_array(extract(epoch FROM c.started_at),extract(epoch FROM c.observed_end)) AS facts
 FROM counts c
 UNION ALL
 SELECT t.kind,t.from_at,t.id,true,num_nonnulls(t.tin,t.tout,t.cr,t.cw)>0,
   CASE WHEN sqlc.arg(metric)::text='tokens_started' THEN t.incomplete_total ELSE t.incomplete_time END,
   CASE WHEN sqlc.arg(metric)::text='tokens_started'
     THEN jsonb_build_array(t.tin,t.tout,t.cr,t.cw,t.untimed_input,t.untimed_output,t.untimed_read,t.untimed_write,t.incomplete_time)
     ELSE jsonb_build_array(t.tin,t.tout,t.cr,t.cw) END
 FROM token_samples t
 UNION ALL
 SELECT m.kind,m.from_at,m.id,true,
   num_nonnulls(m.measured,m.estimated,m.subscription)>0 OR NOT m.incomplete,m.incomplete,
   jsonb_build_array(m.measured,m.estimated,m.subscription,
     CASE WHEN sqlc.arg(metric)::text='spend_started' THEN m.untimed END)
 FROM money_samples m
), rollup AS (
 SELECT kind,from_at,count(*) FILTER (WHERE in_focus AND known) AS known,
   count(*) FILTER (WHERE in_focus AND incomplete) AS incomplete,
   count(*) FILTER (WHERE NOT in_focus) AS outside,
   CASE WHEN kind='hour' THEN encode(sha256(convert_to(
    (jsonb_agg(jsonb_build_array(id, facts, incomplete) ORDER BY id COLLATE "C") FILTER (WHERE in_focus))::text,'UTF8')), 'hex') END AS revision,
   CASE WHEN kind='hour' THEN encode(sha256(convert_to(
    (jsonb_agg(jsonb_build_array(id, facts, incomplete) ORDER BY id COLLATE "C") FILTER (WHERE NOT in_focus))::text,'UTF8')), 'hex') END AS outside_revision
 FROM samples GROUP BY kind,from_at
), tokens AS (
 SELECT kind,from_at,
    jsonb_build_object('input',sum(tin),'output',sum(tout),'cacheRead',sum(cr),'cacheWrite',sum(cw),
      'incompleteExecutions',count(*) FILTER (WHERE CASE WHEN sqlc.arg(metric)::text='tokens_started' THEN incomplete_total ELSE incomplete_time END)) AS usage,
    jsonb_build_object('input',sum(untimed_input),'output',sum(untimed_output),'cacheRead',sum(untimed_read),'cacheWrite',sum(untimed_write),
      'incompleteExecutions',count(*) FILTER (WHERE incomplete_time)) AS untimed
 FROM token_samples GROUP BY kind,from_at
), money AS (
 SELECT kind,from_at,
    jsonb_build_object('measuredProviderUsd',sum(measured),'estimatedProviderUsd',sum(estimated),'subscriptionUsd',sum(subscription),
      'incompleteExecutions',count(*) FILTER (WHERE incomplete)) AS amounts,
    jsonb_build_object('measuredProviderUsd',sum(measured) FILTER (WHERE untimed),
      'estimatedProviderUsd',sum(estimated) FILTER (WHERE untimed),'subscriptionUsd',sum(subscription) FILTER (WHERE untimed),
      'incompleteExecutions',count(*) FILTER (WHERE untimed AND incomplete)) AS untimed
 FROM money_samples GROUP BY kind,from_at
)
SELECT b.kind::text,b.from_at::timestamptz,b.to_at::timestamptz,
   coalesce(r.known,0)::bigint AS known, coalesce(r.incomplete,0)::bigint AS incomplete,
   coalesce(r.outside,0)::bigint AS outside, coalesce(r.revision,'')::text AS revision,
   coalesce(r.outside_revision,'')::text AS outside_revision,
   t.usage::jsonb AS usage,t.untimed::jsonb AS untimed,m.amounts::jsonb AS money, m.untimed::jsonb AS untimed_money,
   ARRAY(SELECT s.id FROM samples s WHERE s.kind=b.kind AND s.from_at=b.from_at
     AND s.in_focus <> sqlc.arg(outside_group)::boolean
     AND (sqlc.narg(anchor_execution_id)::text IS NULL OR s.id=sqlc.narg(anchor_execution_id)::text)
     AND s.id COLLATE "C" > sqlc.narg(after_execution_id)::text
     ORDER BY s.id COLLATE "C" LIMIT sqlc.arg(page_size)::integer)::text[] AS execution_ids
FROM bounds b LEFT JOIN rollup r USING (kind,from_at)
 LEFT JOIN tokens t USING (kind,from_at) LEFT JOIN money m USING (kind,from_at)
ORDER BY b.kind,b.from_at;
