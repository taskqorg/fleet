-- Active candidates for dispatch and reconciliation.
CREATE INDEX execution_active_seq ON execution (seq)
 WHERE state IN ('preparing','running','waiting');

-- Trigger wake deduplication looks up a retained request across sessions.
CREATE INDEX queued_message_request ON queued_message (request_id) WHERE request_id IS NOT NULL;

-- The live policies repeatedly read this set through fleet_deleted_projects().
CREATE INDEX definition_deleted_project ON definition (id)
 WHERE kind = 'project' AND deleted_at IS NOT NULL;
CREATE INDEX definition_project_initial_member ON definition (initial_member)
 WHERE kind = 'project' AND initial_member IS NOT NULL;

-- Recent Results pages and navigation counts both restrict creation time.
CREATE INDEX artifact_live_created_at ON artifact (created_at) WHERE tombstoned_at IS NULL;

-- Visibility counts include stale, cached single-value and cached multi-value leaves.
CREATE INDEX execution_spend_started_at ON execution_spend (started_at);

-- A bot's mutation check probes the audit by execution actor.
CREATE INDEX audit_log_actor ON audit_log (actor);
