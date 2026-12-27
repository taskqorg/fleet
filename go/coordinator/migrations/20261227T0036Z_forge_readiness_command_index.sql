-- Covers only commands that can provide a definitive or unknown forge check.
-- The execution still supplies project membership, including for historical commands.
CREATE INDEX command_forge_readiness ON command (execution_id) INCLUDE (kind, host_id, seq)
WHERE host_id IS NOT NULL AND
 ((kind = 'readiness' AND status IN ('completed', 'failed') AND payload->'payload'->>'routeTest' IS NULL) OR
  (kind = 'start' AND status = 'failed'));
