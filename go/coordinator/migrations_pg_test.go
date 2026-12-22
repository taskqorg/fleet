package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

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

// applyMigrations applies the migrations schema_migration does not list yet, in the order given.
func applyMigrations(ctx context.Context, url string, ms []migration) error {
	ctx, cancel := context.WithTimeout(ctx, migrationRunTimeout)
	defer cancel()
	conn, err := connectMigration(ctx, url)
	if err != nil {
		return err
	}
	defer closeMigration(conn)
	return applyMigrationSteps(ctx, conn, ms)
}
