package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestPinnedIndexMigrationUsesCatalogWithCustomSearchPath(t *testing.T) {
	sock, port, bin := ensureTestPostgres(t)
	name := fmt.Sprintf("fleet_go_test_%d_%d", os.Getpid(), testDBSeq.Add(1))
	t.Cleanup(func() { dropTestDB(sock, port, name) })
	if err := provisionTestDB(bin, sock, port, name); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	url := testPGURL("fleet", name, sock, port) + "&search_path=shadow%2Cpublic%2Cpg_catalog&default_transaction_isolation=repeatable%20read"
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, `
CREATE SCHEMA shadow;
CREATE FUNCTION shadow.jsonb_typeof(pg_catalog.jsonb, integer DEFAULT 0)
RETURNS text LANGUAGE plpgsql IMMUTABLE AS $$
BEGIN RAISE EXCEPTION 'fixture overload invoked'; END
$$;
CREATE TABLE public.execution(definitions pg_catalog.jsonb, started_at pg_catalog.timestamptz);
INSERT INTO public.execution VALUES ('[]', now()), ('["fixture"]', now());
`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, "SELECT jsonb_typeof('[]'::pg_catalog.jsonb)"); err == nil {
		t.Fatal("test search path did not select the defaulted overload")
	}
	body, err := migrationFS.ReadFile("migrations/" + pinnedIndexMigrationID + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	step := []migration{{id: pinnedIndexMigrationID, body: string(body)}}
	if _, err := conn.Exec(ctx, "ALTER TABLE public.execution ALTER COLUMN definitions TYPE text"); err != nil {
		t.Fatal(err)
	}
	if err := applyMigrations(ctx, url, step); err == nil || !strings.Contains(err.Error(), "requires public.execution definitions jsonb") {
		t.Fatalf("changed column type was not rejected before index creation: %v", err)
	}
	if _, err := conn.Exec(ctx, "ALTER TABLE public.execution ALTER COLUMN definitions TYPE pg_catalog.jsonb USING definitions::pg_catalog.jsonb"); err != nil {
		t.Fatal(err)
	}
	// Keep the DDL uncommitted until the migration has reached its SHARE lock.
	// An earlier Repeatable Read snapshot still has the old started_at type.
	ddl, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer ddl.Rollback(context.Background())
	if _, err := ddl.Exec(ctx, "ALTER TABLE public.execution ALTER COLUMN started_at TYPE timestamp"); err != nil {
		t.Fatal(err)
	}
	migrationCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	migrationConn, err := connectMigration(migrationCtx, url)
	if err != nil {
		t.Fatal(err)
	}
	pid := int32(migrationConn.PgConn().PID())
	done := make(chan error, 1)
	go func() {
		err := applyMigrationSteps(migrationCtx, migrationConn, step)
		closeMigration(migrationConn)
		done <- err
	}()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err := ddl.QueryRow(migrationCtx, "SELECT pg_catalog.pg_backend_pid() = ANY(pg_catalog.pg_blocking_pids($1))", pid).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("migration returned before waiting for the table lock: %v", err)
		case <-migrationCtx.Done():
			t.Fatal("migration never waited for the table lock")
		case <-ticker.C:
		}
	}
	if err := ddl.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "requires public.execution definitions jsonb and started_at timestamptz") {
		t.Fatalf("concurrent type change was not rejected after acquiring the table lock: %v", err)
	}
	if _, err := conn.Exec(ctx, "ALTER TABLE public.execution ALTER COLUMN started_at TYPE pg_catalog.timestamptz"); err != nil {
		t.Fatal(err)
	}
	if err := applyMigrations(ctx, url, step); err != nil {
		t.Fatal(err)
	}
	var applied bool
	if err := conn.QueryRow(ctx, `
SELECT pg_catalog.to_regclass('public.execution_pinned') IS NOT NULL
    AND EXISTS(SELECT 1 FROM shadow.schema_migration WHERE id = $1)
`, pinnedIndexMigrationID).Scan(&applied); err != nil || !applied {
		t.Fatalf("index or migration ledger missing: %v, %v", applied, err)
	}
}

