-- What billed calls and runs cost and where their amount or price is missing (paid.go).

-- name: PaidGaps :many
-- The billed calls and agent runs since @since whose cost is incomplete, per service (a call's provider, a run's harness)
-- and subject: without an amount from the provider, or with one and no price. A stale row is asked again against the
-- price table, so a price just saved closes its gap at once.
WITH rows AS (
 SELECT s.*, e.harness,
  (NOT s.has_conn_cost AND s.tokens_input IS NULL AND s.tokens_output IS NULL) AS unreported,
  (CASE WHEN s.kind = 'tool_run' THEN coalesce(s.model, '') <> '' ELSE NOT s.has_conn_cost END) AS by_tokens
 FROM execution_spend s JOIN execution e ON e.id = s.execution_id
 WHERE s.started_at >= @since::pg_catalog.timestamptz AND NOT s.has_direct_cost AND (s.stale OR s.cost_unpriced > 0)
  -- A started job has a day to report its charge.
  AND NOT (e.data ? 'usageKey' AND NOT s.has_conn_cost AND s.started_at > now() - interval '1 day')
  AND (CASE WHEN s.kind = 'tool_run' THEN s.state = 'succeeded' AND NOT fleet_free_call(e.kind::text, e.data, CASE WHEN s.has_conn_cost THEN '{}'::jsonb END)
   ELSE s.kind = 'agent_run' AND s.state = 'succeeded' OR s.tokens_input IS NOT NULL END)
), gaps AS (
 SELECT r.* FROM rows r
 WHERE NOT r.stale OR r.unreported AND r.cost_unpriced > 0
  OR r.by_tokens AND EXISTS (SELECT 1 FROM (VALUES ('input_tokens', r.tokens_input), ('output_tokens', r.tokens_output)) u(unit, amount)
   WHERE u.amount > 0 AND NOT EXISTS (SELECT 1 FROM price_entry p WHERE p.subject = r.model AND p.unit = u.unit AND p.effective_from <= r.started_at))
  OR NOT r.by_tokens AND r.has_conn_cost
   AND NOT EXISTS (SELECT 1 FROM price_entry p WHERE p.subject = r.conn_subject AND p.unit = r.conn_unit AND p.effective_from <= r.started_at)
)
SELECT coalesce(CASE WHEN g.kind = 'tool_run' THEN coalesce(c.provider, c.payload->>'provider', g.connection) ELSE nullif(g.harness, '') END, 'unknown')::text AS service,
 (CASE WHEN g.unreported THEN CASE WHEN g.kind = 'tool_run' THEN g.conn_subject ELSE coalesce(nullif(g.model, ''), 'unknown model') END
  WHEN g.by_tokens THEN coalesce(nullif(g.model, ''), 'unknown model') ELSE g.conn_subject || ' in ' || coalesce(g.conn_unit, 'an unknown unit') END)::text AS subject,
 g.unreported::boolean AS unreported, count(*)::bigint AS uses
FROM gaps g LEFT JOIN api_connection c ON g.kind = 'tool_run' AND c.id = 'connection:' || g.connection
GROUP BY 1, 2, 3 ORDER BY 1, 3, 4 DESC, 2;

-- name: ConnectionsSpend :many
-- What each connection used since @since, per unit, with its money per currency and basis (NULL without a price) and the
-- billed calls whose provider reported no amount.
SELECT s.connection::text AS connection, coalesce(s.conn_unit, '')::text AS unit, s.cost_currency, s.cost_basis,
 coalesce(sum(s.conn_amount), 0)::float8 AS amount, coalesce(sum(s.cost_value), 0)::float8 AS money,
 count(*) FILTER (WHERE NOT s.has_conn_cost AND s.cost_unpriced > 0)::bigint AS unreported,
 count(*) FILTER (WHERE s.has_conn_cost AND s.cost_unpriced > 0)::bigint AS unpriced
FROM execution_spend s JOIN execution e ON e.id = s.execution_id
WHERE s.kind = 'tool_run' AND s.connection IS NOT NULL AND s.started_at >= @since::pg_catalog.timestamptz AND (s.has_conn_cost OR s.cost_unpriced > 0 AND NOT fleet_free_call(e.kind::text, e.data, NULL))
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
