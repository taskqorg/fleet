package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestConnectionsPassIsolatesPoisonedToken(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_GATEWAY_DIR", "")
	lifecycleSQL(t, e, `INSERT INTO run_token (id,execution_id,personal)
		VALUES ('poison-token','same-run',true), ('good-token','same-run',NULL);
		ALTER TABLE run_token ADD CONSTRAINT poison CHECK (id <> 'poison-token' OR revoked_at IS NULL)`)

	requirePassFailure(t, connTickPass(e.ctx, e.app), "connections", "poison-token")
	var bad, good bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT revoked_at IS NOT NULL FROM run_token WHERE id='poison-token'),
		(SELECT revoked_at IS NOT NULL FROM run_token WHERE id='good-token')`).Scan(&bad, &good); err != nil || bad || !good {
		t.Fatalf("revoked tokens: poison=%t good=%t err=%v", bad, good, err)
	}
	requirePassProblem(t, e, "connections", 1)
	lifecycleSQL(t, e, `ALTER TABLE run_token DROP CONSTRAINT poison`)
	if err := connTickPass(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT revoked_at IS NOT NULL FROM run_token
		WHERE id='poison-token'`).Scan(&bad); err != nil || !bad {
		t.Fatalf("retry after sibling revoked: poison revoked=%t err=%v", bad, err)
	}
}

