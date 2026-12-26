# Migrations

One file per Postgres migration, run once by the coordinator at start ([migrations.go](../migrations.go)).

- **Name:** `<yyyymmdd>T<hhmm>Z_<slug>.sql`, the UTC time you write it and a lower-case slug, for example `20261126T0315Z_history_activity.sql` (`date -u +%Y%m%dT%H%MZ`). The name is the migration's id in `schema_migration`; never rename or edit a file once it is on `main`.
- **No numbers:** parallel branches add different files, so they never clash in git or in the runner, and nobody takes "the next free number".
- **Order:** a fresh database runs the numbered sections of [schema.sql](../schema.sql) (1 to 122, written before this folder), then these files by name. A database that already ran a later-named file still runs an earlier-named one that lands after it. A migration that builds on another file's tables must be named after it; rename yours to the current time when you rebase onto one it uses. CI migrates a fresh database on every run, so a wrong order fails there.
- **Content:** what a `schema.sql` section held: plain SQL, run in one transaction as the owner role `fleet`, statements split at a semicolon that ends a line. Functions, triggers and policies are defined in [schema/](../schema/) instead.
- **Visibility:** the runner opens each migration's transaction with `fleet.project_ids='*'` and `fleet.deleted=on` (`MigrationScope`), so a data migration sees every row of every project, tombstoned rows included. Tables with FORCE ROW LEVEL SECURITY apply their policies to the owner role too; without that scope an `UPDATE` or `DELETE` matches no row and nothing fails (20261126T1249Z_unpurge_dam_pages). With `fleet.deleted=on` a row a migration inserts under a tombstoned execution or session is born tombstoned (migration 67 trigger), as for host routes. Do not set the scope yourself; narrow a data change with its `WHERE`. `TestMigrationKeepsRows` checks it.
- **After adding one:** regenerate the sqlc schema (`cd go && FLEET_UPDATE_SQLC_SCHEMA=1 go test ./coordinator -run TestMigrationSqlcSchema`, then `pnpm run go:sqlc`) as before.

The retired `20261208T1555Z_archive_closed_task_conversations` file landed with changes to use current task ownership (`5d47444c4`) and limit the update to closed work (`dacf1f8c5`). [#1763](https://github.com/taskqorg/fleet/pull/1763) edited the file on `main` after the update exceeded the startup statement timeout and caused three rollbacks. Keep its `SELECT 1;` and ID. A database that has recorded the ID skips its body forever, so any future startup migration needs a new ID. The task lifecycle audit handles this backfill.

## Existing data

A release with a migration makes no full copy of the database first. It relies on the newest restore-tested dump under 24 hours old and on this rule: **a migration that changes or deletes existing data saves the old rows in its own transaction.** `TestMigrationLint` checks every new migration in the pull request with [migration_backup.go](../migration_backup.go). The updater gets the same check's answer from the release (`fleet-coordinator migrations`), so nothing is first found out at install time.

| The migration | What it needs |
|---|---|
| Adds tables, columns, indexes, constraints, views or rows | nothing |
| Changes a table it creates, or fills only columns it adds itself (without `IF NOT EXISTS`) in a table without an `updated_at` trigger | nothing |
| `UPDATE`, `DELETE` or `ON CONFLICT DO UPDATE` on other data. Filling a new column of `task`, `execution`, `question`, `artifact` or another table with a `touch_updated_at` trigger counts: it replaces `updated_at` | `SELECT migration_save_changes('<table>');` before the first such statement, and after any foreign key the migration adds |
| `DROP TABLE`, `DROP COLUMN` or a new column type | `SELECT migration_save_table('<table>');` before it |
| Cannot save its rows (a very large table, no primary key, a saving that takes over 20 seconds), or the check does not understand it | the line `-- fleet: full-copy <reason>` |

- **`migration_save_changes`** saves each row the later statements change or delete, whatever their `WHERE` matches, and the rows a foreign key action changes in other tables. A row changed twice keeps its first copy.
- **`migration_save_table`** saves every row of the table at once. Call it first: it checks deferred constraints from there on, so insert a parent before its child.
- **`-- fleet: full-copy <reason>`** makes the updater take a full dump before the migration ([self-update](../../../docs/designs/fleet-self-update.md#32-one-run)). The dump delays the release by several minutes.
- **Functions and triggers.** The check does not guess. It accepts the PostgreSQL functions in `harmlessFunctions`, functions of `schema/` that are `IMMUTABLE` or `STABLE`, and triggers whose function is in `reviewedTriggers`. Each reviewed entry holds a digest of the text that was read, so a new or edited trigger function is unknown until someone reads it and records the new digest. A migration runs before `schema/*.sql` is applied: when one pull request edits a trigger function and changes rows of its table, the old text fires, so read both.
- **Saved rows** are in `fleet_saved.migration_row`: `migration`, `table_name`, `row_key` (the primary key), `old_row` and `saved_at`. They can hold private data, so only the owner role may use that schema: `fleet_app` and the read grants on Fleet's database reach only `public`. The coordinator removes rows after 7 days.
- **Older migrations** (named before `dataCheckFrom` in the lint test) are not checked.

**Putting rows back** is a new migration. It restores only the columns that were wrong, so later writes to the others stay:

```sql
SELECT migration_save_changes('problem');
UPDATE problem t SET phase_at = o.phase_at
FROM fleet_saved.migration_row s, jsonb_populate_record(NULL::problem, s.old_row) o
WHERE s.migration = '20261214T0415Z_problem_quiet_watch' AND s.table_name = 'problem' AND t.id = o.id;
```

For deleted rows, use `INSERT INTO <table> (<columns>) SELECT o.<column>, ... ON CONFLICT DO NOTHING` from the same two sources and name every column that is not generated, parent tables first. For a dropped column or table, add it again first. The put-back also overwrites a value that changed again after the migration, so narrow its `WHERE` when that matters.

## Startup

- The coordinator checks every embedded migration ID and schema file hash in a single read-only query. If they all match, it starts without taking the migration advisory lock or issuing DDL. A missing ledger, a legacy numbered ledger, a missing ID or a changed hash enters the migration path. Other probe errors fail startup.
- The migration path uses the existing advisory lock and rechecks each ID or hash inside its transaction. It records the ID or hash in the same transaction as the changes so an interrupted step can be retried.
- The migration connection disables JIT. The runner allows 5 seconds to connect, 20 seconds per statement, 30 seconds per lock wait and 30 seconds idle in a transaction. The statement timeout includes time spent waiting for a lock. The runner cancels the run after 10 minutes.
- The inventory transcript lookup backfill uses a transaction-local 60-second statement timeout. The longer statement window covers the execution JSON scan, backfill writes and index creation. The lock and run timeouts still apply.
- `TestMigrationScale` exercises the startup statement limit on a populated database with a production-sized execution table and closed-task history, then checks that an archive page completes within the task lifecycle audit's interval.
- SIGTERM and SIGINT request cancellation of active startup SQL with PostgreSQL CancelRequest. PostgreSQL confirms cancellation with SQLSTATE `57014` and the message `canceling statement due to user request`. If the server does not respond, the client socket has a 5-second fallback deadline. Connection close and transaction rollback each use a fresh 5-second context.
