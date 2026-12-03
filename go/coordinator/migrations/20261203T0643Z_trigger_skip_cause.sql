ALTER TABLE trigger_log ADD COLUMN cause text,
  ADD COLUMN state text,
  ADD COLUMN trigger_name text,
  ADD COLUMN trigger_revision integer,
  ADD COLUMN bot_id text;

UPDATE trigger_log AS l
SET bot_id = t.bot_id
FROM trigger AS t
WHERE l.trigger_id = t.id AND t.bot_id IS NOT NULL;

-- A wake observation remains in the bot's project history after its automation is removed.
ALTER TABLE trigger_log DROP CONSTRAINT IF EXISTS trigger_log_trigger_id_fkey;
