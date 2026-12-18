-- Stored columns make the indexed equality predicates leakproof under FORCE ROW LEVEL SECURITY.
ALTER TABLE audit_log
  ADD COLUMN publishing_target text GENERATED ALWAYS AS (lower(target)) STORED,
  ADD COLUMN publishing_number text GENERATED ALWAYS AS (value->>'number') STORED,
  ADD COLUMN publishing_command_key text GENERATED ALWAYS AS (md5(value->>'commandId')) STORED;
CREATE INDEX audit_log_publishing_identity
  ON audit_log (project_id, publishing_target, publishing_number, field);
-- The fixed-width key bounds the index entry even for legacy command IDs. The lookup still checks the whole JSON value.
CREATE INDEX audit_log_publishing_receipt_command
  ON audit_log (project_id, target, publishing_command_key)
  WHERE field IN ('publish_draft', 'publish_draft_superseded');
