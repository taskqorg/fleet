-- Price table (prices.go, docs/designs/fleet-analytics.md, Price table). Append-only.

-- name: PriceInsert :one
INSERT INTO price_entry(id,subject,unit,price,currency,source,source_ref,observed_at,effective_from,created_by)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
RETURNING *;

-- name: PricesList :many
SELECT * FROM price_entry WHERE sqlc.arg(subject)::text='' OR subject=sqlc.arg(subject)::text
ORDER BY subject,unit,effective_from DESC,seq DESC;

-- name: PriceEntries :many
-- The whole table, newest in force first, read once per estimate.
SELECT * FROM price_entry ORDER BY effective_from DESC,seq DESC;

-- name: PriceConnectionProvider :one
-- The provider of an API connection, absent when the connection is not visible.
SELECT coalesce(provider, payload->>'provider', '')::text AS provider FROM api_connection WHERE id=$1;

-- name: PriceModels :many
-- Every model with a saved token price, or priced by tokens and run since then. An alias ("-latest") is no price subject
-- (priceAdd).
SELECT m.model::text AS model FROM (
 SELECT s.model FROM execution_spend s
 WHERE s.started_at >= @since::pg_catalog.timestamptz AND s.model <> ''
  AND NOT s.has_direct_cost AND (s.kind = 'tool_run' OR NOT s.has_conn_cost) -- as execution_spend_on_price: others need no token price
 UNION
 SELECT p.subject FROM price_entry p WHERE p.unit LIKE '%\_tokens' AND p.subject NOT LIKE '%/%'
) m WHERE m.model NOT LIKE '%-latest' ORDER BY 1;

-- name: SpendRepriceTokens :many
-- Ended runs waiting for repricing whose retained requests can still tell which were above the long-context limit
-- (usage events are kept in full for 72 hours).
SELECT s.execution_id FROM execution_spend s JOIN execution_totals t ON t.execution_id = s.execution_id JOIN execution e ON e.id = s.execution_id
WHERE (s.stale OR s.priced_at IS NULL AND (s.model IS NOT NULL OR s.has_conn_cost)) AND s.started_at > now() - interval '7 days'
 AND s.kind <> 'tool_run' AND e.ended_at IS NOT NULL AND t.tokens_long IS NULL AND fleet_long_context(s.model) IS NOT NULL
 AND EXISTS (SELECT 1 FROM event v WHERE v.execution_id = s.execution_id AND NOT v.delta AND v.type = 'usage.observation' AND v.archive_sha256 IS NULL)
ORDER BY s.started_at DESC;

-- name: SpendRepriceDue :many
-- The newest rows waiting for repricing (execution_spend_reprice). A row that a run is writing now is priced by that write.
SELECT s.execution_id FROM execution_spend s
WHERE (s.stale OR s.priced_at IS NULL AND (s.model IS NOT NULL OR s.has_conn_cost)) AND s.execution_id <> ALL(@skip::text[])
ORDER BY s.started_at DESC LIMIT @batch::int FOR UPDATE SKIP LOCKED;

-- name: SpendReprice :exec
SELECT fleet_refresh_execution_spend_ids(@execution_ids::text[]);