// Requirement: pass.read-tokens revokes expired idle read tokens without waiting on GLOBAL lock contention,
// while preserving readTokenGrace for in-use tokens.
func TestReadTokensEndRevokesWhileGlobalHeld(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_GATEWAY_DIR", "")

	expiredExec := "github-read:expired-fixture"
	graceExec := "github-read:grace-fixture"
	expiredKey := "github fleet coordinator-expired-fixture"
	lifecycleSQL(t, e, `INSERT INTO run_token (id,execution_id,step)
		VALUES ('tok-expired',$1,true), ('tok-grace',$2,true)`, expiredExec, graceExec)

	holderCtx, cancelHolder := context.WithCancel(e.ctx)
	held := make(chan struct{})
	release := make(chan struct{})
	holderErr := make(chan error, 1)
	go func() {
		holderErr <- e.ownerStore.Write(holderCtx, nil, []string{GLOBAL}, func(*Request) error {
			close(held)
			<-release
			return nil
		})
	}()
	acquired := false
	holderDone := false
	t.Cleanup(func() {
		if !acquired {
			cancelHolder()
		}
		close(release)
		if !holderDone {
			if err := <-holderErr; err != nil && (acquired || !errors.Is(err, context.Canceled)) {
				t.Errorf("GLOBAL holder exited with error: %v", err)
			}
		}
		cancelHolder()
	})
	select {
	case <-held:
		acquired = true
	case err := <-holderErr:
		holderDone = true
		t.Fatalf("GLOBAL holder failed before acquiring lock: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting to acquire GLOBAL lock")
	}

	now := time.Now()
	readTokMu.Lock()
	readTokEnds[expiredExec] = &readToken{token: "t-exp", exec: expiredExec, until: now.Add(-time.Second), users: 0}
	readToks[expiredKey] = readTokEnds[expiredExec]
	readTokEnds[graceExec] = &readToken{token: "t-grace", exec: graceExec, until: now.Add(-time.Second), users: 1}
	readTokMu.Unlock()
	t.Cleanup(func() {
		readTokMu.Lock()
		delete(readTokEnds, expiredExec)
		delete(readTokEnds, graceExec)
		delete(readToks, expiredKey)
		readTokMu.Unlock()
	})

	ctx, cancel := context.WithTimeout(e.ctx, time.Second)
	defer cancel()
	if err := readTokensEnd(ctx, e.app); err != nil {
		t.Fatalf("readTokensEnd while GLOBAL held: %v", err)
	}

	var expiredRevoked, graceRevoked bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT revoked_at IS NOT NULL FROM run_token WHERE id='tok-expired'),
		(SELECT revoked_at IS NOT NULL FROM run_token WHERE id='tok-grace')`).Scan(&expiredRevoked, &graceRevoked); err != nil {
		t.Fatal(err)
	}
	if !expiredRevoked || graceRevoked {
		t.Fatalf("revoked state: expired=%t (want true) grace=%t (want false)", expiredRevoked, graceRevoked)
	}
	readTokMu.Lock()
	_, expStill := readTokEnds[expiredExec]
	_, expCached := readToks[expiredKey]
	_, graceStill := readTokEnds[graceExec]
	readTokMu.Unlock()
	if expStill || expCached || !graceStill {
		t.Fatalf("in-memory state: expStill=%t expCached=%t graceStill=%t", expStill, expCached, graceStill)
	}
}

func TestUsageReconcileIsolatesPoisonedKey(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO api_connection (id,name,provider,payload) VALUES ('connection:fixture','fixture','tavily','{}');
		INSERT INTO connection_key (id,connection_id,payload) VALUES
			('key:poison','fixture','{"reconcile":{"at":0}}'), ('key:good','fixture','{"reconcile":{"at":0}}')`)
	lifecycleSQL(t, e, `ALTER TABLE connection_key ADD CONSTRAINT poison CHECK
			(id <> 'key:poison' OR payload->'reconcile'->>'at' = '0')`)
	var observation atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch observation.Load() {
		case 1:
			fmt.Fprint(w, `{"at":2,"keys":[{"key":"poison","usage":null,"unknown":"fixture provider unavailable"},{"key":"good","usage":4}]}`)
		case 2:
			fmt.Fprint(w, `{"at":3,"keys":[{"key":"good","usage":5}]}`)
		default:
			fmt.Fprint(w, `{"at":1,"keys":[{"key":"poison","usage":2},{"key":"good","usage":3}]}`)
		}
	}))
	t.Cleanup(gateway.Close)
	t.Setenv("FLEET_GATEWAY_URL", gateway.URL)

	requirePassFailure(t, connReconcile(e.ctx, e.app), "reconcile", "poison")
	var bad, good string
	read := func() {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT payload->'reconcile'->>'at' FROM connection_key WHERE id='key:poison'),
			(SELECT payload->'reconcile'->>'at' FROM connection_key WHERE id='key:good')`).Scan(&bad, &good); err != nil {
			t.Fatal(err)
		}
	}
	read()
	if bad != "0" || good != "1" {
		t.Fatalf("usage observations: poison=%q good=%q", bad, good)
	}
	requirePassProblem(t, e, "reconcile", 1)

	requirePassFailure(t, connReconcileMarkUnknown(e.ctx, e.app, "fixture unavailable"), "reconcile", "key:poison")
	read()
	if bad != "0" || good == "1" {
		t.Fatalf("unknown observations: poison=%q good=%q", bad, good)
	}
	requirePassProblem(t, e, "reconcile", 2)

	lifecycleSQL(t, e, `ALTER TABLE connection_key DROP CONSTRAINT poison`)
	if err := connReconcileMarkUnknown(e.ctx, e.app, "fixture unavailable"); err == nil || !strings.Contains(err.Error(), "fixture unavailable") {
		t.Fatalf("expected the gateway observation to stay unavailable: %v", err)
	}
	requirePassProblem(t, e, "reconcile", 2)
	observation.Store(1)
	if err := connReconcile(e.ctx, e.app); err == nil || !strings.Contains(err.Error(), "usage unavailable") {
		t.Fatalf("expected the partial gateway report to stay unavailable: %v", err)
	}
	read()
	if bad != "2" || good != "2" {
		t.Fatalf("partial observations: poison=%q good=%q", bad, good)
	}
	requirePassProblem(t, e, "reconcile", 2)
	observation.Store(2)
	if err := connReconcile(e.ctx, e.app); err == nil || !strings.Contains(err.Error(), "usage report omitted key:poison") {
		t.Fatalf("expected an unavailable observation for the omitted key: %v", err)
	}
	read()
	if bad != "2" || good != "3" {
		t.Fatalf("measurements after omission: poison=%q good=%q", bad, good)
	}
	requirePassProblem(t, e, "reconcile", 2)
	observation.Store(0)
	if err := connReconcile(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	var open bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM problem WHERE cause='problem:pass:reconcile'
		AND state='open')`).Scan(&open); err != nil || open {
		t.Fatalf("Problem open after successful observations: %t, err=%v", open, err)
	}
}

func TestStrandedStartPassIsolatesPoisonedCommand(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,host_id) VALUES
		('a-poison','agent_run','failed','fixture-host'), ('z-good','agent_run','failed','fixture-host');
		INSERT INTO command (id,kind,status,execution_id,host_id)
		SELECT id||'-start','start','started',id,'fixture-host' FROM execution;
		INSERT INTO event (id,execution_id,event_seq,type,payload)
		SELECT 'event:'||id||':'||id||'-start-1',id,1,'process.closed','{}' FROM execution;
		ALTER TABLE audit_log ADD CONSTRAINT poison CHECK (target <> 'command:a-poison-start')`)

	requirePassFailure(t, reconcileStrandedStartReceipts(e.ctx, e.app), "stranded-start-receipts", "a-poison-start")
	var bad, good string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT status FROM command WHERE id='a-poison-start'),
		(SELECT status FROM command WHERE id='z-good-start')`).Scan(&bad, &good); err != nil || bad != "started" || good != "unknown" {
		t.Fatalf("start receipts: poison=%s good=%s err=%v", bad, good, err)
	}
	requirePassProblem(t, e, "stranded-start-receipts", 1)
}

