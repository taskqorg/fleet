package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"regexp"
	"sort"
	"strings"
	"time"

	"fleet/coordinator/db"
	"fleet/updatedrain"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
)

// Migrations (docs/designs/fleet-standard.md, S1 "Migrations"): one file per migration in migrations/, named
// <UTC time>_<slug>.sql (20261126T0315Z_history.sql). Its id is the name without .sql; schema_migration records each
// applied id. Two branches that each add a migration add two different files: neither git nor the runner sees a clash,
// and no number is taken in advance. schema.sql holds the numbered migrations written before (ids "1" to "122"), which
// run first, in number order; the files run after them, in name order.
//
// The runner applies every id the database has not recorded yet, so a migration that lands after a later-named one was
// already applied still runs. Migrations of parallel branches are independent by construction (neither branch saw the
// other's); a migration that builds on another file is named after it, which a fresh database (every CI run) checks.

//go:embed schema.sql
var schemaSQL string

//go:embed migrations
var migrationFS embed.FS

// migrationFileName: <yyyymmdd>T<hhmm>Z_<slug>.sql, the UTC time it was written and a lower-case slug.
var migrationFileName = regexp.MustCompile(`^[0-9]{8}T[0-9]{4}Z_[a-z0-9_]+\.sql$`)

var migrationSplit = regexp.MustCompile(`(?m)^-- migration (\d+)`)

type migration struct {
	id   string
	body string
}

// migrations lists every migration in the order a fresh database applies them: the numbered sections of schema.sql,
// then the files of migrations/ by name.
func migrations() ([]migration, error) {
	var out []migration
	text := schemaSQL
	idx := migrationSplit.FindAllStringSubmatchIndex(text, -1)
	for i, m := range idx {
		end := len(text)
		if i+1 < len(idx) {
			end = idx[i+1][0]
		}
		out = append(out, migration{id: text[m[2]:m[3]], body: text[m[0]:end]})
	}
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	for _, name := range names {
		base := strings.TrimPrefix(name, "migrations/")
		if !migrationFileName.MatchString(base) {
			return nil, errors.New("migrations/" + base + ": name it <yyyymmdd>T<hhmm>Z_<slug>.sql (UTC, lower-case slug)")
		}
		b, err := migrationFS.ReadFile(name)
		if err != nil {
			return nil, err
		}
		out = append(out, migration{id: strings.TrimSuffix(base, ".sql"), body: string(b)})
	}
	// A repeated id would run once and skip the other silently: refuse to start instead.
	seen := map[string]bool{}
	for _, m := range out {
		if seen[m.id] {
			return nil, errors.New("migration " + m.id + " is defined twice: write the later one as a new file in migrations/ (migrations/README.md)")
		}
		seen[m.id] = true
	}
	return out, nil
}

// migrationsText: every migration's SQL in apply order, for checks that read the schema source.
func migrationsText() string {
	ms, err := migrations()
	if err != nil {
		panic(err)
	}
	var b strings.Builder
	for _, m := range ms {
		b.WriteString(m.body)
		b.WriteString("\n")
	}
	return b.String()
}

// migrationIDs: the ids this build carries, one per line (`fleet-coordinator migrations`). fleet-update dumps the
// database before a release only when one of them is missing from schema_migration (docs/designs/fleet-self-update.md,
// step 8).
func migrationIDs(backupMode, applied string, pinnedIndexTyped bool) (string, error) {
	ms, err := migrations()
	if err != nil {
		return "", err
	}
	have := map[string]bool{}
	for _, id := range strings.Fields(applied) {
		have[id] = true
	}
	ids := make([]string, len(ms))
	priorPending := false
	for i, m := range ms {
		ids[i] = m.id
		firstLine, _, _ := strings.Cut(m.body, "\n")
		switch {
		case backupMode == "1" && firstLine == "-- fleet: event-independent":
			ids[i] += " event-independent"
		case backupMode == "2" && !have[m.id]:
			reuse := false
			if m.id == pinnedIndexMigrationID {
				reuse = !priorPending && pinnedIndexTyped && shippedPinnedIndex(m.body)
			} else {
				reuse = migrationReusesBackup(m.body)
			}
			if reuse {
				ids[i] += " reuse-safe"
			}
			priorPending = true
		}
	}
	return strings.Join(ids, "\n"), nil
}

