-- Use a scalar key so the newest trigger messages can be found in sequence order under RLS.
ALTER TABLE message ADD COLUMN trigger_id text GENERATED ALWAYS AS (payload->>'triggerId') STORED;
CREATE INDEX message_trigger_execution_seq ON message (trigger_id, seq DESC)
 WHERE trigger_id IS NOT NULL AND execution_id IS NOT NULL;
