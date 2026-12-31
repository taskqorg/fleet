package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
	"fleet/updatedrain"

	"github.com/jackc/pgx/v5"
)

// Requirement: migrations/README.md: before a migration that can lose rows there is a fresh backup, unless it saves the
// rows it changes in its own transaction; it sees the rows of every project under FORCE ROW LEVEL SECURITY; the saved
// rows go back without undoing later writes, stay closed to the application role and are gone after 7 days. Risk: rows
// are changed or deleted and nothing can restore them, or the migration matches no row and nothing fails.
func TestMigrationKeepsRows(t *testing.T) {
	for sql, reuse := range map[string]bool{ // true: last night's backup is enough
		"ALTER TABLE task ADD COLUMN priority int; CREATE INDEX task_priority ON task(priority);":                                true,
		"-- DELETE FROM task;\nALTER TABLE task ADD COLUMN note text DEFAULT 'DROP TABLE task';":                                 true,
		"CREATE TABLE fresh (id text PRIMARY KEY); INSERT INTO fresh SELECT id FROM task; UPDATE fresh SET id = 'x' WHERE true;": true,
		"SELECT migration_save_changes('problem'); UPDATE problem SET phase = 'open' WHERE cause = 'x';":                         true,
		"SELECT migration_save_table('bot'); ALTER TABLE bot DROP COLUMN paused;":                                                true,
		"": false,
		"ALTER TABLE task ADD COLUMN other int, DROP COLUMN notes;":  false,
		"ALTER TABLE bot ALTER COLUMN paused TYPE text;":             false,
		"DELETE FROM task WHERE closed;":                             false,
		"WITH d AS (DELETE FROM task RETURNING id) SELECT * FROM d;": false,
		"TRUNCATE task;":                                       false,
		"DROP TABLE task;":                                     false,
		"DO $$ BEGIN DELETE FROM task; END $$;":                false,
		"SELECT cleanup_tasks();":                              false,
		"UPDATE problem SET phase = 'open' WHERE cause = 'x';": false,
		"INSERT INTO system_setting (key, value) VALUES ('x', '1') ON CONFLICT (key) DO UPDATE SET value = '1';":                                                       false,
		"UPDATE problem SET phase = 'open' WHERE cause = 'x'; SELECT migration_save_changes('problem');":                                                               false, // saved too late
		"SELECT migration_save_changes('bot'); UPDATE problem SET phase = 'open' WHERE cause = 'x';":                                                                   false, // another table saved
		"SELECT migration_save_changes('problem') WHERE false; UPDATE problem SET phase = 'open' WHERE cause = 'x';":                                                   false,
		"SELECT migration_save_changes('bot'); ALTER TABLE bot DROP COLUMN paused;":                                                                                    false, // saves changed rows, not a column
		"SELECT migration_save_changes('task'); UPDATE task SET project_id = 'p' WHERE id = 'x';":                                                                      false, // moves entity_code rows too
		"SELECT migration_save_changes('bot'); ALTER TABLE problem ADD CONSTRAINT f FOREIGN KEY (owner) REFERENCES bot ON DELETE CASCADE; DELETE FROM bot WHERE true;": false,
		"SELECT migration_save_changes('problem'); DROP TRIGGER migration_save_delete ON problem; DELETE FROM problem WHERE true;":                                     false,
		"SET LOCAL session_replication_role = replica;":                                                                                                                false,
		"-- fleet: full-copy drops the largest table\nALTER TABLE task ADD COLUMN priority int;":                                                                       false,
	} {
		if got := migrationReusesBackup(sql); got != reuse {
			t.Errorf("last night's backup is enough for %q: %v, want %v", sql, got, reuse)
		}
	}

	sock, port, _ := ensureTestPostgres(t)
	name := fmt.Sprintf("fleet_go_test_%d_%d", os.Getpid(), testDBSeq.Add(1))
	cloneTestDB(t, name)
	ctx := t.Context()
	url := testPGURL("fleet", name, sock, port)
	t.Run("guarded trigger drop first execution", func(t *testing.T) {
		guardedTriggerDropFirstExecution(t, url)
	})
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
INSERT INTO probe VALUES ('kept', 'old', 'n1', 'dam'), ('gone', 'old', 'n2', 'other'), ('other', 'other', 'n3', 'dam');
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

	// What the former hard stop kept for a finished task is cancelled with its reason, on an open task it stays queued.
	leftovers, err := migrationFS.ReadFile("migrations/20261223T1048Z_run_budget_leftovers.sql")
	if err != nil {
		t.Fatal(err)
	}
	apply("20991231T2353Z_kept", `INSERT INTO task(id,title,state) VALUES ('open','Invented','waiting'),('done','Invented','completed');
INSERT INTO session(id,task_id) VALUES ('open','open'),('done','done');
INSERT INTO queued_message(id,session_id,task_id,text,state,source,created_at,payload)
SELECT s.id || ' ' || k.id, s.id, k.task, 'Invented', k.state, 'wake', now(), jsonb_build_object('error', k.error)
FROM session s, (VALUES ('kept',NULL,'queued','run budget reached (15 runs)'),('busy',NULL,'queued','conversation busy'),('sent',NULL,'started','run budget reached (15 runs)')) k(id,task,state,error)
WHERE s.id IN ('open','done');`)
	apply("20991231T2354Z_run_budget_leftovers", string(leftovers))
	expect("messages the hard stop kept", `SELECT string_agg(concat_ws(' ', id, state, payload->>'error'), '; ' ORDER BY id) FROM queued_message`,
		"done busy queued conversation busy; done kept cancelled run budget reached (15 runs); cancelled: the task is finished; done sent started run budget reached (15 runs); "+
			"open busy queued conversation busy; open kept queued run budget reached (15 runs); open sent started run budget reached (15 runs)")

	// The second record of one subscription goes (FLT-134 CLEAN) with nothing open on it, after its login entry and its
	// conversations have moved; the runs stay. With an open run nothing changes. The saved rows bring all of it back.
	record, err := migrationFS.ReadFile("migrations/20261229T1206Z_one_antigravity_record.sql")
	if err != nil {
		t.Fatal(err)
	}
	const state = `SELECT concat_ws('; ', (SELECT string_agg(concat_ws(' ', name, intake, payload->>'switchPct', (SELECT string_agg(b->>'binding', '+') FROM jsonb_array_elements(payload->'bindings') b)), ', ' ORDER BY name)
			FROM managed_account WHERE harness='antigravity'), (SELECT string_agg(left(payload->>'account', 5), ' ' ORDER BY id) FROM session WHERE id LIKE 'agy%'),
		(SELECT count(*) || ' checks' FROM account_check WHERE id='agy'), (SELECT count(*) || ' inspections' FROM account_inspection WHERE id='agy'),
		(SELECT left(account_id, 5) || ' run' FROM execution WHERE id='agy'), (SELECT count(*) || ' readings' FROM limit_reading_latest WHERE scope='agy'))`
	const before = "antigravity-current all fleet-antigravity-windows, fleet-antigravity-pds paused 95 fleet-antigravity-pds; c934c fleet 1e6aa; 1 checks; 1 inspections; c934c run; 1 readings"
	apply("20991231T2355Z_two_records", `INSERT INTO managed_account(id,name,holder,intake,harness,payload) VALUES
('1e6aa2e7-d0b5-42d5-8dd2-73e12172a0ab','antigravity-current','invented','all','antigravity','{"bindings":[{"hostId":"windows","binding":"fleet-antigravity-windows","readiness":"ready"}]}'),
('c934ce58-79e1-48f2-acbc-75757133a6e4','fleet-antigravity-pds','invented','paused','antigravity','{"switchPct":95,"bindings":[{"hostId":"pds18-native","binding":"fleet-antigravity-pds","readiness":"ready"}]}');
INSERT INTO session(id,payload) VALUES ('agy1','{"account":"c934ce58-79e1-48f2-acbc-75757133a6e4"}'),('agy2','{"account":"fleet-antigravity-pds"}'),('agy3','{"account":"1e6aa2e7-d0b5-42d5-8dd2-73e12172a0ab"}');
INSERT INTO account_check(id,account_id) VALUES ('agy','c934ce58-79e1-48f2-acbc-75757133a6e4');
INSERT INTO account_inspection(id,account_id) VALUES ('agy','c934ce58-79e1-48f2-acbc-75757133a6e4');
INSERT INTO limit_reading_latest(account_id,period,scope,event_seq,updated_at,payload) VALUES ('c934ce58-79e1-48f2-acbc-75757133a6e4','5h','agy',1,now(),'{}');
INSERT INTO execution(id,kind,state,account_id) VALUES ('agy','agent_run','running','c934ce58-79e1-48f2-acbc-75757133a6e4');`)
	apply("20991231T2356Z_run_open", string(record))
	expect("a run is open", state, before)
	apply("20991231T2357Z_run_ends", `UPDATE execution SET state='succeeded' WHERE id='agy';`)
	apply("20991231T2358Z_one_record", string(record))
	expect("one record", state, "antigravity-current all fleet-antigravity-windows+fleet-antigravity-pds; 1e6aa 1e6aa 1e6aa; 0 checks; 0 inspections; c934c run; 0 readings")
	apply("20991231T2359Z_two_again", strings.ReplaceAll(`SELECT migration_save_changes('managed_account');
SELECT migration_save_changes('session');
INSERT INTO managed_account(id,name,holder,intake,harness,provider,project_id,payload)
SELECT o.id,o.name,o.holder,o.intake,o.harness,o.provider,o.project_id,o.payload FROM fleet_saved.migration_row s, jsonb_populate_record(NULL::managed_account, s.old_row) o
WHERE s.migration='$from' AND s.table_name='managed_account' AND o.id='c934ce58-79e1-48f2-acbc-75757133a6e4' ON CONFLICT DO NOTHING;
UPDATE managed_account SET payload=jsonb_set(payload,'{bindings}',(SELECT jsonb_agg(b ORDER BY n) FROM jsonb_array_elements(payload->'bindings') WITH ORDINALITY x(b,n) WHERE b->>'binding'<>'fleet-antigravity-pds'))
WHERE id='1e6aa2e7-d0b5-42d5-8dd2-73e12172a0ab';
UPDATE session t SET payload=jsonb_set(t.payload,'{account}',s.old_row->'payload'->'account') FROM fleet_saved.migration_row s
WHERE s.migration='$from' AND s.table_name='session' AND t.id=s.old_row->>'id' AND t.payload->>'account'='1e6aa2e7-d0b5-42d5-8dd2-73e12172a0ab';
INSERT INTO account_check(id,account_id,host_id,binding,project_id,payload)
SELECT o.id,o.account_id,o.host_id,o.binding,o.project_id,o.payload FROM fleet_saved.migration_row s, jsonb_populate_record(NULL::account_check, s.old_row) o
WHERE s.migration='$from' AND s.table_name='account_check' ON CONFLICT DO NOTHING;
INSERT INTO account_inspection(id,account_id,execution_id,host_id,project_id,payload)
SELECT o.id,o.account_id,o.execution_id,o.host_id,o.project_id,o.payload FROM fleet_saved.migration_row s, jsonb_populate_record(NULL::account_inspection, s.old_row) o
WHERE s.migration='$from' AND s.table_name='account_inspection' ON CONFLICT DO NOTHING;`, "$from", "20991231T2358Z_one_record"))
	expect("two records again", state, strings.Replace(before, "1 readings", "0 readings", 1))
}