// migrationLedgerDDL initializes both ledgers. It creates schema_migration keyed by ID or converts the earlier ledger keyed by
// number (version int) in place: each number becomes its id ("120"). version stays as a column generated from a
// numeric id, so an older coordinator's check (WHERE version = N) and an older updater's max(version) still read it.
const migrationLedgerDDL = `
CREATE TABLE IF NOT EXISTS schema_migration(
 id text PRIMARY KEY,
 applied_at timestamptz NOT NULL DEFAULT now(),
 version int GENERATED ALWAYS AS (CASE WHEN id ~ '^[0-9]+$' THEN id::int END) STORED
);
DO $$
BEGIN
 IF NOT EXISTS (SELECT 1 FROM information_schema.columns
   WHERE table_schema = current_schema() AND table_name = 'schema_migration' AND column_name = 'id') THEN
  ALTER TABLE schema_migration ADD COLUMN id text;
  UPDATE schema_migration SET id = version::text;
  ALTER TABLE schema_migration DROP CONSTRAINT schema_migration_pkey;
  ALTER TABLE schema_migration ALTER COLUMN id SET NOT NULL, ADD PRIMARY KEY (id);
  ALTER TABLE schema_migration DROP COLUMN version;
  ALTER TABLE schema_migration ADD COLUMN version int GENERATED ALWAYS AS (CASE WHEN id ~ '^[0-9]+$' THEN id::int END) STORED;
 END IF;
END $$;
CREATE TABLE IF NOT EXISTS schema_file(
 name text PRIMARY KEY,
 sha256 text NOT NULL,
 applied_at timestamptz NOT NULL DEFAULT now()
);
-- The old rows a migration saved (migrations/README.md, "Existing data"). They can hold anything their tables hold, so
-- they are in a schema of their own that only the owner role may use: no default privilege and no read grant on the
-- tables of public reaches them.
CREATE SCHEMA IF NOT EXISTS fleet_saved;
CREATE TABLE IF NOT EXISTS fleet_saved.migration_row(
 migration text NOT NULL,
 table_name text NOT NULL,
 row_key jsonb NOT NULL,
 old_row jsonb NOT NULL,
 saved_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (migration, table_name, row_key)
);`

const (
	migrationConnectTimeout = 5 * time.Second
	migrationRunTimeout     = 10 * time.Minute
	migrationCancelTimeout  = 5 * time.Second
)

// The connection uses a socket deadline during authentication, then can cancel SQL with its backend key.
type migrationContextWatcher struct{ ctxwatch.Handler }

// migrate checks both ledgers without the advisory lock. Pending steps recheck their ledger under the lock.
// Migration 6's JavaScript document move is a no-op on an empty database and is not ported.
func migrate(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, migrationRunTimeout)
	defer cancel()

	ms, err := migrations()
	if err != nil {
		return err
	}
	files, err := schemaFiles()
	if err != nil {
		return err
	}
	conn, err := connectMigration(ctx, url)
	if err != nil {
		return err
	}
	defer closeMigration(conn)

	current, err := migrationCurrent(ctx, conn, ms, files)
	if err != nil {
		return fmt.Errorf("migration startup probe: %w", err)
	}
	if !current {
		if err := applyMigrationSteps(ctx, conn, ms); err != nil {
			return err
		}
		if err := applySchemaFiles(ctx, conn, files); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func connectMigration(ctx context.Context, url string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	// Append to existing startup options and enforce the migration settings even if the URL specifies them.
	for _, key := range []string{"jit", "lock_timeout", "statement_timeout", "idle_in_transaction_session_timeout"} {
		delete(cfg.RuntimeParams, key)
	}
	cfg.RuntimeParams["options"] = strings.TrimSpace(cfg.RuntimeParams["options"] +
		" -c jit=off -c lock_timeout=30s -c statement_timeout=20s -c idle_in_transaction_session_timeout=30s")
	cfg.DefaultQueryExecMode = pgx.QueryExecModeExec
	var watcher *migrationContextWatcher
	cfg.BuildContextWatcherHandler = func(conn *pgconn.PgConn) ctxwatch.Handler {
		watcher = &migrationContextWatcher{Handler: &pgconn.DeadlineContextWatcherHandler{Conn: conn.Conn()}}
		return watcher
	}
	ctx, cancel := context.WithTimeout(ctx, migrationConnectTimeout)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	watcher.Handler = &pgconn.CancelRequestContextWatcherHandler{Conn: conn.PgConn(), DeadlineDelay: migrationCancelTimeout}
	return conn, nil
}

func closeMigration(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), migrationCancelTimeout)
	defer cancel()
	_ = conn.Close(ctx)
}