// Requirement: a database migrated before migration files existed (schema_migration keyed by version int, every numbered
// section applied) converts in place, runs none of its numbered sections again, then runs the files it lacks, also one
// named before a file it already ran (two branches landing in either order). Risk: the first start after the release
// reruns migration 1 and fails, or skips a file that landed late.
func TestMigrationConvertsNumberedDatabase(t *testing.T) {
	sock, port, bin := ensureTestPostgres(t)
	name := fmt.Sprintf("fleet_go_test_%d_%d", os.Getpid(), testDBSeq.Add(1))
	t.Cleanup(func() { dropTestDB(sock, port, name) })
	if err := provisionTestDB(bin, sock, port, name); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	url := testPGURL("fleet", name, sock, port)
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	// Build only the numbered schema, then give it the ledger used by the old runner.
	numbered := ms[:timestampedMigrationStart(t, ms)]
	if err := applyMigrations(ctx, url, numbered); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `CREATE TABLE numbered_migration(version int PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
		INSERT INTO numbered_migration SELECT version, applied_at FROM schema_migration;
		DROP TABLE schema_migration;
		ALTER TABLE numbered_migration RENAME TO schema_migration;
		ALTER TABLE schema_migration RENAME CONSTRAINT numbered_migration_pkey TO schema_migration_pkey;`); err != nil {
		t.Fatal(err)
	}
	later := migration{id: "20991231T2359Z_later", body: "CREATE TABLE migration_probe_later(x int);"}
	if err := applyMigrations(ctx, url, append(ms, later)); err != nil {
		t.Fatal(err)
	}
	// A branch whose file is named earlier lands after the later one ran.
	earlier := migration{id: "20991231T2358Z_earlier", body: "CREATE TABLE migration_probe_earlier(x int);"}
	if err := applyMigrations(ctx, url, append(ms, earlier, later)); err != nil {
		t.Fatal(err)
	}
	var n, maxVersion int
	if err := conn.QueryRow(ctx, `SELECT count(*), max(version) FROM schema_migration
		WHERE to_regclass('migration_probe_later') IS NOT NULL AND to_regclass('migration_probe_earlier') IS NOT NULL`).Scan(&n, &maxVersion); err != nil {
		t.Fatal(err)
	}
	if n != len(ms)+2 || maxVersion != latestNumbered(t) {
		t.Fatalf("schema_migration: %d rows (want %d), max(version) %d", n, len(ms)+2, maxVersion)
	}
	// An older coordinator's check still reads the numbers.
	var applied bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migration WHERE version = 1)`).Scan(&applied); err != nil || !applied {
		t.Fatalf("version 1 applied = %v, %v", applied, err)
	}
}

func latestNumbered(t *testing.T) int {
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, m := range ms {
		var v int
		if _, err := fmt.Sscanf(m.id, "%d", &v); err == nil && fmt.Sprint(v) == m.id {
			n = v
		}
	}
	return n
}

// Requirement: a data migration sees every row of a table with FORCE ROW LEVEL SECURITY, whichever project holds it,
// without setting the project scope itself. Risk: the owner role is subject to the table's policies, so the migration's
// UPDATE or DELETE matches no row and nothing fails (20261126T1249Z_unpurge_dam_pages left dam's purge marks in place).
func TestMigrationSeesRowsUnderForcedRLS(t *testing.T) {
	sock, port, _ := ensureTestPostgres(t)
	name := fmt.Sprintf("fleet_go_test_%d_%d", os.Getpid(), testDBSeq.Add(1))
	cloneTestDB(t, name)
	ctx := context.Background()
	url := testPGURL("fleet", name, sock, port)
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var forced bool
	if err := conn.QueryRow(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE oid = 'purged_hash'::regclass`).Scan(&forced); err != nil || !forced {
		t.Fatalf("purged_hash FORCE ROW LEVEL SECURITY = %v, %v: pick another forced table for this check", forced, err)
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('fleet.project_ids', '*', true);
		INSERT INTO purged_hash(project_id, scope, content_hash, reason) VALUES
		 ('dam', 'prod', 'probe-update', 'before'), ('other', 'prod', 'probe-update', 'before'), ('dam', 'prod', 'probe-delete', 'before')`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	probe := migration{id: "20991231T2357Z_forced_rls_probe", body: `UPDATE purged_hash SET reason = 'after' WHERE content_hash = 'probe-update';
DELETE FROM purged_hash WHERE content_hash = 'probe-delete';`}
	if err := applyMigrations(ctx, url, append(ms, probe)); err != nil {
		t.Fatal(err)
	}
	var updated, deletedLeft int
	if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('fleet.project_ids', '*', true)`); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE content_hash = 'probe-update' AND reason = 'after'),
			count(*) FILTER (WHERE content_hash = 'probe-delete') FROM purged_hash`).Scan(&updated, &deletedLeft)
	}); err != nil {
		t.Fatal(err)
	}
	if updated != 2 || deletedLeft != 0 {
		t.Fatalf("migration under FORCE RLS: %d rows updated (want 2), %d rows left to delete (want 0)", updated, deletedLeft)
	}
}

// Requirement: the rows a migration changes, deletes or drops a column of are saved in its own transaction, go back with
// the statements of migrations/README.md without undoing later writes, stay closed to the application role and are gone
// after 7 days. Risk: a release relies on last night's dump, so a row the helper misses is lost.
func TestMigrationSavesOldRows(t *testing.T) {
	sock, port, _ := ensureTestPostgres(t)
	name := fmt.Sprintf("fleet_go_test_%d_%d", os.Getpid(), testDBSeq.Add(1))
	cloneTestDB(t, name)
	ctx := t.Context()
	url := testPGURL("fleet", name, sock, port)
	apply := func(id, body string) {
		t.Helper()
		if err := applyMigrations(ctx, url, []migration{{id: id, body: body}}); err != nil {
			t.Fatal(err)
		}
	}
	const saved = "20991231T2350Z_loses"
	apply("20991231T2349Z_fixture", `CREATE TABLE probe(id text PRIMARY KEY, state text NOT NULL, note text, project_id text);
