package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// T-FLT-141: rejection of a start acknowledgement or a control receipt is
// insufficient evidence to abandon a running worker.
func TestReconcileRejectedWorkReceipt(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO session (id) VALUES ('terminal-session')`)
	exec(`INSERT INTO execution (id,kind,state,observation,host_id,session_id,data)
	 VALUES ('legacy','agent_run','running','confirmed','windows',NULL,'{}'),
	        ('started','agent_run','running','confirmed','windows',NULL,'{}'),
	        ('control','agent_run','running','confirmed','windows',NULL,'{}'),
	        ('teardown-rejected','agent_run','running','confirmed','windows',NULL,'{}'),
	        ('teardown-busy','agent_run','running','confirmed','windows',NULL,'{}'),
	        ('teardown-removed','agent_run','running','confirmed','windows','terminal-session','{}'),
	        ('terminal','agent_run','running','confirmed','windows','terminal-session','{}')`)
	exec(`INSERT INTO command (id,execution_id,host_id,kind,status)
	 VALUES ('started-cmd','started','windows','start','started'),
	        ('control-cmd','control','windows','steer','accepted'),
	        ('teardown-cmd','teardown-rejected','windows','teardown','accepted'),
	        ('terminal-cmd','terminal','windows','start','started')`)
	exec(`INSERT INTO event (id,execution_id,delta,type,event_seq,payload)
	 VALUES ('legacy-rejected','legacy',false,'outbox.failed',1,'{"data":{"route":"/api/hosts/receipts"}}'),
	        ('start-rejected','started',false,'outbox.failed',1,'{"data":{"route":"/api/hosts/receipts","commandId":"started-cmd","receiptStatus":"started"}}'),
	        ('steer-rejected','control',false,'outbox.failed',1,'{"data":{"route":"/api/hosts/receipts","commandId":"control-cmd","receiptStatus":"completed"}}'),
	        ('cleanup-rejected','teardown-rejected',false,'outbox.failed',1,'{"data":{"route":"/api/hosts/receipts","commandId":"teardown-cmd","receiptStatus":"failed"}}'),
	        ('work-rejected','terminal',false,'outbox.failed',1,'{"data":{"route":"/api/hosts/receipts","commandId":"terminal-cmd","receiptStatus":"failed"}}')`)
	exec(`INSERT INTO event (id,execution_id,delta,type,event_seq,updated_at,payload)
	 VALUES ('cleanup-busy','teardown-busy',false,'teardown',1,now()-interval '2 hours','{"data":{"removed":false,"reason":"busy-launch-and-command"}}'),
	        ('cleanup-removed','teardown-removed',false,'teardown',1,now()-interval '2 hours','{"data":{"removed":true}}')`)
	var rep struct {
		Reconciled []string `json:"reconciled"`
	}
	e.opInto(t, "executions_reconcile", map[string]any{}, e.ownerHeaders(), &rep)
	if !slices.Equal(rep.Reconciled, []string{"teardown-removed", "terminal"}) {
		t.Fatalf("reconciled %v, want only workspace removal and the rejected terminal work receipt", rep.Reconciled)
	}
}

func TestStalledTurnShutdownRequestsHostCleanupOnce(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * time.Hour)
	exec(`INSERT INTO host_observation (id,last_seen_at,payload) VALUES
	 ('windows',now(),'{"activeExecutions":["stalled","still-working","closed","recent","close-queued"],"outbox":{"depth":1,"executions":[{"executionId":"close-queued","terminalQueued":true}]}}')`)
	for _, id := range []string{"stalled", "still-working", "closed", "recent", "close-queued"} {
		exec(`INSERT INTO execution (id,kind,state,observation,harness,host_id,last_seen_at,data)
		 VALUES ($1,'agent_run','running','confirmed','codex','windows',$2,'{}')`, id, old)
		exec(`INSERT INTO command (id,execution_id,host_id,kind,status,payload)
		 VALUES ($1||'-start',$1,'windows','start','started','{}')`, id)
		exec(`INSERT INTO event (id,execution_id,delta,type,event_seq,updated_at,payload)
		 VALUES ($1||'-reject',$1,false,'outbox.failed',1,$2,'{"data":{"route":"/api/hosts/events"}}')`, id, old)
	}
	for _, id := range []string{"stalled", "closed", "recent", "close-queued"} {
		at := old
		if id == "recent" {
			at = time.Now()
		}
		exec(`INSERT INTO event (id,execution_id,delta,type,event_seq,updated_at,payload)
		 VALUES ($1||'-turned',$1,false,'turn.completed',2,$2,'{"data":{"fleetNormalized":{"lifecycle":"turn.completed"}}}')`, id, at)
	}
	exec(`INSERT INTO event (id,execution_id,delta,type,event_seq,payload)
	 VALUES ('closed-exit','closed',false,'process.closed',3,'{}')`)

	for range 2 {
		if err := requestStalledTurnShutdowns(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := e.ownerStore.pool.Query(e.ctx, `SELECT c.execution_id,c.status::text,e.state::text
	 FROM command c JOIN execution e ON e.id=c.execution_id WHERE c.kind='stop'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var stops [][3]string
	for rows.Next() {
		var row [3]string
		if err := rows.Scan(&row[0], &row[1], &row[2]); err != nil {
			t.Fatal(err)
		}
		stops = append(stops, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stops, [][3]string{{"stalled", "pending", "running"}}) {
		t.Fatalf("stops = %v, want one pending stop while the stalled execution awaits host proof", stops)
	}
}

// Requirement: executions_reconcile reconciles a preparing/open pipeline_step whose parent pipeline_run already reached
// a terminal state, leaving no dangling step in preparing (2026-11-10 pipeline_step cleanup).
func TestReconcileTerminalParentPipelineStep(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	old := time.Now().UTC().Add(-2 * time.Hour)
	exec(`INSERT INTO execution (id, kind, state, observation, started_at, ended_at, updated_at, problem, data, config_ref)
	 VALUES ('rec-run', 'pipeline_run', 'failed', 'confirmed', $1, $1, $1, 'step:cancelled', '{}', '{}')`, old)
	exec(`INSERT INTO execution (id, kind, state, observation, parent_execution_id, updated_at, data, config_ref)
	 VALUES ('rec-run:step:3', 'pipeline_step', 'preparing', 'confirmed', 'rec-run', $1, '{"id":"check","index":3,"kind":"script","state":"pending"}', '{}')`, old)

	var rep struct {
		Reconciled []string `json:"reconciled"`
	}
	e.opInto(t, "executions_reconcile", map[string]any{}, e.ownerHeaders(), &rep)
	if len(rep.Reconciled) != 1 || rep.Reconciled[0] != "rec-run:step:3" {
		t.Fatalf("reconciled: %+v, want [rec-run:step:3]", rep.Reconciled)
	}

	var state, problem string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce(problem, '') FROM execution WHERE id = 'rec-run:step:3'`).Scan(&state, &problem); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || problem != "unknown:abandoned" {
		t.Fatalf("step state=%q problem=%q, want failed / unknown:abandoned", state, problem)
	}
}

// A close event is evidence of process exit. A recent poll can still prove the host holds the receipt.
func TestReconcileClosedRunFromHostEvidence(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	e.registerHost(t, host)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,host_id,last_seen_at)
		VALUES ('closed-run','agent_run','running','confirmed','windows',now()-interval '2 hours');
		INSERT INTO event (id,execution_id,delta,type,event_seq,updated_at,payload) VALUES
		 ('turn-ended','closed-run',false,'turn.completed',1,now()-interval '2 hours','{}'),
		 ('closed','closed-run',false,'process.closed',2,now()-interval '2 hours','{"data":{"exitCode":0}}');
		INSERT INTO host_observation (id,last_seen_at,payload) VALUES ('windows',now(),
		  '{"activeExecutions":[],"outbox":{"depth":4,"oldest":{"route":"/api/hosts/project-operations","ageMs":485000,"attempts":7},"executions":[{"executionId":"closed-run","terminalQueued":true,"depth":2,"oldestAgeMs":430000}]}}')
		ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at,payload=excluded.payload`)

	reconcile := func(preview bool) contract.ExecutionsReconcileReply {
		t.Helper()
		var result contract.ExecutionsReconcileReply
		e.opInto(t, "executions_reconcile", contract.ExecutionsReconcileRequest{Ids: []string{"closed-run"}, Preview: &preview}, e.ownerHeaders(), &result)
		return result
	}
	if r := reconcile(false); len(r.Candidates) != 0 || len(r.Reconciled) != 0 {
		t.Fatalf("live host with queued terminal receipt: %+v", r)
	}
	lifecycleSQL(t, e, `UPDATE host_observation SET last_seen_at=now()-interval '3 hours',
		payload=jsonb_set(payload,'{outbox,executions}','[]') WHERE id='windows'`)
	e.app.hostPollListener = &hostPollListener{}
	if r := reconcile(false); len(r.Candidates) != 0 || len(r.Reconciled) != 0 {
		t.Fatalf("offline reconciliation ran before HTTP acceptance: %+v", r)
	}
	accepted := time.Now()
	e.app.hostPollListener.acceptingSince.Store(&accepted)
	if r := reconcile(false); len(r.Candidates) != 0 || len(r.Reconciled) != 0 {
		t.Fatalf("startup must give the host a full polling interval: %+v", r)
	}
	pollWindowElapsed := time.Now().Add(-time.Minute)
	e.app.hostPollListener.acceptingSince.Store(&pollWindowElapsed)
	e.app.enterHostPoll(host)
	if r := reconcile(true); len(r.Candidates) != 0 {
		t.Fatalf("current poll supersedes stale persisted heartbeat: %+v", r)
	}
	e.app.exitHostPoll(host)
	// Advance the in-memory observation without waiting a real offline interval.
	e.app.pollMu.Lock()
	e.app.heartbeats[host].lastSeenAt -= 90000
	e.app.pollMu.Unlock()
	lifecycleSQL(t, e, `UPDATE host_observation SET
		payload=jsonb_set(payload,'{outbox,executions}',
		  '[{"executionId":"closed-run","terminalQueued":false,"depth":2,"oldestAgeMs":430000}]') WHERE id='windows'`)
	if r := reconcile(false); len(r.Candidates) != 0 || len(r.Reconciled) != 0 {
		t.Fatalf("stale poll still reports undelivered work for the run: %+v", r)
	}
	lifecycleSQL(t, e, `UPDATE host_observation SET
		payload=jsonb_set(payload,'{outbox,executions}','[]') WHERE id='windows'`)
	if r := reconcile(false); !slices.Equal(r.Reconciled, []string{"closed-run"}) ||
		len(r.Candidates) != 1 || r.Candidates[0].Cause != "process_closed_no_receipt" {
		t.Fatalf("offline host verdict: %+v", r)
	}
	var problem, detail string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT problem,data->>'error' FROM execution WHERE id='closed-run'`).Scan(&problem, &detail); err != nil {
		t.Fatal(err)
	}
	for _, evidence := range []string{"process_closed_host_offline", "exit code 0", "turn completed true", "host offline", "last poll age", "outbox depth 4", "oldest age 485000", "execution outbox depth 0", "oldest age unknown"} {
		if !strings.Contains(detail, evidence) {
			t.Fatalf("missing %q in %s", evidence, detail)
		}
	}
	if f := executionFailure(problem, detail); f == nil || f.Cause != "process_closed_no_receipt" {
		t.Fatalf("visible failure: %+v", f)
	}
}

func TestReconcileClosedRunRequiresCompleteMissingReport(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.registerHost(t, "windows")
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,host_id,last_seen_at)
		VALUES ('old-close','agent_run','running','confirmed','windows',now()-interval '2 hours');
		INSERT INTO event (id,execution_id,delta,type,event_seq,updated_at,payload)
		VALUES ('old-closed','old-close',false,'process.closed',1,now()-interval '1 hour','{"data":{"exitCode":1}}');
		INSERT INTO host_observation (id,last_seen_at,payload) VALUES ('windows',now(),'{"activeExecutions":[]}')
		ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at,payload=excluded.payload`)
	preview := func() []contract.ExecutionsReconcileItem {
		t.Helper()
		var result contract.ExecutionsReconcileReply
		e.opInto(t, "executions_reconcile", contract.ExecutionsReconcileRequest{Ids: []string{"old-close"}, Preview: ptr(true)}, e.ownerHeaders(), &result)
		return result.Candidates
	}
	if got := preview(); len(got) != 0 {
		t.Fatalf("legacy poll lacks outbox evidence: %+v", got)
	}
	lifecycleSQL(t, e, `UPDATE host_observation SET payload=payload||'{"outbox":{"depth":0,"executions":[]}}' WHERE id='windows'`)
	if got := preview(); len(got) != 1 || got[0].Cause != "process_closed_host_missing" {
		t.Fatalf("explicit missing report: %+v", got)
	}
}