func migrationCurrent(ctx context.Context, conn *pgx.Conn, ms []migration, files []schemaFile) (bool, error) {
	params := db.MigrationCurrentParams{
		Ids:    make([]string, len(ms)),
		Names:  make([]string, len(files)),
		Hashes: make([]string, len(files)),
	}
	for i, m := range ms {
		params.Ids[i] = m.id
	}
	for i, file := range files {
		params.Names[i], params.Hashes[i] = file.name, file.hash
	}
	current, err := db.New(conn).MigrationCurrent(ctx, params)
	var pgErr *pgconn.PgError
	// A fresh database lacks the ledgers. A numbered ledger lacks schema_migration.id.
	if errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "42703") {
		return false, nil
	}
	return current, err
}

func applyMigrationSteps(ctx context.Context, conn *pgx.Conn, ms []migration) error {
	return applyMigrationStepsWithTriggerDropApproval(ctx, conn, ms, checkTriggerDropDatabase, func(ctx context.Context) (time.Time, error) {
		until, err := updatedrain.RequestTriggerDropStart(ctx, conn.PgConn().PID())
		if err != nil {
			return time.Time{}, err
		}
		return until, updatedrain.CheckProductionTriggerDropPeer(ctx, conn.PgConn().Conn())
	})
}

func checkTriggerDropDatabase(ctx context.Context, q *db.Queries, conn net.Conn) error {
	if err := updatedrain.CheckProductionTriggerDropPeer(ctx, conn); err != nil {
		return err
	}
	matches, err := q.MigrationTriggerDropDatabaseMatches(ctx, db.MigrationTriggerDropDatabaseMatchesParams{
		DatabaseName: updatedrain.TriggerDropDatabase, RoleName: updatedrain.TriggerDropDatabaseRole,
	})
	if err != nil {
		return err
	}
	if !matches {
		return errors.New("guarded trigger migration database or role differs from the PDS18 backup/ledger endpoint")
	}
	return nil
}

