-- Startup probes both ledgers in one snapshot before taking the migration lock.

-- name: MigrationCurrent :one
SELECT (NOT EXISTS (
  SELECT unnest(@ids::text[])
  EXCEPT SELECT id FROM schema_migration
) AND NOT EXISTS (
  SELECT unnest(@names::text[]), unnest(@hashes::text[])
  EXCEPT SELECT name, sha256 FROM schema_file
))::boolean AS current;

-- name: MigrationApplied :one
SELECT EXISTS(SELECT 1 FROM schema_migration WHERE id = @id::text);

-- name: MigrationTriggerDropDatabaseMatches :one
SELECT (pg_catalog.current_database()::text = @database_name::text
 AND session_user::text = @role_name::text AND current_user::text = @role_name::text)::boolean AS matches;

-- name: MigrationRecord :exec
INSERT INTO schema_migration(id) VALUES (@id::text);

-- name: SchemaFileHash :one
SELECT sha256 FROM schema_file WHERE name = @name;

-- name: SchemaFileRecord :exec
INSERT INTO schema_file(name, sha256) VALUES (@name, @sha256)
ON CONFLICT (name) DO UPDATE SET sha256 = excluded.sha256, applied_at = now();

-- name: MigrationScope :exec
-- Every migration sees every row: all projects and tombstoned rows (FORCE ROW LEVEL SECURITY applies to the owner too).
-- fleet.migration names the migration in the rows it saves.
SELECT set_config('fleet.project_ids', '*', true), set_config('fleet.deleted', 'on', true),
 set_config('fleet.migration', @id::text, true);

-- name: MigrationSaveFinish :exec
-- Removes the row-saving triggers a migration installed.
SELECT public.migration_save_finish();

-- name: MigrationSavedRowPrune :one
-- The application role may only drop saved rows past their 7 days, never read them.
SELECT migration_saved_row_prune()::bigint AS pruned;

-- name: MigrationSearchPath :one
SELECT pg_catalog.current_setting('search_path')::pg_catalog.text;

-- name: MigrationSetSearchPath :exec
SELECT pg_catalog.set_config('search_path', sqlc.arg(search_path)::pg_catalog.text, true);

-- name: MigrationLockPinnedIndexTable :exec
LOCK TABLE public.execution IN SHARE MODE;

-- name: MigrationPinnedIndexColumns :one
SELECT (count(*) = 2)::boolean
FROM pg_catalog.pg_attribute
WHERE attrelid = 'public.execution'::pg_catalog.regclass AND NOT attisdropped
  AND ((attname = 'definitions' AND atttypid = 'pg_catalog.jsonb'::pg_catalog.regtype)
    OR (attname = 'started_at' AND atttypid = 'pg_catalog.timestamptz'::pg_catalog.regtype));

-- name: MigrationCreatePinnedIndex :exec
-- The runner uses a catalog-only expression scope for the immutable old index migration.
CREATE INDEX IF NOT EXISTS execution_pinned ON public.execution (started_at)
WHERE jsonb_typeof(definitions) = 'array' AND definitions <> '[]'::jsonb;
