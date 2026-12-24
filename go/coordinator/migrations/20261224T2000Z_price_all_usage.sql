-- One pricing function (fleet_spend_items, docs/designs/fleet-analytics.md, Price table). tokens_long and long_tokens hold
-- the tokens of requests above the long-context limit, NULL where the single requests are no longer known. priced_at is NULL
-- until the spend-reprice pass has valued a row, so no row is rewritten here.
ALTER TABLE execution_totals ADD COLUMN tokens_long jsonb;
ALTER TABLE usage_observation_hour ADD COLUMN long_tokens jsonb;
ALTER TABLE execution_spend ADD COLUMN priced_at timestamptz;
CREATE INDEX execution_spend_reprice ON execution_spend(started_at DESC) WHERE stale OR (priced_at IS NULL AND (model IS NOT NULL OR has_conn_cost));
DROP INDEX execution_spend_stale;
-- The spend summary no longer sets stale rows apart, so these two serve no query (fast: 391 MB, last read on 3 December).
DROP INDEX execution_spend_fast;
DROP INDEX execution_spend_multi;
-- "1 credit = $0.01", read on 2026-12-24. The first price covers earlier jobs too. Meshy and Tavily sell credits by plan,
-- so theirs stay credits until the owner names a plan price.
INSERT INTO price_entry(id, subject, unit, price, currency, source, source_ref, observed_at, effective_from, created_by)
VALUES (gen_random_uuid()::text, 'tripo/task_create', 'credits', 0.01, 'USD', 'vendor', 'https://developers.tripo3d.ai/en/docs/billing.md',
 '2026-12-24T00:00Z', '2026-12-01T00:00Z', 'fleet');
