-- What billed calls and runs cost and where their amount or price is missing (paid.go).

-- name: PaidGaps :many
-- The billed calls and agent runs since @since whose cost is incomplete, per service (a call's provider, a run's harness)
-- and subject: without an amount from the provider, or with one and no price for a part of it. The price table answers
-- now, so a price just saved closes its gap at once. A lower bound whose parts all have a price is no gap: nothing can close it.
-- Fence the indexed spend scan from the execution join and the per-row price checks. Otherwise under RLS
-- the cost of the inlined price filter can make PostgreSQL scan execution and probe spend for all of history.
WITH candidates AS MATERIALIZED (
 SELECT s.execution_id, s.kind, s.state, s.connection, s.conn_subject, s.model, s.cost_unpriced,
  s.tokens_input, s.tokens_output, s.started_at, s.has_conn_cost, s.conn_amount, s.conn_unit,
  (NOT s.has_conn_cost AND s.tokens_input IS NULL AND s.tokens_output IS NULL) AS unreported
 FROM execution_spend s
 WHERE s.started_at >= @since::pg_catalog.timestamptz AND NOT s.has_direct_cost AND (s.stale OR s.cost_unpriced > 0)
  -- A total of tokens without a model or a split has no true price: nothing can close it.
  AND NOT (s.kind = 'tool_run' AND s.conn_amount IS NOT NULL AND coalesce(s.conn_unit, '') = 'tokens' AND coalesce(s.model, '') = ''
   AND s.tokens_input IS NULL AND s.tokens_output IS NULL)
),
rows AS MATERIALIZED (
 SELECT s.kind, s.connection, s.conn_subject, s.model, s.cost_unpriced, e.harness, s.unreported,
  CASE WHEN s.unreported THEN NULL
   WHEN CASE WHEN s.kind = 'tool_run' THEN coalesce(s.model, '') <> '' ELSE NOT s.has_conn_cost END
   THEN (SELECT string_agg(u.unit, ', ') FROM (VALUES ('input_tokens', s.tokens_input), ('output_tokens', s.tokens_output),
     ('cache_read_tokens', (SELECT t.tokens_cache_read FROM execution_totals t WHERE t.execution_id = s.execution_id)),
     ('cache_write_tokens', (SELECT t.tokens_cache_write FROM execution_totals t WHERE t.execution_id = s.execution_id))) u(unit, amount)
    WHERE u.amount > 0 AND NOT EXISTS (SELECT 1 FROM fleet_price(s.model, u.unit, s.started_at)))
   WHEN s.has_conn_cost AND (s.conn_amount IS NULL OR NOT EXISTS (SELECT 1 FROM fleet_price(s.conn_subject, s.conn_unit, s.started_at)))
   THEN coalesce(s.conn_unit, 'an unknown unit') END AS missing
 FROM candidates s JOIN execution e ON e.id = s.execution_id
 -- A started job has a day to report its charge.
 WHERE NOT (e.data ? 'usageKey' AND NOT s.has_conn_cost AND s.started_at > now() - interval '1 day')
  AND (CASE WHEN s.kind = 'tool_run' THEN s.state = 'succeeded' AND NOT fleet_free_call(e.kind::text, e.data, CASE WHEN s.has_conn_cost THEN '{}'::jsonb END)
   ELSE s.kind = 'agent_run' AND s.state = 'succeeded' OR s.tokens_input IS NOT NULL END)
)
SELECT coalesce(CASE WHEN g.kind = 'tool_run' THEN coalesce(c.provider, c.payload->>'provider', g.connection) ELSE nullif(g.harness, '') END, 'unknown')::text AS service,
 (CASE WHEN g.kind = 'tool_run' AND (g.unreported OR coalesce(g.model, '') = '') THEN g.conn_subject ELSE coalesce(nullif(g.model, ''), 'unknown model') END
  || CASE WHEN g.unreported THEN '' ELSE ' in ' || g.missing END)::text AS subject,
 g.unreported::boolean AS unreported, count(*)::bigint AS uses
FROM rows g LEFT JOIN api_connection c ON g.kind = 'tool_run' AND c.id = 'connection:' || g.connection
WHERE CASE WHEN g.unreported THEN g.cost_unpriced > 0 ELSE g.missing IS NOT NULL END
GROUP BY 1, 2, 3 ORDER BY 1, 3, 4 DESC, 2;


-- name: ConnectionsSpend :many
-- What each connection used since @since, per unit, with its money per currency and basis (NULL without a price) and the
-- billed calls whose provider reported no amount.
SELECT s.connection::text AS connection, coalesce(s.conn_unit, '')::text AS unit, s.cost_currency, s.cost_basis,
 coalesce(sum(s.conn_amount), 0)::float8 AS amount, coalesce(sum(s.cost_value), 0)::float8 AS money,
 count(*) FILTER (WHERE NOT s.has_conn_cost AND s.cost_unpriced > 0)::bigint AS unreported,
 count(*) FILTER (WHERE s.has_conn_cost AND s.cost_unpriced > 0)::bigint AS unpriced
FROM execution_spend s
-- The call itself is read only for a row without an amount: a join reads every execution on each list. The index
-- execution_spend_connection_spend holds exactly the rows of the first two lines.
WHERE s.kind = 'tool_run' AND s.connection IS NOT NULL AND (s.has_conn_cost OR s.cost_unpriced > 0)
 AND s.started_at >= @since::pg_catalog.timestamptz
 AND (s.has_conn_cost OR NOT (SELECT fleet_free_call(e.kind::text, e.data, NULL) FROM execution e WHERE e.id = s.execution_id))
GROUP BY 1, 2, 3, 4 ORDER BY 1, 2, 3 NULLS LAST, 4;

-- name: PaidCallsMark :exec
-- Billed calls without an amount that a release before the catalogue's fact recorded, also after a rollback: @tools are the
-- charged tools as "provider/tool".
UPDATE execution e SET data = e.data || '{"billed": true}'
FROM execution_spend s JOIN api_connection c ON c.id = 'connection:' || s.connection
WHERE e.id = s.execution_id AND s.kind = 'tool_run' AND NOT s.has_conn_cost AND coalesce(s.model, '') = '' AND s.cost_unpriced > 0
 AND coalesce(e.data->>'billed', '') <> 'true'
 AND coalesce(c.provider, c.payload->>'provider') || '/' || split_part(s.conn_subject, '/', 2) = ANY(@tools::text[]);

-- name: PaidFreeGapsClear :execrows
-- Free calls that a release before the catalogue's fact counted as a pricing gap, a batch at a time.
UPDATE execution_spend SET cost_unpriced = 0 WHERE execution_id IN (SELECT s.execution_id FROM execution_spend s JOIN execution e ON e.id = s.execution_id
 WHERE s.kind = 'tool_run' AND NOT s.has_conn_cost AND coalesce(s.model, '') = '' AND s.cost_unpriced > 0 AND fleet_free_call(e.kind::text, e.data, NULL) LIMIT 2000);
