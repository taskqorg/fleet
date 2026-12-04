# Migrations

One file per Postgres migration, run once by the coordinator at start ([migrations.go](../migrations.go)).

- **Name:** `<yyyymmdd>T<hhmm>Z_<slug>.sql`, the UTC time you write it and a lower-case slug, for example `20261126T0315Z_history_activity.sql` (`date -u +%Y%m%dT%H%MZ`). The name is the migration's id in `schema_migration`; never rename or edit a file once it is on `main`.
- **No numbers:** parallel branches add different files, so they never clash in git or in the runner, and nobody takes "the next free number".
- **Order:** a fresh database runs the numbered sections of [schema.sql](../schema.sql) (1 to 122, written before this folder), then these files by name. A database that already ran a later-named file still runs an earlier-named one that lands after it. A migration that builds on another file's tables must be named after it; rename yours to the current time when you rebase onto one it uses. CI migrates a fresh database on every run, so a wrong order fails there.
- **Content:** plain SQL, sent as one multi-statement query inside a transaction as the owner role `fleet`. Functions, triggers and policies are defined in [schema/](../schema/) instead.
- **Visibility:** the runner opens each migration's transaction with `fleet.project_ids='*'` and `fleet.deleted=on` (`MigrationScope`), so a data migration sees every row of every project, tombstoned rows included. Tables with FORCE ROW LEVEL SECURITY apply their policies to the owner role too; without that scope an `UPDATE` or `DELETE` matches no row and nothing fails (20261126T1249Z_unpurge_dam_pages). With `fleet.deleted=on` a row a migration inserts under a tombstoned execution or session is born tombstoned (migration 67 trigger), as for host routes. Do not set the scope yourself; narrow a data change with its `WHERE`. `TestMigrationSeesRowsUnderForcedRLS` checks it.
- **After adding one:** regenerate the sqlc schema (`cd go && FLEET_UPDATE_SQLC_SCHEMA=1 go test ./coordinator -run TestMigrationSqlcSchema`, then `pnpm run go:sqlc`) as before.

## Verification

- `TestMigrationLint` parses the timestamped files without a database. Leave transaction control to the runner. Use ordinary indexes in the transaction. Keep concurrent index operations and `VACUUM` out of startup SQL. Use plain statements so the linter can inspect the SQL directly, including writes in CTEs. Every `UPDATE` and `DELETE` needs its own `WHERE` clause. For an intentional whole-table change, explain it beside an explicit predicate. Use `DELETE` with an explicit predicate in place of `TRUNCATE`. Released exceptions are recorded per statement.
- `TestMigrationScale` upgrades a disposable PostgreSQL database from the numbered schema. The fixture seeds 20,000 linked rows each in task, session, execution and event, plus 1,000 activity rows with a mix of direct and session-derived task links. The 30-second gate covers the timestamped upgrade and current schema installation through the startup runner. Database setup and seeding happen before the timer. Production lock contention, table sizes and data distributions require separate evidence.

## Startup

- The coordinator checks every embedded migration ID and schema file hash in a single read-only query. If they all match, it starts without taking the migration advisory lock or issuing DDL. A missing ledger, a legacy numbered ledger, a missing ID or a changed hash enters the migration path. Other probe errors fail startup.
- The migration path uses the existing advisory lock and rechecks each ID or hash inside its transaction. It records the ID or hash in the same transaction as the changes so an interrupted step can be retried.
- The migration connection disables JIT. The runner allows 5 seconds to connect, 30 seconds per lock wait, 2 minutes per statement and 30 seconds idle in a transaction. It cancels the run after 10 minutes.
- SIGTERM and SIGINT cancel active startup SQL with PostgreSQL CancelRequest. If cancellation cannot reach the server, the client socket has a 5-second fallback deadline. Connection close and transaction rollback each use a fresh 5-second context.