// This database is already a disposable clone. Wrap its Unix transport so this
// one branch exercises the guarded path without contacting a real updater.
func guardedTriggerDropFirstExecution(t *testing.T, url string) {
	ctx := t.Context()
	if runtime.GOOS == "linux" {
		actual, err := pgx.Connect(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		isolated := updatedrain.IsolatedTriggerDropDB(actual.PgConn().Conn())
		actual.Close(context.Background())
		if !isolated {
			t.Fatal("the real disposable PostgreSQL socket did not qualify under the non-service test identity")
		}
	}
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	dial := cfg.DialFunc
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return struct{ net.Conn }{conn}, nil
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	const id = updatedrain.TriggerDropMigrationID
	if _, err := conn.Exec(ctx, "DELETE FROM schema_migration WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, "CREATE TABLE isolated_drop_probe (keep text, remove text)"); err != nil {
		t.Fatal(err)
	}
	ms := []migration{{id: id, body: "ALTER TABLE isolated_drop_probe DROP COLUMN remove"}}
	check := func(wantApplied bool) {
		t.Helper()
		var applied, columnPresent bool
		err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT FROM schema_migration WHERE id = $1),
			EXISTS (SELECT FROM pg_catalog.pg_attribute
				WHERE attrelid = 'isolated_drop_probe'::regclass AND attname = 'remove' AND NOT attisdropped)`, id).
			Scan(&applied, &columnPresent)
		if err != nil || applied != wantApplied || columnPresent == wantApplied {
			t.Fatalf("applied=%t column-present=%t, want %t/%t: %v", applied, columnPresent, wantApplied, !wantApplied, err)
		}
	}
	denied := errors.New("updater stopped, proof revoked or unavailable")
	wrongDB := errors.New("different migration database or role")
	identityCheck := func(databaseName, roleName string) func(context.Context, *db.Queries, net.Conn) error {
		return func(ctx context.Context, q *db.Queries, _ net.Conn) error {
			matches, err := q.MigrationTriggerDropDatabaseMatches(ctx, db.MigrationTriggerDropDatabaseMatchesParams{
				DatabaseName: databaseName, RoleName: roleName,
			})
			if err != nil {
				return err
			}
			if !matches {
				return wrongDB
			}
			return nil
		}
	}
	checkDB := identityCheck(cfg.Database, cfg.User)
	for _, target := range []struct{ database, role string }{{"other", cfg.User}, {cfg.Database, "other"}} {
		neverApprove := func(context.Context) (time.Time, error) {
			t.Fatal("incorrect database or role requested startup approval")
			return time.Time{}, denied
		}
		err := applyMigrationStepsWithTriggerDropApproval(ctx, conn, ms, identityCheck(target.database, target.role), neverApprove)
		if !errors.Is(err, wrongDB) {
			t.Fatalf("guarded migration accepted the wrong database or role: %v", err)
		}
		check(false)
	}
	apply := func(until time.Time, approvalError error) error {
		return applyMigrationStepsWithTriggerDropApproval(ctx, conn, ms, checkDB, func(context.Context) (time.Time, error) {
			return until, approvalError
		})
	}
	if err := apply(time.Time{}, denied); !errors.Is(err, denied) {
		t.Fatalf("first start with no approval: %v", err)
	}
	check(false)
	if err := apply(time.Now().Add(-time.Second), nil); err == nil || !strings.Contains(err.Error(), "expired before execution") {
		t.Fatalf("first start with stale approval: %v", err)
	}
	check(false)
	if err := apply(time.Now().Add(5*time.Second), nil); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := applyMigrationStepsWithTriggerDropApproval(ctx, conn, ms, checkDB, func(context.Context) (time.Time, error) {
		t.Fatal("already-applied migration requested another approval")
		return time.Time{}, denied
	}); err != nil {
		t.Fatal(err)
	}
	check(true)
	// Later checks in the enclosing fixture use the cloned schema at HEAD.
	if _, err := conn.Exec(ctx, "DROP TABLE isolated_drop_probe"); err != nil {
		t.Fatal(err)
	}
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
