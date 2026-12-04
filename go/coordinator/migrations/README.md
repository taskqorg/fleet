# Migrations

One file per Postgres migration, run once by the coordinator at start ([migrations.go](../migrations.go)).

- **Name:** `<yyyymmdd>T<hhmm>Z_<slug>.sql`, the UTC time you write it and a lower-case slug, for example `20261126T0315Z_history_activity.sql` (`date -u +%Y%m%dT%H%MZ`). The name is the migration's id in `schema_migration`; never rename or edit a file once it is on `main`.
- **No numbers:** parallel branches add different files, so they never clash in git or in the runner, and nobody takes "the next free number".
- **Order:** a fresh database runs the numbered sections of [schema.sql](../schema.sql) (1 to 122, written before this folder), then these files by name. A database that already ran a later-named file still runs an earlier-named one that lands after it. A migration that builds on another file's tables must be named after it; rename yours to the current time when you rebase onto one it uses. CI migrates a fresh database on every run, so a wrong order fails there.
- **Content:** what a `schema.sql` section held: plain SQL, run in one transaction as the owner role `fleet`, statements split at a semicolon that ends a line. Functions, triggers and policies are defined in [schema/](../schema/) instead.
- **Visibility:** the runner opens each migration's transaction with `fleet.project_ids='*'` and `fleet.deleted=on` (`MigrationScope`), so a data migration sees every row of every project, tombstoned rows included. Tables with FORCE ROW LEVEL SECURITY apply their policies to the owner role too; without that scope an `UPDATE` or `DELETE` matches no row and nothing fails (20261126T1249Z_unpurge_dam_pages). With `fleet.deleted=on` a row a migration inserts under a tombstoned execution or session is born tombstoned (migration 67 trigger), as for host routes. Do not set the scope yourself; narrow a data change with its `WHERE`. `TestMigrationSeesRowsUnderForcedRLS` checks it.
- **After adding one:** regenerate the sqlc schema (`cd go && FLEET_UPDATE_SQLC_SCHEMA=1 go test ./coordinator -run TestMigrationSqlcSchema`, then `pnpm run go:sqlc`) as before.

## Startup

- The coordinator checks every embedded migration ID and schema file hash in a single read-only query. If they all match, it starts without taking the migration advisory lock or issuing DDL. A missing ledger, a legacy numbered ledger, a missing ID or a changed hash enters the migration path. Other probe errors fail startup.
- The migration path uses the existing advisory lock and rechecks each ID or hash inside its transaction. It records the ID or hash in the same transaction as the changes so an interrupted step can be retried.
- The migration connection disables JIT. The runner allows 5 seconds to connect, 20 seconds per statement, 30 seconds per lock wait and 30 seconds idle in a transaction. The statement timeout includes time spent waiting for a lock. The runner cancels the run after 10 minutes.
- SIGTERM and SIGINT request cancellation of active startup SQL with PostgreSQL CancelRequest. PostgreSQL confirms cancellation with SQLSTATE `57014` and the message `canceling statement due to user request`. If the server does not respond, the client socket has a 5-second fallback deadline. Connection close and transaction rollback each use a fresh 5-second context.
