-- FLT-114, C24: Fleet's own 30-minute owner card is told apart by its data (ownerDeadline), not by its asker or text. The
-- open cards asked before this mark get it here, once. A card that an agent's question took over in place (asked_by
-- fleet, holds_work true) gets none: it is that agent's question.
SELECT migration_save_changes('question');
UPDATE question SET data = data || '{"ownerDeadline": true}'::jsonb
WHERE state = 'open' AND kind = 'operator_decision' AND asked_by = 'fleet' AND NOT holds_work
  AND data->>'escalation' = 'only-you' AND text ~ '^P-[0-9]+ had nobody able to act for ';
