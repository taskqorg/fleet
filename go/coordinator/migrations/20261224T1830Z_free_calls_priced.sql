-- A call of a tool its provider does not charge for is no pricing gap (docs/designs/fleet-connections.md §6). New calls carry
-- the catalogue's fact as data.billed. The few recorded billed calls without an amount get it here, by the tools the
-- catalogue marks today, so they stay a gap; every other call without an amount stops counting as one. The spend rows are
-- derived, so a later refresh gives the same.
SELECT migration_save_changes('execution');
UPDATE execution e SET data = e.data || '{"billed": true}'
FROM execution_spend s JOIN api_connection c ON c.id = 'connection:' || s.connection
WHERE e.id = s.execution_id AND s.kind = 'tool_run' AND NOT s.has_conn_cost AND coalesce(s.model, '') = '' AND s.cost_unpriced > 0
 AND (coalesce(c.provider, c.payload->>'provider'), split_part(s.conn_subject, '/', 2)) IN (('anthropic','create_message'),
  ('tavily','web_search'),('tavily','web_extract'),('openai','create_response'),('openai','generate_image'),('typesafe','system_one'),
  ('huggingface','inference'),('huggingface','angle_view'),('google-ai','generate_content'));
SELECT migration_save_changes('execution_spend');
-- About 118,000 rows, in parts so that each statement stays far below the 20 second limit.
UPDATE execution_spend s SET cost_unpriced = 0
FROM execution e
WHERE e.id = s.execution_id AND s.started_at < '2026-12-01' AND s.kind = 'tool_run' AND NOT s.has_conn_cost AND coalesce(s.model, '') = ''
 AND s.cost_unpriced > 0 AND (coalesce(e.data->>'billed', '') <> 'true' OR coalesce(e.data->>'outcome', '') = 'error');
UPDATE execution_spend s SET cost_unpriced = 0
FROM execution e
WHERE e.id = s.execution_id AND s.started_at >= '2026-12-01' AND s.started_at < '2026-12-13' AND s.kind = 'tool_run' AND NOT s.has_conn_cost AND coalesce(s.model, '') = ''
 AND s.cost_unpriced > 0 AND (coalesce(e.data->>'billed', '') <> 'true' OR coalesce(e.data->>'outcome', '') = 'error');
UPDATE execution_spend s SET cost_unpriced = 0
FROM execution e
WHERE e.id = s.execution_id AND s.started_at >= '2026-12-13' AND s.kind = 'tool_run' AND NOT s.has_conn_cost AND coalesce(s.model, '') = ''
 AND s.cost_unpriced > 0 AND (coalesce(e.data->>'billed', '') <> 'true' OR coalesce(e.data->>'outcome', '') = 'error');
