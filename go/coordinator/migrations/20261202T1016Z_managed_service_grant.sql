ALTER TABLE service_grant
 ADD COLUMN role text NOT NULL DEFAULT 'viewer' CHECK (role IN ('viewer', 'operator')),
 ADD COLUMN project_ids text[],
 ADD COLUMN all_projects boolean NOT NULL DEFAULT false,
 ADD COLUMN credentials_taken_at timestamptz,
 ADD COLUMN revoked_at timestamptz,
 ADD COLUMN cleaned_at timestamptz,
 ADD COLUMN provision_error text,
 ADD COLUMN token_create_dispatched_at timestamptz,
 ADD COLUMN policy_create_dispatched_at timestamptz,
 ADD COLUMN credentials_removed_at timestamptz,
 ADD CHECK (project_ids IS NULL OR (all_projects AND cardinality(project_ids) = 0)
   OR (NOT all_projects AND cardinality(project_ids) > 0));

CREATE INDEX service_grant_managed_due ON service_grant(next_attempt_at)
 WHERE project_ids IS NOT NULL AND approved_at IS NOT NULL AND cleaned_at IS NULL;
