-- Partial indexes for measured coordinator hot-path scans (T-FLT-1067):
-- 1. SessionsByStartRequest (410 ms seq scan under GLOBAL in session_start).
-- Stored generated columns allow leakproof (= / bool) index scans under FORCE ROW LEVEL SECURITY.
ALTER TABLE session
  ADD COLUMN IF NOT EXISTS start_request text GENERATED ALWAYS AS (payload->>'startRequest') STORED,
  ADD COLUMN IF NOT EXISTS has_start_aliases boolean GENERATED ALWAYS AS (payload ? 'startAliases') STORED;

CREATE INDEX IF NOT EXISTS session_start_request
  ON session (start_request)
  WHERE start_request IS NOT NULL;

CREATE INDEX IF NOT EXISTS session_has_start_aliases
  ON session (seq)
  WHERE has_start_aliases;

-- 2. AuditBranchHeadPublished (41 ms seq scan under GLOBAL in reviewer session_start).
CREATE INDEX IF NOT EXISTS audit_log_publishing_branch_head
  ON audit_log (project_id, (value->>'branch'), (value->>'headSha'))
  WHERE target LIKE 'publishing:%'
    AND field IN ('publish_draft', 'republish_draft')
    AND value->>'error' IS NULL;

-- 3. Review convergence & delivery completion receipt audit_log scans (351-368 ms parallel seq scans).
CREATE INDEX IF NOT EXISTS audit_log_publishing_source_exec
  ON audit_log ((value->>'sourceExecutionId'))
  WHERE target LIKE 'publishing:%'
    AND coalesce(value->>'error', '') = ''
    AND value->>'sourceExecutionId' IS NOT NULL;

CREATE INDEX IF NOT EXISTS audit_log_publishing_exec_id
  ON audit_log ((value->>'executionId'))
  WHERE target LIKE 'publishing:%'
    AND coalesce(value->>'error', '') = ''
    AND value->>'executionId' IS NOT NULL;