func applyMigrationStepsWithTriggerDropApproval(ctx context.Context, conn *pgx.Conn, ms []migration,
	checkTriggerDropDB func(context.Context, *db.Queries, net.Conn) error,
	approveTriggerDrop func(context.Context) (time.Time, error),
) error {
	if err := migrateLocked(ctx, conn, "", func(_ *db.Queries, tx pgx.Tx) error {
		saving, err := migrationSaveFunctions()
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, migrationLedgerDDL+saving, pgx.QueryExecModeSimpleProtocol)
		return err
	}); err != nil {
		return fmt.Errorf("migration ledgers: %w", err)
	}
	for _, m := range ms {
		pinnedIndex := m.id == pinnedIndexMigrationID && shippedPinnedIndex(m.body)
		guardedDrop := m.id == updatedrain.TriggerDropMigrationID
		var isolation pgx.TxIsoLevel
		if pinnedIndex || guardedDrop {
			// These checks must use a new snapshot after taking the lock,
			// even when the connection defaults to Repeatable Read.
			isolation = pgx.ReadCommitted
		}
		err := migrateLocked(ctx, conn, isolation, func(q *db.Queries, tx pgx.Tx) error {
			if guardedDrop {
				if err := q.MigrationSetSearchPath(ctx, "pg_catalog, public, pg_temp"); err != nil {
					return err
				}
			}
			// Decided under the lock: another coordinator may have applied this migration while this one waited for it.
			if applied, err := q.MigrationApplied(ctx, m.id); err != nil || applied {
				return err
			}
			// Full visibility, local to this transaction: all projects (fleet.project_ids='*') and tombstoned rows
			// (fleet.deleted=on). Tables with FORCE ROW LEVEL SECURITY apply their policies to the owner role too, so
			// without it a data migration's UPDATE or DELETE silently matches no row (20261126T1249Z_unpurge_dam_pages).
			if err := q.MigrationScope(ctx, m.id); err != nil {
				return err
			}
			if pinnedIndex {
				if err := applyShippedPinnedIndex(ctx, q); err != nil {
					return err
				}
			} else {
				if m.id == inventoryTranscriptMigration {
					// Production's execution JSON scan alone approached the default
					// statement timeout. Give this backfill room for writes and index
					// builds while keeping the standard lock and run timeouts.
					if err := q.LiveStatementTimeout(ctx, "60s"); err != nil {
						return err
					}
				}
				if guardedDrop && !updatedrain.IsolatedTriggerDropDB(conn.PgConn().Conn()) {
					if err := checkTriggerDropDB(ctx, q, conn.PgConn().Conn()); err != nil {
						return err
					}
					// The reviewed migration takes this same lock first. Obtain it
					// before authorization so waiting for the table cannot spend the grant.
					if _, err := tx.Exec(ctx, "LOCK TABLE public.trigger IN ACCESS EXCLUSIVE MODE"); err != nil {
						return err
					}
					until, err := approveTriggerDrop(ctx)
					if err != nil {
						return err
					}
					if !time.Now().Before(until) {
						return errors.New("guarded trigger migration first-start approval expired before execution")
					}
				}
				// Simple protocol runs the whole migration in one query inside the transaction.
				if _, err := tx.Exec(ctx, m.body, pgx.QueryExecModeSimpleProtocol); err != nil {
					return err
				}
			}
			if err := installMigrationSchema(ctx, tx, m.id); err != nil {
				return err
			}
			if err := q.MigrationSaveFinish(ctx); err != nil {
				return err
			}
			return q.MigrationRecord(ctx, m.id)
		})
		if err != nil {
			return fmt.Errorf("migration %s: %w", m.id, err)
		}
	}
	return nil
}

// Keep the shipped migration immutable. Resolve its one statement against the
// PostgreSQL catalog even when the migration connection uses another search path.
func applyShippedPinnedIndex(ctx context.Context, q *db.Queries) error {
	searchPath, err := q.MigrationSearchPath(ctx)
	if err != nil {
		return err
	}
	if err := q.MigrationSetSearchPath(ctx, "pg_catalog, pg_temp"); err != nil {
		return err
	}
	if err := q.MigrationLockPinnedIndexTable(ctx); err != nil {
		return err
	}
	typed, err := q.MigrationPinnedIndexColumns(ctx)
	if err != nil {
		return err
	}
	if !typed {
		return errors.New("pinned execution index requires public.execution definitions jsonb and started_at timestamptz")
	}
	if err := q.MigrationCreatePinnedIndex(ctx); err != nil {
		return err
	}
	return q.MigrationSetSearchPath(ctx, searchPath)
}

// The canonical definitions load in dependency order.
//
//go:embed schema/*.sql
var schemaFS embed.FS

var schemaFileOrder = []string{"functions.sql", "triggers.sql", "policies.sql"}

type schemaFile struct {
	name string
	body string
	hash string
}

func schemaFiles() ([]schemaFile, error) {
	files := make([]schemaFile, 0, len(schemaFileOrder))
	for _, name := range schemaFileOrder {
		body, err := schemaFS.ReadFile("schema/" + name)
		if err != nil {
			return nil, err
		}
		files = append(files, schemaFile{name: name, body: string(body), hash: fmt.Sprintf("%x", sha256.Sum256(body))})
	}
	return files, nil
}