func TestReconcileStartupPreservesQueuedCompletedTurn(t *testing.T) {
	e := openTestCoordinator(t, false)
	token := e.registerHost(t, "windows")
	lifecycleSQL(t, e, `INSERT INTO session (id) VALUES ('receipt-session');
		INSERT INTO execution (id,kind,state,observation,host_id,session_id)
		VALUES ('close-in-outbox','agent_run','running','confirmed','windows','receipt-session');
		INSERT INTO command (id,execution_id,host_id,session_id,kind,status)
		VALUES ('start-command','close-in-outbox','windows','receipt-session','start','started');
		INSERT INTO event (id,execution_id,delta,type,event_seq,updated_at,payload) VALUES
		 ('earlier-close','close-in-outbox',false,'process.closed',1,now()-interval '2 minutes',
		  '{"data":{"exitCode":0,"turnCompleted":true,"stdoutClosed":true,"cleanupUnknown":false}}')`)
	headers := map[string]string{"Authorization": "Bearer " + token}
	report := contract.PollRequest{HostId: "windows", Platform: contract.PlatformWin32, ActiveExecutions: []string{}}
	poll := func(outbox *contract.OutboxSnapshot) {
		t.Helper()
		report.Outbox = outbox
		if code, body := e.callJSON(t, "POST", "/api/hosts/poll?wait=1ms", report, headers); code != 200 {
			t.Fatalf("host poll: HTTP %d %v", code, body)
		}
	}
	poll(&contract.OutboxSnapshot{Executions: []contract.OutboxExecution{}})
	var firstPoll time.Time
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT last_seen_at FROM host_observation WHERE id='windows'`).Scan(&firstPoll); err != nil {
		t.Fatal(err)
	}
	// Fix the second poll's observation time at the first poll's millisecond.
	// Only the outbox changed. The second write must win under the host lock.
	report.Outbox = &contract.OutboxSnapshot{Depth: 1, Executions: []contract.OutboxExecution{{
		ExecutionId: "close-in-outbox", TerminalQueued: true, Depth: 1,
		Close: &contract.ProcessCloseObservation{ExitCode: ptr(int64(0)), TurnCompleted: ptr(true)},
	}}}
	q := &Request{
		app: e.app, r: httptest.NewRequest("POST", "/api/hosts/poll?wait=1ms", nil).WithContext(e.ctx),
		host: &authHost{HostID: "windows", Holder: testOwnerEmail}, body: jsonBytes(report),
	}
	pollThroughCommit(t, e, q, &report, firstPoll.UnixMilli())
	poll(nil)
	poll(nil)
	lifecycleSQL(t, e, `UPDATE host_observation SET last_seen_at=now()-interval '90 seconds' WHERE id='windows'`)
	e.app.clearHostCache("windows")
	// Run the startup pass with only the persisted poll snapshot and no live poll.
	if err := reconcileLostExecutions(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM execution WHERE id='close-in-outbox'`).Scan(&state); err != nil || state != "running" {
		t.Fatalf("before receipt: state=%q, err=%v", state, err)
	}
	receipt := contract.Receipt{
		HostId: "windows", CommandId: "start-command", ExecutionId: "close-in-outbox",
		Status: contract.ReceiptStatusCompleted, Artifacts: []string{},
		ProcessClosed: &contract.HostEvent{
			Id: "start-command-2", Seq: 2, Type: "process.closed", Timestamp: nowMs(),
			Data: json.RawMessage(`{"exitCode":0,"turnCompleted":true,"stdoutClosed":true,"cleanupUnknown":false}`),
		},
	}
	if code, body := e.callJSON(t, "POST", "/api/hosts/receipts", receipt, headers); code != 200 {
		t.Fatalf("retried receipt: HTTP %d %v", code, body)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM execution WHERE id='close-in-outbox'`).Scan(&state); err != nil || state != "succeeded" {
		t.Fatalf("after receipt: state=%q, err=%v", state, err)
	}
}

// Pause the queued observation after PostgreSQL commits, before the
// heartbeat cache callback. A competing flush must still be excluded.
func pollThroughCommit(t *testing.T, e *testCoordEnv, q *Request, report *contract.PollRequest, now int64) {
	t.Helper()
	committed, resume := make(chan struct{}), make(chan struct{})
	cfg := e.appStore.pool.Config()
	cfg.ConnConfig.Tracer = pollCommitBarrier{committed: committed, resume: resume}
	traced, err := pgxpool.NewWithConfig(e.ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()
	original := e.appStore.pool
	e.appStore.pool = traced
	defer func() { e.appStore.pool = original }()

	done := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	var pollErr error
	go func() {
		defer close(done)
		_, pollErr = e.app.pollOnce(q, report, now)
	}()
	defer func() {
		release()
		<-done
	}()
	select {
	case <-committed:
	case <-done:
		t.Fatalf("poll exited before its commit: %v", pollErr)
	case <-time.After(5 * time.Second):
		t.Fatal("poll did not commit")
	}
	entry := e.app.hostWakeEntryFor(report.HostId)
	if entry.observationMu.TryLock() {
		entry.observationMu.Unlock()
		t.Fatal("a competing observation could write before the committed snapshot reaches the heartbeat cache")
	}
	release()
	<-done
	if pollErr != nil {
		t.Fatal(pollErr)
	}
}

type pollCommitBarrier struct {
	committed chan struct{}
	resume    <-chan struct{}
}

func (pollCommitBarrier) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (b pollCommitBarrier) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if data.Err != nil || data.CommandTag.String() != "COMMIT" {
		return
	}
	select {
	case <-b.committed:
	default:
		close(b.committed)
		<-b.resume
	}
}

// The lost-run pass itself must hand off custody. A later task wake, duty
// turn or person sending a message cannot satisfy this check.
func TestReconcileHostLostTaskContinuation(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	const duty = "host-loss-duty"
	e.registerHost(t, host)
	lifecycleSQL(t, e, "INSERT INTO bot(id,project_id,director,revision) VALUES($1,'fleet',$2,1)", duty, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
		VALUES($1,1,'Duty','Recovery','pm','','','','UTC',true,'{"problems":{"system":true}}')`, duty)
	const journaledClose = `{"exitCode":1,"receiptJournalEpoch":"origin","receiptJournalPosition":2500,"cleanupUnknown":false}`
	const emptyOutbox = `{"journalEpoch":"origin","journalPosition":3000,"executions":[]}`
	for _, tc := range []struct {
		name, poll, outbox, close, uncertainReason string
		hold                                       bool
	}{
		{name: "host missing", poll: "1 second", outbox: emptyOutbox, close: journaledClose},
		{name: "host offline", poll: "2 hours", outbox: emptyOutbox, close: journaledClose},
		{name: "host offline with older snapshot", poll: "2 hours", outbox: `{"executions":[]}`, close: journaledClose, uncertainReason: "observation does not cover the process close"},
		{name: "delayed pre-close snapshot", poll: "1 second", outbox: `{"journalEpoch":"origin","journalPosition":1000,"executions":[]}`, close: journaledClose, uncertainReason: "observation does not cover the process close"},
		{name: "sample before durable legacy close", poll: "1 second", outbox: `{"journalEpoch":"origin","journalPosition":2200,"executions":[]}`, close: journaledClose, uncertainReason: "observation does not cover the process close"},
		{name: "sample from a new process", poll: "1 second", outbox: `{"journalEpoch":"restart","journalPosition":3000,"executions":[]}`, close: journaledClose, uncertainReason: "observation does not cover the process close"},
		{name: "unknown cleanup", poll: "2 hours", outbox: emptyOutbox, close: strings.Replace(journaledClose, "false", "true", 1), uncertainReason: "owned-process cleanup is unconfirmed"},
		{name: "open task question", poll: "1 second", outbox: `{"journalEpoch":"origin","journalPosition":3000,"executions":[]}`, close: journaledClose},
		{name: "unreconciled reply", poll: "1 second", outbox: `{"journalEpoch":"origin","journalPosition":3000,"executions":[]}`, close: journaledClose, uncertainReason: "An unreconciled receipt prevents retry"},
		{name: "unconfirmed publication", poll: "1 second", outbox: `{"journalEpoch":"origin","journalPosition":3000,"executions":[]}`, close: journaledClose, uncertainReason: "publishing action has no confirmed forge result"},
		{name: "untracked forge grant", poll: "1 second", outbox: `{"journalEpoch":"origin","journalPosition":3000,"executions":[]}`, close: journaledClose, uncertainReason: "could publish outside the Fleet App"},
		{name: "profile excluded from forge grant", poll: "1 second", outbox: `{"journalEpoch":"origin","journalPosition":3000,"executions":[]}`, close: journaledClose},
		{name: "pending outbox work", poll: "2 hours", outbox: `{"executions":[{"executionId":"RUN_ID","depth":2,"terminalQueued":true,"close":{"exitCode":1,"cleanupUnknown":false}}]}`, hold: true},
		{name: "completed turn", poll: "1 second", outbox: `{"executions":[]}`, close: `{"exitCode":0,"turnCompleted":true}`, uncertainReason: "outcome is unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, sid, run := newID(), newID(), newID()
			var question string
			lifecycleTask(t, e, task, sid, run, "running")
			lifecycleSQL(t, e, "UPDATE execution SET host_id=$2 WHERE id=$1", run, host)
			if tc.close != "" {
				lifecycleSQL(t, e, `INSERT INTO event (id,execution_id,delta,type,event_seq,updated_at,payload)
					VALUES ($1||'-close',$1,false,'process.closed',1,now()-interval '1 hour',
						jsonb_build_object('timestamp',2000,'data',$2::jsonb))`, run, tc.close)
			}
			lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload)
				VALUES ($1,now()-$2::interval,jsonb_build_object('activeExecutions','[]'::jsonb,'outbox',$3::jsonb))
				ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at,payload=excluded.payload`,
				host, tc.poll, strings.ReplaceAll(tc.outbox, "RUN_ID", run))
			switch tc.name {
			case "open task question":
				question = newID()
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,task_id,session_id,execution_id,asked_by,text,data)
					VALUES ($1,'agent_question','open',$2,$3,$4,'execution:'||$4,'Choose whether to continue','{"escalation":"product"}')`,
					question, task, sid, run)
			case "unreconciled reply":
				lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,text,data)
					VALUES ($1,$2,'task-recovery','Reconcile the reply receipt',jsonb_build_object('executionId',$3::text))`,
					newID(), taskRecoveryCause(task, "reply"), run)
			case "unconfirmed publication":
				job := newID()
				lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,host_id) VALUES($1,'host_job','succeeded',$2)", job, host)
				lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status,handed_out,payload)
					VALUES ($1,$2,$3,'publishing','completed',true,
						jsonb_build_object('payload',jsonb_build_object('sourceExecutionId',$4::text,'action','publish_draft')))`, newID(), job, host, run)
			case "untracked forge grant", "profile excluded from forge grant":
				profile := "publisher"
				if tc.name == "profile excluded from forge grant" {
					profile = "reader"
				}
				lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status,payload)
					VALUES ($1,$2,$3,'start','started',jsonb_build_object('payload',jsonb_build_object(
						'projectId','invented-project','agentConfig',jsonb_build_object('id',$4::text),
						'project','{"execution":{"forge":true,"profiles":["publisher"]}}'::jsonb)))`, newID(), run, host, profile)
			}

			if err := reconcileLostExecutions(e.ctx, e.app); err != nil {
				t.Fatal(err)
			}
			var state, observation, problem string
			var continuations, turns, messages int
			err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text,observation::text,coalesce(problem,''),
				(SELECT count(*) FROM execution n JOIN message m ON m.execution_id=n.id
				 WHERE n.task_id=$2 AND n.session_id=$3 AND n.state='preparing'
				 AND m.source='wake' AND m.sent_by='Fleet' AND m.request_id='recover:host-loss:'||$1),
				coalesce((SELECT turns FROM task_recovery WHERE task_id=$2),0),
				(SELECT count(*) FROM message WHERE session_id=$3)
				FROM execution WHERE id=$1`, run, task, sid).Scan(&state, &observation, &problem, &continuations, &turns, &messages)
			if tc.hold {
				if err != nil || state != "running" || problem != "" || continuations != 0 || turns != 0 || messages != 0 {
					t.Fatalf("queued delivery lost custody: %s / %q, continuations=%d, budget=%d, messages=%d (%v)", state, problem, continuations, turns, messages, err)
				}
				return
			}
			if err != nil || state != "failed" || observation != "unconfirmed" || problem != "unknown:abandoned" {
				t.Fatalf("lost run = %s / %s / %s, %v", state, observation, problem, err)
			}
			if question != "" {
				var questionState string
				err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM question WHERE id=$1", question).Scan(&questionState)
				if err != nil || questionState != "open" || continuations != 0 || turns != 0 || messages != 0 {
					t.Fatalf("question=%q, continuations=%d, budget=%d, messages=%d (%v)", questionState, continuations, turns, messages, err)
				}
			} else if tc.uncertainReason != "" {
				id := assertTaskRecoveryProblem(t, e, task, "abandoned", tc.uncertainReason)
				var owner string
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT owner_bot_id FROM problem WHERE id=$1", id).Scan(&owner); err != nil || owner != duty {
					t.Fatalf("recovery Problem owner = %q, %v, want %q", owner, err, duty)
				}
				if continuations != 0 || turns != 0 || messages != 0 {
					t.Fatalf("uncertain run admitted work: continuations=%d, budget=%d, messages=%d", continuations, turns, messages)
				}
				runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
				assertTaskRecoveryProblem(t, e, task, "abandoned", tc.uncertainReason)
			} else if continuations != 1 || turns != 1 || messages != 1 {
				t.Fatalf("continuations=%d, budget=%d, messages=%d, want one of each", continuations, turns, messages)
			}
		})
	}
}

