-- Site grants (docs/designs/fleet-project-access.md#outside-agent-site-operations): kind site has no server; its target is a
-- project-http connection. access_grant_call keeps each person's last outside-agent call per grant for the access table.
ALTER TABLE access_grant DROP CONSTRAINT access_grant_kind_check;
ALTER TABLE access_grant ADD CONSTRAINT access_grant_kind_check CHECK (kind IN ('mysql', 'postgres', 'files', 'youtrack', 'site'));
ALTER TABLE access_grant DROP CONSTRAINT access_grant_server_check;
ALTER TABLE access_grant ADD CONSTRAINT access_grant_server_check CHECK ((kind IN ('youtrack', 'site')) = (server_id IS NULL));
CREATE TABLE access_grant_call (
 grant_id text NOT NULL REFERENCES access_grant(id),
 person text NOT NULL,
 project_id text NOT NULL,
 at timestamptz NOT NULL,
 outcome text NOT NULL,
 call_id text NOT NULL DEFAULT '',
 PRIMARY KEY (grant_id, person)
);
-- The access table reads one project's rows (AccessGrantCalls).
CREATE INDEX access_grant_call_project ON access_grant_call (project_id);
ALTER TABLE access_grant_call ENABLE ROW LEVEL SECURITY;
ALTER TABLE access_grant_call FORCE ROW LEVEL SECURITY;
CREATE POLICY project_scope ON access_grant_call USING (fleet_visible(project_id));
