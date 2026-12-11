package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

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

// Requirement: startup and each archive page stay within their existing budgets.
// Risk: an empty or all-open fixture misses production-like retention work.
func TestMigrationScale(t *testing.T) {
	t.Run("numbered upgrade", func(t *testing.T) {
		testMigrationScale(t, "", 20_000, 0, 0, 0)
	})
	t.Run("production archive backlog", func(t *testing.T) {
		const archiveMigration = "20261208T1555Z_archive_closed_task_conversations"
		testMigrationScale(t, archiveMigration, 3_500, 800, 1_000, 106_500)
	})
}

func testMigrationScale(t *testing.T, firstPending string, rows, closedTasks, closedSessions, toolExecutions int) {
	const activityRows = 1000
	const budget = 30 * time.Second

	sock, port, bin := ensureTestPostgres(t)
	name := fmt.Sprintf("fleet_go_test_%d_%d", os.Getpid(), testDBSeq.Add(1))
	t.Cleanup(func() { dropTestDB(sock, port, name) })
	if err := provisionTestDB(bin, sock, port, name); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	url := testPGURL("fleet", name, sock, port)
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	start := timestampedMigrationStart(t, ms)
	if firstPending != "" {
		for start < len(ms) && ms[start].id != firstPending {
			start++
		}
		if start == len(ms) {
			t.Fatalf("migration %s is missing", firstPending)
		}
	}
	if err := applyMigrations(ctx, url, ms[:start]); err != nil {
		t.Fatal(err)
	}

	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('fleet.project_ids', '*', true)`); err != nil {
			return err
		}
		// Skip change-feed and projection triggers while loading rows, as in a data restore.
		// Check foreign keys immediately so the same transaction can restore the user triggers.
		if _, err := tx.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE;
			ALTER TABLE task DISABLE TRIGGER USER;
			ALTER TABLE session DISABLE TRIGGER USER;
			ALTER TABLE execution DISABLE TRIGGER USER;
			ALTER TABLE event DISABLE TRIGGER USER;
			ALTER TABLE activity DISABLE TRIGGER USER;`); err != nil {
			return err
		}
		for _, seed := range []struct {
			rows int
			sql  string
		}{
			{rows, fmt.Sprintf(`INSERT INTO task(id, project_id, title, state)
			 SELECT 'task-' || n, 'migration-scale', 'Scale task',
			        CASE WHEN n <= %d THEN 'completed' ELSE 'queued' END::task_state
			 FROM generate_series(1, $1) n`, closedTasks)},
			{rows, fmt.Sprintf(`INSERT INTO session(id, project_id, task_id)
			 SELECT 'session-' || n, 'migration-scale',
			        'task-' || CASE WHEN n <= %d THEN 1 + mod(n - 1, %d) ELSE n END
			 FROM generate_series(1, $1) n ORDER BY n`, closedSessions, max(1, closedTasks))},
			{rows, `INSERT INTO execution(id, kind, state, project_id, session_id, task_id, started_at, ended_at)
			 SELECT 'execution-' || n, 'agent_run', 'succeeded', 'migration-scale', 'session-' || n,
			        CASE WHEN n % 100 <> 0 THEN s.task_id END, now(), now()
			 FROM generate_series(1, $1) n JOIN session s ON s.id = 'session-' || n`},
			{toolExecutions, fmt.Sprintf(`INSERT INTO execution(id, kind, state, project_id, session_id, parent_execution_id, started_at, ended_at)
			 SELECT 'call:scale-' || n, 'tool_run', 'succeeded', 'migration-scale',
			        'session-' || (1 + mod(n - 1, %d)), 'execution-' || (1 + mod(n - 1, %d)), now(), now()
			 FROM generate_series(1, $1) n`, rows, rows)},
			{rows, `INSERT INTO event(id, execution_id, session_id, project_id, event_seq, type)
			 SELECT 'event-' || n, 'execution-' || n, 'session-' || n, 'migration-scale', 1, 'item.completed'
			 FROM generate_series(1, $1) n`},
			{activityRows, `INSERT INTO activity(at, kind, verb, outcome, section, subject, project_id, session_id, task_id, group_key)
			 SELECT now(), 'run', 'finished', 'ok', 'work', 'execution:execution-' || n, 'migration-scale', 'session-' || n,
			        CASE WHEN n % 100 <> 0 THEN 'task-' || n END,
			        CASE WHEN n % 100 <> 0 THEN 'task:task-' || n ELSE 'session:session-' || n END
			 FROM generate_series(1, $1) n`},
		} {
			tag, err := tx.Exec(ctx, seed.sql, seed.rows)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != int64(seed.rows) {
				return fmt.Errorf("scale seed: %s affected %d rows, want %d", seed.sql, tag.RowsAffected(), seed.rows)
			}
		}
		_, err := tx.Exec(ctx, `ALTER TABLE task ENABLE TRIGGER USER;
			ALTER TABLE session ENABLE TRIGGER USER;
			ALTER TABLE execution ENABLE TRIGGER USER;
			ALTER TABLE event ENABLE TRIGGER USER;
			ALTER TABLE activity ENABLE TRIGGER USER;`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `ANALYZE task, session, execution, event, activity`); err != nil {
		t.Fatal(err)
	}

	began := time.Now()
	timed, cancel := context.WithDeadline(ctx, began.Add(budget))
	defer cancel()
	err = migrate(timed, url)
	elapsed := time.Since(began)
	if err != nil || elapsed > budget {
		t.Fatalf("populated upgrade took %s (budget %s): %v", elapsed, budget, err)
	}
	t.Logf("applied %d timestamped migrations and current schema with %d executions, %d sessions (%d on %d closed tasks) and %d activity rows in %s",
		len(ms)-start, rows+toolExecutions, rows, closedSessions, closedTasks, activityRows, elapsed)

	var recorded int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM schema_migration`).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	if recorded != len(ms) {
		t.Fatalf("recorded %d migrations after upgrade, want %d", recorded, len(ms))
	}
	if closedSessions == 0 {
		return
	}

	if _, err := conn.Exec(ctx, "SELECT set_config('fleet.project_ids', '*', false)"); err != nil {
		t.Fatal(err)
	}
	archived := func(want int) {
		t.Helper()
		var got int
		err := conn.QueryRow(ctx, "SELECT count(*) FROM session WHERE project_id='migration-scale' AND archived_at IS NOT NULL").Scan(&got)
		if err != nil || got != want {
			t.Fatalf("archived %d conversations, want %d: %v", got, want, err)
		}
	}
	// This assertion catches a return to the startup backfill even when the
	// old query happens to finish within the statement limit on the test host.
	archived(0)

	appStore, err := openStore(ctx, testPGURL("fleet_app", name, sock, port))
	if err != nil {
		t.Fatal(err)
	}
	defer appStore.Close()
	pageCtx, stopPage := context.WithTimeout(ctx, taskLifecycleAuditPeriod)
	defer stopPage()
	began = time.Now()
	err = auditClosedConversations(pageCtx, &App{store: appStore})
	elapsed = time.Since(began)
	if err != nil || elapsed > taskLifecycleAuditPeriod {
		t.Fatalf("archive page took %s (budget %s): %v", elapsed, taskLifecycleAuditPeriod, err)
	}
	archived(taskWakeCohort)
	t.Logf("archived a %d-conversation page in %s", taskWakeCohort, elapsed)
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

// B5: upgrade the recorded installation preference and keep its expiry journal.
// Moving only the named setting leaves unrelated personal preferences in place.
func TestMigrationInstallationBalancePreference(t *testing.T) {
	e := openTestCoordinator(t, false)
	const migrationID = "20261211T1011Z_installation_balance_preferences"
	const original = "dacb080f-cb93-4c9b-91dd-d939ef2ee97e"
	const change = "5fddd080-1829-4874-a2c3-7ca0761d5c49"
	const until int64 = 1797347400000 // 2026-12-15 15:10 UTC
	body, err := migrationFS.ReadFile("migrations/" + migrationID + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, "INSERT INTO person (email, name, roles) VALUES ('site-agents', 'Test site agent', '{}')")
	lifecycleSQL(t, e, `
		INSERT INTO person_setting (id, email, payload)
		VALUES ('person-setting:site-agents', 'site-agents',
		    jsonb_build_object('order', 'soonest_reset', 'harnessPreferences', jsonb_build_object(
		      'antigravity', jsonb_build_object('value', 'prefer', 'setBy', 'site-agents', 'setAt', 1796806399449,
		        'until', $1::bigint, 'fallback', 'default'),
		      'codex', jsonb_build_object('value', 'avoid', 'setBy', 'site-agents', 'setAt', 1796806399449))));
	`, until)
	lifecycleSQL(t, e, `
		INSERT INTO audit_log (id, target, field, value, actor, holder)
		SELECT $1, 'person:site-agents', 'harnessPreferences.antigravity', payload #> '{harnessPreferences,antigravity}',
		    'site-agents', 'site-agents'
		FROM person_setting WHERE id='person-setting:site-agents';
	`, original)
	lifecycleSQL(t, e, `
		UPDATE person_setting
		SET payload=jsonb_set(payload, '{harnessPreferences,antigravity,setAt}', '1796826718533')
		WHERE id='person-setting:site-agents';
	`)
	lifecycleSQL(t, e, `
		INSERT INTO audit_log (id, target, field, value, actor, holder)
		SELECT $1, 'person:site-agents', 'harnessPreferences.antigravity', payload #> '{harnessPreferences,antigravity}',
		    'site-agents', 'site-agents'
		FROM person_setting WHERE id='person-setting:site-agents';
	`, change)
	lifecycleSQL(t, e, "DELETE FROM schema_migration WHERE id=$1", migrationID)
	conn, err := e.ownerStore.pool.Acquire(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if err := applyMigrationSteps(e.ctx, conn.Conn(), []migration{{id: migrationID, body: string(body)}}); err != nil {
		t.Fatal(err)
	}
	var personalOK, installedOK bool
	err = conn.QueryRow(e.ctx, `
		SELECT p.payload->>'order'='soonest_reset'
		     AND p.payload #>> '{harnessPreferences,codex,value}'='avoid'
		     AND p.payload #> '{harnessPreferences,antigravity}' IS NULL,
		     a.value=i.payload #> '{harnessPreferences,antigravity}'
		     AND (a.value->>'until')::bigint=$2 AND a.value->>'value'='prefer'
		     AND a.actor='site-agents' AND a.target='installation:balance'
		FROM person_setting p, person_setting i, audit_log a
		WHERE p.email='site-agents' AND i.id='person-setting:__installation__' AND i.email IS NULL AND a.id=$1`, change, until).Scan(&personalOK, &installedOK)
	if err != nil || !personalOK || !installedOK {
		t.Fatalf("migrated preference: personal settings preserved=%t, installation journal preserved=%t, err=%v", personalOK, installedOK, err)
	}

	// The background pass finds and restores the migrated preference through
	// the same journal as a later installation write.
	if err := expireBalanceSettings(e.ctx, e.app, until); err != nil {
		t.Fatal(err)
	}
	var restored bool
	err = conn.QueryRow(e.ctx, `SELECT payload #> '{harnessPreferences,antigravity}' IS NULL
		FROM person_setting WHERE id='person-setting:__installation__'`).Scan(&restored)
	if err != nil || !restored {
		t.Fatalf("migrated setting did not expire: restored=%t err=%v", restored, err)
	}
}