CREATE TABLE probe_child(probe_id text REFERENCES probe ON DELETE CASCADE, n int, state text, PRIMARY KEY (probe_id, n));
ALTER TABLE probe_child ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE probe ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
CREATE POLICY project_scope ON probe FOR ALL TO public USING (fleet_visible(project_id));
CREATE POLICY fill ON probe_child FOR ALL TO public USING (true);
INSERT INTO probe VALUES ('kept', 'old', 'n1', 'dam'), ('gone', 'old', 'n2', 'dam'), ('other', 'other', 'n3', 'dam');
INSERT INTO probe_child VALUES ('gone', 1, 'c1'), ('gone', 2, 'c2'), ('kept', 1, 'c3');
-- Rows this policy hides from every scope, as personal_lab_draft hides drafts.
DROP POLICY fill ON probe_child;`)
	apply(saved, `SELECT migration_save_changes('probe');
UPDATE probe SET state = 'middle' WHERE state = 'old';
UPDATE probe SET state = 'new' WHERE state = 'middle';
DELETE FROM probe WHERE id = 'gone';
SELECT migration_save_table('probe_child');
ALTER TABLE probe_child DROP COLUMN state;`)
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	expect := func(what, query, want string) {
		t.Helper()
		var got string
		if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT set_config('fleet.project_ids', '*', true)`); err != nil {
				return err
			}
			return tx.QueryRow(ctx, query).Scan(&got)
		}); err != nil || got != want {
			t.Fatalf("%s: %q, want %q (%v)", what, got, want, err)
		}
	}
	expect("saved rows", `SELECT string_agg(table_name || ' ' || row_key::text || ' ' || coalesce(old_row->>'state', ''), '; ' ORDER BY table_name, row_key)
		FROM fleet_saved.migration_row WHERE migration = '`+saved+`'`,
		`probe {"id": "gone"} old; probe {"id": "kept"} old; probe_child {"n": 1, "probe_id": "gone"} c1; probe_child {"n": 1, "probe_id": "kept"} c3; probe_child {"n": 2, "probe_id": "gone"} c2`)
	expect("row security forced again", `SELECT relforcerowsecurity::text FROM pg_class WHERE oid = 'probe_child'::regclass`, "true")
	expect("leftover triggers", `SELECT count(*)::text FROM pg_trigger WHERE tgname LIKE 'migration_save%'`, "0")

	// A write after the migration, which putting the rows back must keep.
	apply("20991231T2351Z_later_write", `UPDATE probe SET note = 'later' WHERE id = 'kept';`)
	apply("20991231T2352Z_put_back", `SELECT migration_save_changes('probe');
UPDATE probe t SET state = o.state
FROM fleet_saved.migration_row s, jsonb_populate_record(NULL::probe, s.old_row) o
WHERE s.migration = '`+saved+`' AND s.table_name = 'probe' AND t.id = o.id;
INSERT INTO probe (id, state, note, project_id)
SELECT o.id, o.state, o.note, o.project_id FROM fleet_saved.migration_row s, jsonb_populate_record(NULL::probe, s.old_row) o
WHERE s.migration = '`+saved+`' AND s.table_name = 'probe' ON CONFLICT (id) DO NOTHING;`)
	expect("rows put back", `SELECT string_agg(concat_ws(' ', id, state, note), '; ' ORDER BY id) FROM probe`, "gone old n2; kept old later; other other n3")

	app, err := pgx.Connect(ctx, testPGURL("fleet_app", name, sock, port))
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close(context.Background())
	if _, err := app.Exec(ctx, "SELECT 1 FROM fleet_saved.migration_row"); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("the application role read saved rows: %v", err)
	}
	if _, err := conn.Exec(ctx, `UPDATE fleet_saved.migration_row SET saved_at = now() - interval '8 days' WHERE migration = $1`, saved); err != nil {
		t.Fatal(err)
	}
	var pruned int
	if err := app.QueryRow(ctx, "SELECT migration_saved_row_prune()").Scan(&pruned); err != nil || pruned != 5 {
		t.Fatalf("pruned %d rows, want 5: %v", pruned, err)
	}
	expect("rows still inside their 7 days", `SELECT count(*)::text FROM fleet_saved.migration_row`, "1")
}