func TestLostPassIsolatesPoisonedExecution(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,updated_at) VALUES
		('poison','pipeline_step','preparing','unconfirmed',now()-interval '2 hours'),
		('good','pipeline_step','preparing','unconfirmed',now()-interval '2 hours');
		INSERT INTO execution (id,kind,state,observation,data) VALUES
		('legacy','host_job','preparing','unconfirmed','{"updatedAt":"invalid"}');
		ALTER TABLE audit_log ADD CONSTRAINT poison CHECK (target <> 'execution:poison')`)

	requirePassFailure(t, reconcileLostExecutions(e.ctx, e.app), "lost", "poison")
	var bad, good, legacy string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT state FROM execution WHERE id='poison'),
		(SELECT state FROM execution WHERE id='good'),
		(SELECT state FROM execution WHERE id='legacy')`).Scan(&bad, &good, &legacy); err != nil || bad != "preparing" || good != "failed" || legacy != "preparing" {
		t.Fatalf("execution states: poison=%s good=%s legacy=%s err=%v", bad, good, legacy, err)
	}
	requirePassProblem(t, e, "lost", 1)
}

func TestStalledShutdownIsolatesPoisonedExecution(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO host_observation (id,last_seen_at,payload) VALUES
		('windows',now(),'{"activeExecutions":["poison","good"]}');
		INSERT INTO execution (id,kind,state,observation,harness,host_id,last_seen_at)
		SELECT id,'agent_run','running','confirmed','codex','windows',now()-interval '2 hours'
		FROM (VALUES ('poison'), ('good')) runs(id);
		INSERT INTO command (id,execution_id,host_id,kind,status)
		SELECT id||'-start',id,'windows','start','started' FROM execution;
		INSERT INTO event (id,execution_id,delta,type,event_seq,updated_at,payload)
		SELECT id||'-reject',id,false,'outbox.failed',1,now()-interval '2 hours','{"data":{"route":"/api/hosts/events"}}'
		FROM execution;
		INSERT INTO event (id,execution_id,delta,type,event_seq,updated_at,payload)
		SELECT id||'-turn',id,false,'turn.completed',2,now()-interval '2 hours','{"data":{"fleetNormalized":{"lifecycle":"turn.completed"}}}'
		FROM execution;
		ALTER TABLE audit_log ADD CONSTRAINT poison CHECK (target <> 'execution:poison')`)

	requirePassFailure(t, requestStalledTurnShutdowns(e.ctx, e.app), "stalled-turn-shutdowns", "poison")
	var bad, good int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		count(*) FILTER (WHERE execution_id='poison'),
		count(*) FILTER (WHERE execution_id='good') FROM command WHERE kind='stop'`).Scan(&bad, &good); err != nil || bad != 0 || good != 1 {
		t.Fatalf("stop commands: poison=%d good=%d err=%v", bad, good, err)
	}
	requirePassProblem(t, e, "stalled-turn-shutdowns", 1)
}

