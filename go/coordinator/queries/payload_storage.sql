-- name: PayloadContentPut :exec
INSERT INTO payload_content (scope, skill_id, content_sha256, content)
SELECT @scope::text, r.skill_id, r.content_sha256, r.content
FROM jsonb_to_recordset(@bodies::jsonb) AS r(skill_id text, content_sha256 text, content jsonb)
ORDER BY r.skill_id, r.content_sha256
ON CONFLICT DO NOTHING;

-- name: PayloadRestore :one
SELECT fleet_payload_restore(@payload::jsonb, @refs::jsonb, @scope::text)::jsonb;

-- name: PayloadCommandsPending :many
SELECT * FROM command WHERE kind IN ('start', 'resume', 'steer') AND status IN ('completed', 'failed', 'stopped') AND payload_refs IS NULL
 ORDER BY seq LIMIT @batch_size;

-- name: PayloadCommandCompact :exec
UPDATE command SET payload= @payload::jsonb, payload_refs= @refs::jsonb
 WHERE id= @id AND status IN ('completed', 'failed', 'stopped') AND payload_refs IS NULL AND payload= @original::jsonb
  AND project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text
  AND session_id IS NOT DISTINCT FROM sqlc.narg(session_id)::text;

-- name: PayloadEventsPending :many
-- Keep the selector as an index equality in custom plans, including for false.
SELECT * FROM event WHERE NOT delta AND frame_digest IS NULL
 AND type IN ('item.completed', 'limit_reading', 'usage.observation', 'thread.started', 'preparation')
 AND (type IN ('thread.started', 'preparation')) = (SELECT @text_only::boolean)
 AND (type NOT IN ('limit_reading', 'usage.observation') OR updated_at < now() - interval '72 hours')
 ORDER BY seq LIMIT @batch_size;

-- name: PayloadEventCompact :execrows
UPDATE event SET payload= @payload::jsonb, payload_refs=sqlc.narg(refs)::jsonb,
 archive_store=sqlc.narg(archive_store)::text, archive_sha256=sqlc.narg(archive_sha256)::text, frame_digest= @digest::text
 WHERE id= @id AND frame_digest IS NULL AND payload= @original::jsonb
  AND project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text
  AND session_id IS NOT DISTINCT FROM sqlc.narg(session_id)::text;

-- name: PayloadLimitRollup :exec
INSERT INTO limit_reading_hour (execution_id, hour, period, event_id, event_seq, updated_at, reading)
SELECT DISTINCT ON (coalesce(r.value->>'period',''))
 e.execution_id, date_trunc('hour', e.updated_at, 'UTC'), coalesce(r.value->>'period',''), e.id, e.seq, e.updated_at, r.value
FROM event e CROSS JOIN LATERAL jsonb_array_elements(
 CASE WHEN jsonb_typeof(e.payload#>'{data,readings}')='array' THEN e.payload#>'{data,readings}' ELSE '[]'::jsonb END
) WITH ORDINALITY r(value, ord)
WHERE e.id= @id AND e.execution_id IS NOT NULL
ORDER BY coalesce(r.value->>'period',''), r.ord DESC
ON CONFLICT (execution_id, hour, period) DO UPDATE
SET event_id=excluded.event_id, event_seq=excluded.event_seq, updated_at=excluded.updated_at, reading=excluded.reading
WHERE (excluded.updated_at, excluded.event_seq) > (limit_reading_hour.updated_at, limit_reading_hour.event_seq);

-- name: PayloadUsageRollup :exec
WITH sample AS (
 SELECT e.execution_id, e.updated_at, coalesce(t.model, x.model) AS model, @payload::jsonb #> '{data,fleetNormalized,nativeUsage,last}' AS u
 FROM event e JOIN execution x ON x.id=e.execution_id LEFT JOIN execution_totals t ON t.execution_id=e.execution_id
 WHERE e.id = @id AND @payload::jsonb #>> '{data,fleetNormalized,lifecycle}' = 'usage.observation'
)
INSERT INTO usage_observation_hour (execution_id, hour, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, long_tokens)
SELECT sample.execution_id, date_trunc('hour', sample.updated_at, 'UTC'),
 c.input_tokens, c.output_tokens, c.cache_read_tokens, c.cache_write_tokens, c.reasoning_tokens,
 fleet_long_tokens(sample.model, true, c.input_tokens, c.output_tokens, c.cache_read_tokens, c.cache_write_tokens)
FROM sample CROSS JOIN LATERAL fleet_usage_counts(sample.u) AS c
WHERE jsonb_typeof(sample.u)='object'
ON CONFLICT (execution_id, hour) DO UPDATE SET
 input_tokens=CASE WHEN usage_observation_hour.input_tokens IS NOT NULL OR excluded.input_tokens IS NOT NULL
              THEN coalesce(usage_observation_hour.input_tokens,0)+coalesce(excluded.input_tokens,0) END,
 output_tokens=CASE WHEN usage_observation_hour.output_tokens IS NOT NULL OR excluded.output_tokens IS NOT NULL
              THEN coalesce(usage_observation_hour.output_tokens,0)+coalesce(excluded.output_tokens,0) END,
 cache_read_tokens=CASE WHEN usage_observation_hour.cache_read_tokens IS NOT NULL OR excluded.cache_read_tokens IS NOT NULL
              THEN coalesce(usage_observation_hour.cache_read_tokens,0)+coalesce(excluded.cache_read_tokens,0) END,
 cache_write_tokens=CASE WHEN usage_observation_hour.cache_write_tokens IS NOT NULL OR excluded.cache_write_tokens IS NOT NULL
              THEN coalesce(usage_observation_hour.cache_write_tokens,0)+coalesce(excluded.cache_write_tokens,0) END,
 reasoning_tokens=usage_observation_hour.reasoning_tokens+excluded.reasoning_tokens,
 long_tokens=fleet_long_sum(ARRAY[usage_observation_hour.long_tokens, excluded.long_tokens]);

-- name: PayloadEventArchiveUsed :one
SELECT EXISTS (SELECT 1 FROM event WHERE archive_store = @store_id::text AND archive_sha256 = @digest::text);

-- name: PayloadPurgedProject :exec
DELETE FROM payload_content WHERE scope = 'p:' || @project_id::text;

-- name: PayloadPurgedExecutions :exec
DELETE FROM payload_content WHERE scope = ANY (ARRAY(SELECT 'e:' || id FROM unnest(@execution_ids::text[]) ids(id)));
