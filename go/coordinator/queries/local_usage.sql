-- Daily local Claude and Codex token counts (T-FLT-1982).

-- name: LocalUsageDeleteDay :exec
DELETE FROM local_usage
WHERE host_id = @host_id::text AND harness = @harness::text AND day = @day::text;

-- name: LocalUsageInsert :exec
INSERT INTO local_usage (host_id, harness, day, model, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens)
VALUES (@host_id::text, @harness::text, @day::text, @model::text, @input_tokens::bigint, @cache_read_tokens::bigint, @cache_write_tokens::bigint, @output_tokens::bigint);

-- name: LocalUsageReportedHarnesses :many
SELECT day::text AS day, harness::text AS harness
FROM local_usage
WHERE host_id = @host_id::text AND day >= @from_day::text AND day <= @to_day::text
GROUP BY day, harness;

-- name: LocalUsageRange :many
SELECT host_id::text AS host_id, harness::text AS harness, day::text AS day, model::text AS model,
  input_tokens::bigint AS input_tokens, cache_read_tokens::bigint AS cache_read_tokens,
  cache_write_tokens::bigint AS cache_write_tokens, output_tokens::bigint AS output_tokens
FROM local_usage
WHERE day >= @from_day::text AND day <= @to_day::text
ORDER BY day ASC, host_id ASC, harness ASC, model ASC;

-- name: LocalUsagePendingCommands :many
SELECT id::text FROM command
WHERE host_id = @host_id::text AND kind = 'local-usage' AND status = 'pending' AND NOT handed_out;
