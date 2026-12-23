-- The bot whose limits a run has ('' for none); NULL on a run from before. bot_id and spend_bot_id stay attribution.
ALTER TABLE execution ADD COLUMN works_for_bot_id text;
