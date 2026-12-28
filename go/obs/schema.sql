-- ClickHouse span table (docs/designs/fleet-telemetry.md §1, §4). Applied by the coordinator at start; every statement is idempotent.
CREATE TABLE IF NOT EXISTS span (
  trace_id FixedString(32),
  span_id FixedString(16),
  parent_span_id String,
  service LowCardinality(String),
  host_id LowCardinality(String),
  version LowCardinality(String),
  name LowCardinality(String),
  kind Enum8('server' = 1, 'client' = 2, 'internal' = 3, 'pass' = 4, 'check' = 5),
  start DateTime64(6, 'UTC'),
  duration_ns UInt64,
  outcome Enum8('ok' = 1, 'error' = 2, 'refused' = 3, 'cancelled' = 4),
  error_class LowCardinality(String),
  actor String,
  project_id Nullable(String),
  task_id Nullable(String),
  execution_id Nullable(String),
  experiment_id Nullable(String),
  account_id Nullable(String),
  tokens_in Nullable(UInt64),
  tokens_out Nullable(UInt64),
  tokens_cache_read Nullable(UInt64),
  tokens_cache_write Nullable(UInt64),
  units Nullable(Float64),
  unit_kind LowCardinality(String),
  bytes Nullable(UInt64),
  items Nullable(UInt64),
  retries Nullable(UInt64),
  pg_calls Nullable(UInt32),
  pg_ms Nullable(Float32),
  load1 Nullable(Float64),
  mem_free Nullable(Float64),
  disk_free Nullable(Float64),
  store_free Nullable(Float64),
  cpu_seconds Nullable(Float64),
  rss_bytes Nullable(UInt64),
  peak_rss_bytes Nullable(UInt64),
  open_files Nullable(UInt32),
  attrs Map(LowCardinality(String), String),
  INDEX trace_idx trace_id TYPE bloom_filter GRANULARITY 4,
  INDEX execution_idx execution_id TYPE bloom_filter GRANULARITY 4,
  INDEX project_idx project_id TYPE bloom_filter GRANULARITY 4
) ENGINE = MergeTree
PARTITION BY toYYYYMM(start)
ORDER BY (service, name, start)
TTL toDateTime(start) + INTERVAL 90 DAY
SETTINGS non_replicated_deduplication_window = 1000;

ALTER TABLE span MODIFY TTL
  toDateTime(start) + INTERVAL 90 DAY DELETE,
  toDateTime(start) + INTERVAL 14 DAY DELETE WHERE startsWith(name, 'go.profile.');

-- telemetry_query finds spans that began before its range by their end. MATERIALIZE builds the index for the parts
-- written before it, in the background; a part that has it is left as it is.
ALTER TABLE span ADD INDEX IF NOT EXISTS end_idx addMicroseconds(start, intDiv(duration_ns, 1000)) TYPE minmax GRANULARITY 1;
ALTER TABLE span MATERIALIZE INDEX end_idx;

-- What the request latency rule judges: the duration without the wait the caller asked for (board_read waitSeconds) and
-- without the wait for an outside party: a site's sign-in (browser access) or a client taking its download (GET /mcp).
-- MODIFY changes the column a server already has.
ALTER TABLE span ADD COLUMN IF NOT EXISTS latency_ns UInt64 ALIAS duration_ns;

ALTER TABLE span MODIFY COLUMN latency_ns UInt64 ALIAS duration_ns - least(duration_ns, toUInt64OrZero(attrs['fleet.requested_wait_ns']) + toUInt64OrZero(attrs['fleet.outside_wait_ns']));

CREATE MATERIALIZED VIEW IF NOT EXISTS coordinator_request_minute
ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(minute)
ORDER BY (minute, name)
AS SELECT toStartOfMinute(start) AS minute, name,
  countState() AS calls, quantileTDigestState(0.95)(latency_ns) AS duration
FROM span
WHERE service = 'coordinator' AND kind = 'server' AND outcome IN ('ok', 'error')
  AND name != 'POST /api/hosts/poll'
GROUP BY minute, name;

-- A view made before latency_ns gets the same query here and keeps its stored minutes.
ALTER TABLE coordinator_request_minute MODIFY QUERY
SELECT toStartOfMinute(start) AS minute, name,
  countState() AS calls, quantileTDigestState(0.95)(latency_ns) AS duration
FROM span
WHERE service = 'coordinator' AND kind = 'server' AND outcome IN ('ok', 'error')
  AND name != 'POST /api/hosts/poll'
GROUP BY minute, name;
