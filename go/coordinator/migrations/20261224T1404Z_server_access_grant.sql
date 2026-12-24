-- Server grants (docs/designs/fleet-project-access.md#server-commands): named commands on named services of a server.
ALTER TABLE access_grant DROP CONSTRAINT access_grant_kind_check;
ALTER TABLE access_grant ADD CONSTRAINT access_grant_kind_check CHECK (kind IN ('mysql', 'postgres', 'files', 'youtrack', 'site', 'server'));
