ALTER TABLE task_live_check_attestation
  ADD COLUMN delivery_key text NOT NULL DEFAULT '',
  ADD COLUMN evidence_artifact_id text NOT NULL DEFAULT '',
  ADD COLUMN version_target text NOT NULL DEFAULT '',
  ADD COLUMN version_refusal text NOT NULL DEFAULT '',
  ADD COLUMN capture_key text NOT NULL DEFAULT '';
