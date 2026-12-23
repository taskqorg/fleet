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
-- Every model with a saved price or a run since then: whether it ran, and whether input and output have a price. An alias
-- ("-latest") is no price subject (priceAdd).
SELECT m.model::text AS model, bool_or(m.unit IS NULL)::bool AS ran,
 (count(*) FILTER (WHERE m.unit IN ('input_tokens','output_tokens')) = 2)::bool AS priced FROM (
 SELECT DISTINCT model, NULL::text AS unit FROM execution_spend WHERE started_at >= @since::timestamptz AND model <> ''
  AND NOT has_direct_cost AND (kind = 'tool_run' OR NOT has_conn_cost) -- as execution_spend_on_price: others need no token price
 UNION ALL
 SELECT DISTINCT subject, unit FROM price_entry
) m WHERE m.model NOT LIKE '%-latest' GROUP BY m.model ORDER BY m.model;