func applySchemaFiles(ctx context.Context, conn *pgx.Conn, files []schemaFile) error {
	for _, file := range files {
		err := migrateLocked(ctx, conn, "", func(q *db.Queries, tx pgx.Tx) error {
			have, err := q.SchemaFileHash(ctx, file.name)
			if err == nil && have == file.hash {
				return nil
			}
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if _, err := tx.Exec(ctx, file.body, pgx.QueryExecModeSimpleProtocol); err != nil {
				return err
			}
			if file.name == "functions.sql" {
				if err := q.MigrationScope(ctx, "schema/"+file.name); err != nil {
					return err
				}
				if err := q.ResourceReconcileTombstones(ctx); err != nil {
					return err
				}
			}
			return q.SchemaFileRecord(ctx, db.SchemaFileRecordParams{Name: file.name, Sha256: file.hash})
		})
		if err != nil {
			return fmt.Errorf("schema/%s: %w", file.name, err)
		}
	}
	return nil
}

// migrationSaveFunctions: the row-saving helpers of schema/functions.sql. That file is applied after the migrations, and
// they call the helpers, so the runner installs them first.
func migrationSaveFunctions() (string, error) {
	raw, err := schemaFS.ReadFile("schema/functions.sql")
	if err != nil {
		return "", err
	}
	const create = "\nCREATE OR REPLACE FUNCTION "
	var out strings.Builder
	for _, block := range strings.Split(string(raw), create)[1:] {
		if strings.HasPrefix(block, "public.migration_save") {
			out.WriteString(create + block)
		}
	}
	if out.Len() == 0 {
		return "", errors.New("row-saving functions missing from functions.sql")
	}
	return out.String(), nil
}

const (
	taskSiteReleaseMigration       = "20261202T1049Z_task_site_releases"
	inventoryTranscriptMigration   = "20261226T0611Z_inventory_transcript_refs"
	pipelineRequestLookupMigration = "20270102T0315Z_pipeline_request_lookup"
)

// Install write-through triggers and policies atomically with their tables.
func installMigrationSchema(ctx context.Context, tx pgx.Tx, id string) error {
	type schemaPart struct{ file, start, end string }
	var parts []schemaPart
	switch id {
	case taskSiteReleaseMigration:
		parts = []schemaPart{
			{"functions.sql", "CREATE OR REPLACE FUNCTION public.task_site_release_retain()", "$function$;"},
			{"triggers.sql", "CREATE OR REPLACE TRIGGER task_site_release_retain ", ";\n"},
			{"policies.sql", "-- task_site_release\n", "\n\n"},
		}
	case inventoryTranscriptMigration:
		parts = []schemaPart{
			{"functions.sql", "CREATE OR REPLACE FUNCTION public.inventory_session_native_ids(", "$function$;"},
			{"functions.sql", "CREATE OR REPLACE FUNCTION public.inventory_transcript_ref_sync()", "REVOKE ALL ON FUNCTION inventory_transcript_ref_sync() FROM PUBLIC;"},
			{"triggers.sql", "CREATE OR REPLACE TRIGGER inventory_execution_transcript ", ";\n"},
			{"triggers.sql", "CREATE OR REPLACE TRIGGER inventory_session_transcript ", ";\n"},
			{"policies.sql", "-- inventory_transcript_ref\n", "\n\n"},
		}
	case pipelineRequestLookupMigration:
		parts = []schemaPart{
			{"functions.sql", "CREATE OR REPLACE FUNCTION public.pipeline_request_lookup_sync()", "REVOKE ALL ON FUNCTION pipeline_request_lookup_sync() FROM PUBLIC;"},
			{"triggers.sql", "CREATE OR REPLACE TRIGGER pipeline_request_lookup_insert ", ";\n"},
			{"triggers.sql", "CREATE OR REPLACE TRIGGER pipeline_request_lookup_update ", ";\n"},
			{"policies.sql", "-- pipeline_request_lookup\n", "\n\n"},
		}
	}
	for _, part := range parts {
		raw, err := schemaFS.ReadFile("schema/" + part.file)
		if err != nil {
			return err
		}
		_, rest, found := strings.Cut(string(raw), part.start)
		if !found {
			return fmt.Errorf("%s definition %q missing from %s", id, part.start, part.file)
		}
		block, _, found := strings.Cut(rest, part.end)
		if !found {
			return fmt.Errorf("%s definition %q is unterminated in %s", id, part.start, part.file)
		}
		if _, err := tx.Exec(ctx, part.start+block+part.end, pgx.QueryExecModeSimpleProtocol); err != nil {
			return err
		}
	}
	return nil
}
