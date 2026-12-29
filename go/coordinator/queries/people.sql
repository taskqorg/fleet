-- People (people.go, person_settings.go): holders of the objects a holder rule names, the settings audit and the
-- person-setting rows (migration 78: id person-setting:<email>, email a column, payload the other record fields).

-- name: PeopleAccountHolder :one
SELECT coalesce(holder, '')::text AS holder FROM managed_account WHERE id=$1;

-- name: PeopleConnectionHolder :one
SELECT coalesce(holder, '')::text AS holder FROM api_connection WHERE id=$1;

-- name: PersonByGithubLogin :one
-- The one person who has this GitHub login in their settings, for display only.
SELECT min(email)::text AS email FROM person_setting WHERE lower(payload->>'githubLogin')=lower(@login::text) HAVING count(*)=1;

-- name: PersonSettingPayload :one
SELECT payload FROM person_setting WHERE id=$1;

-- name: PersonSettingPut :exec
-- Person settings and the reserved installation settings row have no project.
INSERT INTO person_setting(id, email, project_id, payload) VALUES(@id::text, sqlc.narg(email)::text, NULL, @payload::jsonb)
 ON CONFLICT(id) DO UPDATE SET email=excluded.email, project_id=NULL, payload=excluded.payload, updated_at=now();
