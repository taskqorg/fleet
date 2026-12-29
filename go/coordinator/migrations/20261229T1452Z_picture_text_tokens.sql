-- Calls that made a picture read "at least": Google names the tokens of the picture and leaves the text beside it without a
-- kind. fleet_spend_items knows now that this rest is text; the spend-reprice pass values the marked calls again.
SELECT migration_save_changes('execution_spend');
UPDATE execution_spend s SET stale = true FROM execution_totals t
WHERE t.execution_id = s.execution_id AND s.kind = 'tool_run' AND s.cost_unpriced > 0 AND t.tokens_long ? 'image_output_tokens';
