-- Whether a call was billed is recorded on it as data.billed from now on (docs/designs/fleet-connections.md section 6). The
-- recorded billed calls without an amount, about 150, get it here by the tools the catalogue marks today, so they stay a gap.
-- The gaps counted for free calls are cleared after the start, in batches (paid.go).
SELECT migration_save_changes('execution');
UPDATE execution e SET data = e.data || '{"billed": true}'
FROM execution_spend s JOIN api_connection c ON c.id = 'connection:' || s.connection
WHERE e.id = s.execution_id AND s.kind = 'tool_run' AND NOT s.has_conn_cost AND coalesce(s.model, '') = '' AND s.cost_unpriced > 0
 AND (coalesce(c.provider, c.payload->>'provider'), split_part(s.conn_subject, '/', 2)) IN (('anthropic','create_message'),
  ('tavily','web_search'),('tavily','web_extract'),('openai','create_response'),('openai','generate_image'),('typesafe','system_one'),
  ('huggingface','inference'),('huggingface','angle_view'),('google-ai','generate_content'));