func TestClosedConversationAuditAdvancesAndArchivesSettledWork(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO task (id,title,state) VALUES
		('closed','Closed task','completed'), ('open','Open task','in_progress')`)
	lifecycleSQL(t, e, `INSERT INTO session (id,task_id)
		SELECT 'closed-'||n,'closed' FROM generate_series(1,$1::int) n ORDER BY n`, taskWakeCohort)
	lifecycleSQL(t, e, `INSERT INTO session (id,task_id) VALUES
		('later','closed'), ('busy','closed'), ('open','open'), ('chat',NULL);
		INSERT INTO question (id,kind,session_id,asked_by,text) VALUES
		('hold','agent_question','busy','fleet','Invented question');
		ALTER TABLE audit_log ADD CONSTRAINT poison CHECK (target <> 'session:closed-1')`)

	pass := func() error { return auditClosedConversations(e.ctx, e.app) }
	archived := func(id string, want bool) {
		t.Helper()
		var got bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT archived_at IS NOT NULL FROM session WHERE id=$1", id).Scan(&got); err != nil || got != want {
			t.Fatalf("%s archived=%v want %v, err=%v", id, got, want, err)
		}
	}
	requirePassFailure(t, pass(), "closed-task-conversations", "closed-1")
	archived("closed-1", false)
	archived("closed-2", true)
	archived("later", false)
	if err := pass(); err != nil {
		t.Fatal(err)
	}
	archived("later", true)
	for _, id := range []string{"busy", "open", "chat"} {
		archived(id, false)
	}

	lifecycleSQL(t, e, `ALTER TABLE audit_log DROP CONSTRAINT poison;
		UPDATE question SET state='withdrawn' WHERE id='hold'`)
	if err := pass(); err != nil {
		t.Fatal(err)
	}
	archived("closed-1", true)
	archived("busy", true)
}

func TestStaleDecisionAuditAdvancesPastPoisonedBatch(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO task (id,title,state) VALUES ('cancelled','Cancelled task','cancelled')`)
	lifecycleSQL(t, e, `INSERT INTO question (id,kind,task_id,asked_by,text,data)
		SELECT 'poison-'||n,'agent_question','cancelled','fleet','Launch?','{"taskLaunch":true}'
		FROM generate_series(1,$1::int) n ORDER BY n`, taskWakeCohort)
	lifecycleSQL(t, e, `INSERT INTO question (id,kind,task_id,asked_by,text,data) VALUES
		('good','agent_question','cancelled','fleet','Launch?','{"taskLaunch":true}');
		ALTER TABLE audit_log ADD CONSTRAINT poison CHECK (target NOT LIKE 'question:poison-%');
		ALTER TABLE problem ADD CONSTRAINT retry_observation CHECK (cause <> 'problem:pass:stale-lifecycle-decisions')`)

	pass := func() error { return auditTaskLifecycle(e.ctx, e.app) }
	err := pass()
	requirePassFailure(t, err, "stale-lifecycle-decisions", "poison-1")
	if !strings.Contains(err.Error(), "retry_observation") {
		t.Fatalf("expected the Problem write to fail: %v", err)
	}
	lifecycleSQL(t, e, `ALTER TABLE problem DROP CONSTRAINT retry_observation`)
	cursor := &e.app.staleDecisionCursor
	after, through := cursor.after, cursor.through
	scanErr := errors.New("fixture scan failure")
	err = runPassItems[string](e.ctx, e.app, "stale-lifecycle-decisions", cursor, taskWakeCohort, nil,
		func(*Request, *passCursor) ([]string, error) { return nil, scanErr }, nil, nil)
	if !errors.Is(err, scanErr) || cursor.after != after || cursor.through != through {
		t.Fatalf("scan failure moved the cursor: after=%d through=%d err=%v", cursor.after, cursor.through, err)
	}
	requirePassProblem(t, e, "stale-lifecycle-decisions", 1)
	// Arrivals could fill every page. Let the active sweep finish against its original upper key.
	lifecycleSQL(t, e, `INSERT INTO question (id,kind,task_id,asked_by,text,data)
		SELECT 'late-'||n,'agent_question','cancelled','fleet','Launch?','{"taskLaunch":true}'
		FROM generate_series(1,$1::int) n ORDER BY n`, taskWakeCohort)
	if err := pass(); err != nil {
		t.Fatal(err)
	}
	var bad, late int
	var good string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT count(*) FROM question WHERE id LIKE 'poison-%' AND state='open'),
		(SELECT state FROM question WHERE id='good'),
		(SELECT count(*) FROM question WHERE id LIKE 'late-%' AND state='open')`).Scan(&bad, &good, &late); err != nil ||
		bad != taskWakeCohort || good != "withdrawn" || late != taskWakeCohort {
		t.Fatalf("decisions after two batches: poisoned open=%d good=%s late open=%d err=%v", bad, good, late, err)
	}
	requirePassProblem(t, e, "stale-lifecycle-decisions", 1)
	var failures int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT jsonb_array_length(data->'failures') FROM problem
		WHERE cause='problem:pass:stale-lifecycle-decisions' AND state='open'`).Scan(&failures); err != nil || failures != taskWakeCohort {
		t.Fatalf("retained failed items=%d, want %d, err=%v", failures, taskWakeCohort, err)
	}
	requirePassFailure(t, pass(), "stale-lifecycle-decisions", "poison-1")
	requirePassProblem(t, e, "stale-lifecycle-decisions", 2)

	lifecycleSQL(t, e, `ALTER TABLE audit_log DROP CONSTRAINT poison`)
	for range 4 {
		if err := pass(); err != nil {
			t.Fatal(err)
		}
	}
	var open int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem
		WHERE cause='problem:pass:stale-lifecycle-decisions' AND state='open'`).Scan(&open); err != nil || open != 0 {
		t.Fatalf("open pass Problems after a clean sweep: %d, err=%v", open, err)
	}
}

func requirePassFailure(t *testing.T, err error, pass, id string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), pass+" item "+id+":") || !strings.Contains(err.Error(), "poison") {
		t.Fatalf("pass %s item %s failure: %v", pass, id, err)
	}
}

func requirePassProblem(t *testing.T, e *testCoordEnv, name string, occurrences int) {
	t.Helper()
	var open, count int
	var detail string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*),coalesce(max(count),0),coalesce(max(text),'')
		FROM problem WHERE cause=$1 AND state='open'`, "problem:pass:"+name).Scan(&open, &count, &detail); err != nil ||
		open != 1 || count != occurrences || !strings.Contains(detail, "poison") {
		t.Fatalf("pass Problem %s: open=%d count=%d detail=%q err=%v", name, open, count, detail, err)
	}
}