func TestStaleHostOutboxOpensOneProblem(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.registerHost(t, "windows")
	lifecycleSQL(t, e, `INSERT INTO host_observation (id,last_seen_at,payload) VALUES ('windows',now(),
		'{"outbox":{"depth":1,"oldest":{"route":"/api/hosts/project-operations","ageMs":360000,"attempts":3,"lastError":"delivery timed out"},"executions":[]}}')
		ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at,payload=excluded.payload`)
	for range 2 {
		if err := rulesPass(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := e.ownerStore.pool.Query(e.ctx, `SELECT text FROM problem WHERE state='open' AND cause=$1`, outboxStallPrefix+"windows")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var count int
	for rows.Next() {
		count++
		var text string
		if err := rows.Scan(&text); err != nil {
			t.Fatal(err)
		}
		for _, part := range []string{"/api/hosts/project-operations", "6m0s", "attempts 3", "delivery timed out"} {
			if !strings.Contains(text, part) {
				t.Errorf("missing %q in %s", part, text)
			}
		}
	}
	if count != 1 || rows.Err() != nil {
		t.Fatalf("outbox Problems %d, error %v", count, rows.Err())
	}

	// A diagnosis can surface an old queue even without a poll snapshot, and
	// retain the timeout evidence on the same Problem after the queue drains.
	at := time.Now().UTC().Add(-time.Minute)
	lifecycleSQL(t, e, `UPDATE host_observation SET payload='{}', last_seen_at=$1 WHERE id='windows'`, at.Add(time.Second))
	diagnosis := contract.HostDiagnosis{
		At:     at.UnixMilli(),
		Outbox: contract.DiagnosisOutbox{Rows: 1, OldestAt: ptr(at.Add(-61 * time.Minute).UnixMilli())},
		OutboxFailed: []contract.DiagnosisOutboxFailed{{
			Route: "/api/hosts/agent-tools", ExecutionId: ptr("fixture-run"), At: at.UnixMilli(),
			Reason: contract.PreviousOutboxTimeoutReasonPrefix + "14 (3 consecutive timeouts). Outcome unknown.",
		}},
	}
	q := &Request{app: e.app, r: httptest.NewRequestWithContext(e.ctx, "POST", contract.RoutePoll.Path, nil)}
	if err := recordDiagnosis(q, "windows", &diagnosis, at); err != nil {
		t.Fatal(err)
	}
	readProblem := func() string {
		t.Helper()
		if err := rulesPass(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		var text string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM problem WHERE state='open' AND cause=$1`,
			outboxStallPrefix+"windows").Scan(&text); err != nil {
			t.Fatal(err)
		}
		return text
	}
	if text := readProblem(); !strings.Contains(text, "1h1m0s") || !strings.Contains(text, "journal row 14") {
		t.Fatalf("missing age or set-aside evidence: %s", text)
	}
	lifecycleSQL(t, e, `UPDATE host_observation SET last_seen_at=$1, payload='{"outbox":{"depth":0,"executions":[]}}' WHERE id='windows'`,
		at.Add(2*time.Second))
	if text := readProblem(); strings.Contains(text, "oldest queued row") || !strings.Contains(text, "journal row 14") {
		t.Fatalf("newer empty poll must supersede queue age and retain set-aside evidence: %s", text)
	}
	// This older poll reaches diagnosis storage after the newer complete poll.
	if err := recordDiagnosis(q, "windows", &diagnosis, at); err != nil {
		t.Fatal(err)
	}
	if err := connDB(e.ctx, e.app).HostObservationPut(e.ctx, db.HostObservationPutParams{
		ID: "windows", LastSeenAt: ptr(at.Add(3 * time.Second)), Payload: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	if text := readProblem(); strings.Contains(text, "oldest queued row") || !strings.Contains(text, "journal row 14") {
		t.Fatalf("later incomplete poll restored superseded queue age: %s", text)
	}
}
