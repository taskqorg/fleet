-- 21 model calls of November kept their provider's reply in pipeline_step.output, but only a token total: their model or the
-- kind of their tokens was not recorded yet, so they have no price or a far too low one. The split is read from the reply as
-- the gateway reads it today (tokensAt, tokenKinds), only where it adds up to the total that was billed. The trigger on
-- execution_totals prices the calls again. Calls without a stored reply stay a gap.
SELECT migration_save_changes('execution_totals');
WITH calls AS MATERIALIZED (
 SELECT e.id, (t.connection_cost->>'amount')::numeric AS amount, coalesce(p.output->>'modelVersion', p.output->>'model') AS model,
  coalesce(p.output->'usageMetadata', p.output->'usage') AS u
 FROM execution e JOIN execution_totals t ON t.execution_id = e.id
 JOIN pipeline_step p ON p.run_id = split_part(e.parent_execution_id, ':step:', 1) AND p.step_index::text = split_part(e.parent_execution_id, ':step:', 2)
 WHERE e.kind = 'tool_run' AND e.pipeline_id IS NOT NULL AND e.started_at < '2026-12-24T00:00Z'
  AND t.connection_cost->>'unit' = 'tokens' AND t.tokens_long IS NULL
), counts AS (
 SELECT id, amount, model,
  coalesce(u->>'promptTokenCount', u->>'total_input_tokens', u->>'input_tokens')::bigint
   + coalesce(u->>'toolUsePromptTokenCount', u->>'total_tool_use_tokens', '0')::bigint AS input,
  coalesce(u->>'candidatesTokenCount', u->>'total_output_tokens', u->>'output_tokens')::bigint AS output,
  coalesce(u->>'thoughtsTokenCount', u->>'total_thought_tokens')::bigint AS thought,
  coalesce(u->>'cachedContentTokenCount', u->>'total_cached_tokens', u #>> '{input_tokens_details,cached_tokens}')::bigint AS cached,
  (u #>> '{input_tokens_details,cache_write_tokens}')::bigint AS written,
  (SELECT jsonb_object_agg(lower(k->>'modality') || '_input_tokens', coalesce(k->'tokenCount', k->'tokens'))
   FROM jsonb_array_elements(coalesce(u->'promptTokensDetails', u->'input_tokens_by_modality')) k) AS input_kinds,
  (SELECT jsonb_object_agg(lower(k->>'modality') || '_output_tokens', coalesce(k->'tokenCount', k->'tokens'))
   FROM jsonb_array_elements(coalesce(u->'candidatesTokensDetails', u->'output_tokens_by_modality')) k) AS output_kinds
 FROM calls
)
UPDATE execution_totals t SET model = c.model, computed_at = now(),
 tokens_input = c.input - coalesce(c.cached, 0) - coalesce(c.written, 0), tokens_input_basis = 'measured',
 tokens_output = c.output + coalesce(c.thought, 0), tokens_output_basis = 'measured',
 tokens_cache_read = c.cached, tokens_cache_read_basis = CASE WHEN c.cached IS NULL THEN 'unavailable' ELSE 'measured' END,
 tokens_cache_write = c.written, tokens_cache_write_basis = CASE WHEN c.written IS NULL THEN 'unavailable' ELSE 'measured' END,
 tokens_reasoning = c.thought, tokens_reasoning_basis = CASE WHEN c.thought IS NULL THEN 'unavailable' ELSE 'measured' END,
 -- Thinking is text, where the reply names the kinds of its output. No reply with kinds has cache reads, so none are taken off.
 tokens_long = nullif(coalesce(c.input_kinds, '{}') || coalesce(c.output_kinds, '{}') || CASE WHEN c.output_kinds IS NOT NULL AND c.thought > 0
  THEN jsonb_build_object('text_output_tokens', coalesce((c.output_kinds->>'text_output_tokens')::bigint, 0) + c.thought) ELSE '{}' END, '{}')
FROM counts c WHERE t.execution_id = c.id AND c.model IS NOT NULL AND c.input + c.output + coalesce(c.thought, 0) = c.amount;
