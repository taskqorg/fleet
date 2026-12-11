-- name: PersonGroupsList :many
SELECT id, name FROM person_group ORDER BY lower(name);

-- name: PersonGroupGet :one
SELECT id, name FROM person_group WHERE id=$1;

-- name: PersonGroupByName :one
SELECT id, name FROM person_group WHERE lower(name)=lower(sqlc.arg(name)::text);

-- name: PersonGroupCreate :exec
INSERT INTO person_group(id,name) VALUES ($1,$2);

-- name: PersonGroupRename :exec
UPDATE person_group SET name=$2 WHERE id=$1;

-- name: PersonGroupDelete :exec
DELETE FROM person_group WHERE id=$1;

-- name: PersonGroupAddMember :execrows
INSERT INTO person_group_member(group_id,email) VALUES ($1,$2) ON CONFLICT DO NOTHING;

-- name: PersonGroupRemoveMember :execrows
DELETE FROM person_group_member WHERE group_id=$1 AND email=$2;

-- name: PersonGroupMembers :many
SELECT p.email,p.name FROM person_group_member m JOIN person p USING(email)
WHERE m.group_id=$1 ORDER BY p.name,p.email;

-- name: PersonGroupsForEmail :many
SELECT g.id,g.name, ARRAY(
    SELECT pg.project_id FROM project_person_group pg
    JOIN definition d ON d.kind='project' AND d.id=pg.project_id AND d.retired_at IS NULL AND d.deleted_at IS NULL
    WHERE pg.group_id=g.id ORDER BY pg.project_id
)::text[] AS projects
FROM person_group_member m JOIN person_group g ON g.id=m.group_id
WHERE m.email=$1 ORDER BY lower(g.name);

-- name: PersonGroupPrunedMembers :many
SELECT group_id,email FROM person_group_member WHERE NOT (email = ANY (sqlc.arg(emails)::text[]))
ORDER BY group_id,email;

-- name: ProjectPersonGroups :many
SELECT group_id FROM project_person_group WHERE project_id=$1 ORDER BY group_id;

-- name: ProjectPersonGroupAdd :execrows
INSERT INTO project_person_group(project_id,group_id) VALUES ($1,$2) ON CONFLICT DO NOTHING;

-- name: ProjectPersonGroupRemove :execrows
DELETE FROM project_person_group WHERE project_id=$1 AND group_id=$2;

-- name: PersonGroupProjects :many
SELECT project_id FROM project_person_group WHERE group_id=$1 ORDER BY project_id;

-- name: PersonGroupResourceGrants :many
SELECT id, project_id, kind, level, coalesce(payload->>'connection', '')::text AS connection FROM access_grant
WHERE deleted_at IS NULL AND (payload->'groups') ? sqlc.arg(group_id)::text
AND state NOT IN ('declined','withdrawn','revoked') ORDER BY project_id,kind,level,id;

-- name: PersonGroupConnectors :many
SELECT name FROM api_connection WHERE tombstoned_at IS NULL AND (payload->'access'->'groups') ? sqlc.arg(group_id)::text ORDER BY name;


-- name: PersonGroupRevokeRunTokens :exec
UPDATE run_token SET revoked_at=now(), updated_at=now()
WHERE directed_by=sqlc.arg(email)::text AND revoked_at IS NULL AND (
    project_id = ANY(sqlc.arg(projects)::text[]) OR (payload->'connections') ?| sqlc.arg(connections)::text[]
);
