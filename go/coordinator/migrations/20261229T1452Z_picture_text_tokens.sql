-- Calls that made a picture read "at least": Google names all tokens of the picture; the rest has no kind and is charged
-- at the rate for text and thinking, the only other output rate. fleet_spend_items no longer calls that a gap; the
-- spend-reprice pass values the marked calls again. 13 of the 15 calls lose the mark: two of a preview model have no price.
SELECT migration_save_changes('execution_spend');
UPDATE execution_spend s SET stale = true FROM execution_totals t
WHERE t.execution_id = s.execution_id AND s.kind = 'tool_run' AND s.cost_unpriced > 0 AND t.tokens_long ? 'image_output_tokens';