// A legacy subscription take may follow an explicit take or a different requester.
// The upgrade restores only dispatch-written directors and keeps historical runs.
func TestMigrationRestoresDispatchDirectors(t *testing.T) {
	e := openTestCoordinator(t, false)
	const migrationID = "20261208T1959Z_restore_dispatch_directors"
	body, err := migrationFS.ReadFile("migrations/" + migrationID + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `
		INSERT INTO task(id,title,project_id,state,directed_by,requested_by,taken_from) VALUES
		('dispatch','Dispatch','desiign','waiting','fleet-machine-holder','requester@trial.test','interim@trial.test'),
		('explicit-first','Explicit first','desiign','waiting','fleet-machine-holder','requester@trial.test','taker@trial.test'),
		('explicit-last','Explicit last','desiign','waiting','fleet-machine-holder','requester@trial.test','taker@trial.test'),
		('closed','Closed','desiign','completed','fleet-machine-holder','requester@trial.test','original@trial.test');
		INSERT INTO session(id,project_id,task_id,directed_by,archived_at)
		SELECT 'session-'||id,project_id,id,'fleet-machine-holder',CASE WHEN id='closed' THEN now() END FROM task;
		INSERT INTO audit_log(id,target,field,value,actor,project_id)
		VALUES ('explicit-before','task:explicit-first','directedBy','"taker@trial.test"','taker@trial.test','desiign');
		INSERT INTO execution(id,project_id,task_id,session_id,kind,state,directed_by,account_id,data)
		VALUES ('earliest','desiign','dispatch','session-dispatch','agent_run','succeeded','interim@trial.test','old-account',
			'{"takenFrom":"original@trial.test","effectiveAccount":{"holder":"interim@trial.test","accountId":"old-account","taken":true}}');
		INSERT INTO execution(id,project_id,task_id,session_id,kind,state,directed_by,account_id,data)
		SELECT 'run-'||id,project_id,id,'session-'||id,'agent_run','succeeded',directed_by,'new-account',
			jsonb_build_object('takenFrom','original@trial.test',
			'effectiveAccount',jsonb_build_object('holder',directed_by,'accountId','new-account','taken',true))
		FROM task;
		INSERT INTO command(id,execution_id,session_id,kind,status)
		SELECT 'start-'||id,id,session_id,'start','completed' FROM execution;
		INSERT INTO audit_log(id,target,field,value,actor,project_id)
		VALUES ('explicit-after','task:explicit-last','directedBy','"fleet-machine-holder"','fleet-machine-holder','desiign');
		DELETE FROM schema_migration WHERE id='20261208T1959Z_restore_dispatch_directors';
	`)
	conn, err := e.ownerStore.pool.Acquire(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if err := applyMigrationSteps(e.ctx, conn.Conn(), []migration{{id: migrationID, body: string(body)}}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		id, taskDirector, takenFrom, sessionDirector string
	}{
		{"dispatch", "original@trial.test", "", "original@trial.test"},
		{"explicit-first", "taker@trial.test", "", "original@trial.test"},
		{"explicit-last", "fleet-machine-holder", "taker@trial.test", "original@trial.test"},
		{"closed", "fleet-machine-holder", "original@trial.test", "fleet-machine-holder"},
	} {
		var taskDirector, takenFrom, sessionDirector, runDirector string
		err := conn.QueryRow(e.ctx, `SELECT t.directed_by,coalesce(t.taken_from,''),s.directed_by,e.directed_by
			FROM task t JOIN session s ON s.task_id=t.id JOIN execution e ON e.id='run-'||t.id WHERE t.id=$1`, want.id).
			Scan(&taskDirector, &takenFrom, &sessionDirector, &runDirector)
		if err != nil || taskDirector != want.taskDirector || takenFrom != want.takenFrom ||
			sessionDirector != want.sessionDirector || runDirector != "fleet-machine-holder" {
			t.Fatalf("%s: task=%q takenFrom=%q session=%q run=%q err=%v", want.id, taskDirector, takenFrom, sessionDirector, runDirector, err)
		}
	}
}
