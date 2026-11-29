-- Pending duty work survives owner-bot edits and delivery retries independently of phase_at.
ALTER TABLE problem ADD COLUMN IF NOT EXISTS wake_reason text;
-- Carry legacy pending work forward. Suppress a legacy phase change only when
-- its retained actor is the owner and no earlier external change remains unseen.
UPDATE problem p SET wake_reason = CASE
 WHEN p.reopened > 0 AND p.phase = 'new' THEN 'back'
 WHEN p.woken_at IS NULL THEN 'new'
 ELSE 'changed' END
WHERE p.state = 'open'
 AND EXISTS (SELECT 1 FROM information_schema.columns
  WHERE table_schema = 'public' AND table_name = 'problem' AND column_name = 'wake_reason' AND column_default IS NULL)
 AND (p.woken_at IS NULL OR p.opened_at > p.woken_at OR
 (p.phase_at > p.woken_at AND (
  NOT EXISTS (SELECT 1 FROM change c JOIN execution e ON e.id = substr(c.actor, 11)
   WHERE c.kind = 'problem' AND c.id = p.id AND c.at = p.phase_at
    AND c.actor = 'execution:' || e.id AND e.bot_id = p.owner_bot_id)
  OR EXISTS (SELECT 1 FROM change c
   WHERE c.kind = 'problem' AND c.id = p.id AND c.at > p.woken_at AND c.at < p.phase_at
    AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.id = substr(c.actor, 11)
     AND c.actor = 'execution:' || e.id AND e.bot_id = p.owner_bot_id)))));
ALTER TABLE problem ALTER COLUMN wake_reason SET DEFAULT 'new';
