package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

// T-FLT-994: a start that fails preparing on its host moves to another eligible host; with none left the run waits
// with the named cause and starts after a preparation succeeds there.
type hostFaultFixture struct {
	t       *testing.T
	e       *testCoordEnv
	headers map[string]map[string]string
}

func newHostFaultFixture(t *testing.T, hosts ...string) *hostFaultFixture {
	t.Helper()
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	e.app.hostID = hosts[0]
	var project projectWriteResult
	subs := []string{}
	for _, h := range hosts {
		subs = append(subs, "codex-"+h)
	}
	e.opInto(t, "project_create", doc{"requestId": "hostfault-project", "id": fleetReviewProject, "content": doc{
		"settings": doc{"id": fleetReviewProject, "name": "Fleet", "roles": doc{"worker": "coding-worker"},
			"contextFiles": []string{"rules.md"}, "subscriptions": subs},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented host fault fixture."}},
	}}, e.ownerHeaders(), &project)
	f := &hostFaultFixture{t: t, e: e, headers: map[string]map[string]string{}}
	for _, h := range hosts {
		f.headers[h] = map[string]string{"Authorization": "Bearer " + e.registerHost(t, h)}
		f.poll(h)
		binding := doc{"hostId": h, "binding": "codex-" + h + "-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		 VALUES ($1,$1,'codex',$2,'all',$3)`, "codex-"+h, testOwnerEmail, jsonBytes(doc{"bindings": []doc{binding}}))
	}
	return f
}

func (f *hostFaultFixture) poll(host string) {
	f.t.Helper()
	if code, body := f.e.callJSON(f.t, "POST", contract.RoutePoll.Path, contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
		Load: &contract.HostLoad{Cpus: ptr(int64(8)), Load1: ptr(0.0)},
	}, f.headers[host]); code != 200 {
		f.t.Fatalf("poll %s: %d %v", host, code, body)
	}
}

func (f *hostFaultFixture) run(request string) string {
	f.t.Helper()
	var session contract.SessionStartReply
	f.e.opInto(f.t, "session_start", doc{"projectId": fleetReviewProject, "requestId": request, "profileId": "codex-researcher", "text": "Invented host fault run."}, f.e.ownerHeaders(), &session)
	id, _ := jsonText(session.ExecutionId)
	if id == "" {
		f.t.Fatal("no execution returned")
	}
	return id
}

func (f *hostFaultFixture) dispatch() {
	f.t.Helper()
	if err := f.e.app.dispatchRun(f.e.ctx, ""); err != nil {
		f.t.Fatal(err)
	}
}

func (f *hostFaultFixture) hostOf(run string) string {
	f.t.Helper()
	var h string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(host_id,'') FROM execution WHERE id=$1`, run).Scan(&h); err != nil {
		f.t.Fatal(err)
	}
	return h
}

func (f *hostFaultFixture) state(run string) string {
	f.t.Helper()
	var s string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT state::text FROM execution WHERE id=$1`, run).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *hostFaultFixture) startCommand(run string) string {
	f.t.Helper()
	var id string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT id FROM command WHERE execution_id=$1 AND kind='start' ORDER BY seq DESC LIMIT 1`, run).Scan(&id); err != nil {
		f.t.Fatalf("no pending start for %s: %v", run, err)
	}
	return id
}

func (f *hostFaultFixture) receipt(host, run, status, problem string) (int, any) {
	f.t.Helper()
	b := contract.Receipt{HostId: host, CommandId: f.startCommand(run), ExecutionId: run, Status: contract.ReceiptStatus(status)}
	if problem != "" {
		b.Error = &problem
	}
	return f.e.callJSON(f.t, "POST", "/api/hosts/receipts", b, f.headers[host])
}

func (f *hostFaultFixture) mustReceipt(host, run, status, problem string) {
	f.t.Helper()
	if code, body := f.receipt(host, run, status, problem); code != 200 {
		f.t.Fatalf("receipt %s: %d %v", status, code, body)
	}
}

func (f *hostFaultFixture) attempts(run string) int {
	f.t.Helper()
	var n int
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT count(*) FROM execution WHERE data->>'hostFaultOf'=$1 AND state='failed'`, run).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

const gitFetchFault = "preparation failed: git fetch failed for origin/main"

func TestHostFaultMovesRunToAnotherHost(t *testing.T) {
	f := newHostFaultFixture(t, "windows", "owner-mac")
	task, run := f.taskRun("fault-move")
	f.dispatch()
	first := f.hostOf(run)
	if first == "" {
		t.Fatal("the run was not placed")
	}
	other := map[string]string{"windows": "owner-mac", "owner-mac": "windows"}[first]
	f.mustReceipt(first, run, "failed", gitFetchFault)
	if got := f.state(run); got != "preparing" {
		t.Fatalf("a preparation fault must not fail the run: state %s", got)
	}
	if f.attempts(run) != 1 {
		t.Fatalf("the failed start must stay as one attempt, got %d", f.attempts(run))
	}
	f.dispatch()
	if got := f.hostOf(run); got != other {
		t.Fatalf("the run must start on %s, the host that did not fail: %q", other, got)
	}
	f.mustReceipt(other, run, "started", "")
	if got := f.state(run); got != "running" {
		t.Fatalf("state after the start on the second host = %s", got)
	}
	var counted int // the task's runs as its attempt count reads them: the failed start is skipped
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT count(*) FROM execution WHERE task_id=$1 AND kind='agent_run' AND task_primary_attempt(execution)`, task.Id).Scan(&counted); err != nil || counted != 1 {
		t.Fatalf("counted attempts = %d %v, want 1", counted, err)
	}
	// The failed host stays marked until a start succeeds on it.
	if marks, err := hostFaultMarksFor(f, run); err != nil || len(marks) != 1 || marks[0].Host != first {
		t.Fatalf("marks = %+v, %v", marks, err)
	}
}

func hostFaultMarksFor(f *hostFaultFixture, run string) (marks []hostFaultMark, err error) {
	err = f.e.ownerStore.Read(f.e.ctx, nil, func(q *Request) error {
		marks, err = hostFaultMarks(q, run)
		return err
	})
	return
}

func TestHostFaultOnlyHostWaitsThenStartsAfterAPreparationSucceeds(t *testing.T) {
	f := newHostFaultFixture(t, "windows")
	run := f.run("fault-wait")
	f.dispatch()
	if f.hostOf(run) != "windows" {
		t.Fatal("the run was not placed on windows")
	}
	f.mustReceipt("windows", run, "failed", gitFetchFault)
	f.dispatch()
	if got := f.hostOf(run); got != "" {
		t.Fatalf("the only host failed preparing: the run must wait, not bounce back to %q", got)
	}
	if got := f.state(run); got != "preparing" {
		t.Fatalf("waiting run state = %s", got)
	}
	var kind, detail string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(wait_reason,''), coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, run).Scan(&kind, &detail); err != nil ||
		kind != "placement" || !strings.Contains(detail, "windows failed preparing") {
		t.Fatalf("wait = %q %q %v", kind, detail, err)
	}
	f.dispatch() // a second pass changes nothing: no bounce
	if f.hostOf(run) != "" || f.attempts(run) != 1 {
		t.Fatal("a second pass must leave the wait as it was")
	}

	// A replayed failed receipt (an outbox retry) is refused or ignored and leaves the mark in place.
	f.e.callJSON(t, "POST", "/api/hosts/receipts", contract.Receipt{HostId: "windows", CommandId: "no-such-command", ExecutionId: run, Status: contract.ReceiptStatusStarted}, f.headers["windows"])
	if marks, err := hostFaultMarksFor(f, run); err != nil || len(marks) != 1 {
		t.Fatalf("a stale receipt cleared the mark: %+v %v", marks, err)
	}

	// Other work that starts on the host proves its preparation works again: the waiting run follows.
	other := f.run("fault-other")
	f.dispatch()
	if f.hostOf(other) != "windows" {
		t.Fatal("other work is not marked and takes the host")
	}
	f.mustReceipt("windows", other, "started", "")
	f.dispatch()
	if got := f.hostOf(run); got != "windows" {
		t.Fatalf("after a start succeeded on windows the waiting run must be placed there, got %q", got)
	}
}

func TestHostFaultLeavesOtherFailuresAlone(t *testing.T) {
	f := newHostFaultFixture(t, "windows", "owner-mac")
	for i, problem := range []string{
		"preparation failed: invalid start payload: x",
		"preparation failed: session busy",
		"preparation failed: forge-permission-denied: x",
		"preparation failed: native account/session binding mismatch",
	} {
		run := f.run("fault-other-" + string(rune('a'+i)))
		f.dispatch()
		host := f.hostOf(run)
		f.mustReceipt(host, run, "failed", problem)
		if got := f.state(run); got != "failed" {
			t.Fatalf("%q must stay a failure, state %s", problem, got)
		}
		if f.attempts(run) != 0 {
			t.Fatalf("%q left an attempt", problem)
		}
	}
	// A failure after the start keeps its handling.
	run := f.run("fault-after-start")
	f.dispatch()
	host := f.hostOf(run)
	f.mustReceipt(host, run, "started", "")
	f.mustReceipt(host, run, "failed", gitFetchFault)
	if got := f.state(run); got != "failed" || f.attempts(run) != 0 {
		t.Fatalf("a run that started and failed: state %s attempts %d", got, f.attempts(run))
	}
}

// taskRun: a run of a new task, as a worker's run is placed.
func (f *hostFaultFixture) taskRun(request string) (task contract.TaskDetail, run string) {
	f.t.Helper()
	f.e.opInto(f.t, "task_create", doc{"title": "Host fault fixture " + request, "projectId": fleetReviewProject, "completionRequirements": doc{"visualImpact": "nonvisual"}}, f.e.ownerHeaders(), &task)
	var started contract.SessionStartReply
	f.e.opInto(f.t, "session_start", doc{"projectId": fleetReviewProject, "taskId": task.Id, "profileId": "codex-researcher",
		"requestId": request, "text": "Invented host fault work."}, f.e.ownerHeaders(), &started)
	run, _ = jsonText(started.ExecutionId)
	return task, run
}

func (f *hostFaultFixture) task(id string) contract.TaskDetail {
	f.t.Helper()
	var d contract.TaskDetail
	f.e.opInto(f.t, "task_get", doc{"taskId": id}, f.e.ownerHeaders(), &d)
	return d
}

// Two failing hosts: the task waits on both without bouncing and does not fail.
func TestHostFaultTwoFailingHostsWaitWithoutBouncing(t *testing.T) {
	f := newHostFaultFixture(t, "windows", "owner-mac")
	task, run := f.taskRun("fault-two")
	f.dispatch()
	f.mustReceipt(f.hostOf(run), run, "failed", gitFetchFault)
	f.dispatch()
	second := f.hostOf(run)
	if second == "" {
		t.Fatal("the second host must take the run")
	}
	f.mustReceipt(second, run, "failed", "preparation failed: workspace: no space left")
	for i := 0; i < 3; i++ {
		f.dispatch()
		if got := f.hostOf(run); got != "" {
			t.Fatalf("both hosts failed: the run must wait, not go back to %q", got)
		}
	}
	if f.attempts(run) != 2 {
		t.Fatalf("attempts = %d, want 2", f.attempts(run))
	}
	if d := f.task(task.Id); d.State != "in_progress" {
		t.Fatalf("the task must stay open: state %s", d.State)
	}
}

// A delayed started receipt of a run placed before the fault, a replay of the failed receipt, and the order of the
// attempt: the mark stays, the replay is accepted, and the run stays the latest execution.
func TestHostFaultStaleReceiptsAndOrder(t *testing.T) {
	f := newHostFaultFixture(t, "windows")
	older, victim := f.run("fault-older"), f.run("fault-victim")
	f.dispatch()
	if f.hostOf(older) != "windows" || f.hostOf(victim) != "windows" {
		t.Fatal("both runs are placed on windows")
	}
	command := f.startCommand(victim)
	f.mustReceipt("windows", victim, "failed", gitFetchFault)
	// The older run's started receipt reaches the coordinator after the fault.
	f.mustReceipt("windows", older, "started", "")
	if marks, err := hostFaultMarksFor(f, victim); err != nil || len(marks) != 1 {
		t.Fatalf("a delayed started receipt of an older run cleared the mark: %+v %v", marks, err)
	}
	b := contract.Receipt{HostId: "windows", CommandId: command, ExecutionId: victim, Status: contract.ReceiptStatusFailed, Error: ptr(gitFetchFault)}
	if code, body := f.e.callJSON(t, "POST", "/api/hosts/receipts", b, f.headers["windows"]); code != 200 {
		t.Fatalf("a replay of the failed receipt: %d %v", code, body)
	}
	if f.attempts(victim) != 1 {
		t.Fatalf("the replay made another attempt: %d", f.attempts(victim))
	}
	var attemptSeq, runSeq int64
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT (SELECT seq FROM execution WHERE data->>'hostFaultOf'=$1), (SELECT seq FROM execution WHERE id=$1)`, victim).Scan(&attemptSeq, &runSeq); err != nil || attemptSeq >= runSeq {
		t.Fatalf("the run must stay newer than its attempt: %d %d %v", attemptSeq, runSeq, err)
	}
}

// A run queued after the victim that started before the fault, with its receipt delayed past it, does not clear the
// mark; a host job that succeeds on the host after the fault does.
func TestHostFaultRecoveryNeedsALaterStart(t *testing.T) {
	f := newHostFaultFixture(t, "windows")
	victim, late := f.run("fault-victim-first"), f.run("fault-late")
	f.dispatch()
	if f.hostOf(victim) != "windows" || f.hostOf(late) != "windows" {
		t.Fatal("both runs are placed on windows")
	}
	f.mustReceipt("windows", victim, "failed", gitFetchFault)
	f.mustReceipt("windows", late, "started", "") // started before the fault, reported after it
	f.dispatch()
	if got := f.hostOf(victim); got != "" {
		t.Fatalf("a delayed receipt of an earlier start sent the victim back to %q", got)
	}
	// A successful host job after the fault (a readiness or repair check) proves the preparation works again.
	// The job was queued before the fault and completes after it.
	job := newID()
	lifecycleSQL(t, f.e, `INSERT INTO execution(id,kind,state,host_id,data) VALUES ($1,'host_job','running','windows','{}')`, job)
	f.dispatch()
	if f.hostOf(victim) != "" {
		t.Fatal("a running host job is no recovery")
	}
	lifecycleSQL(t, f.e, `UPDATE execution SET state='succeeded',ended_at=now()+interval '1 second' WHERE id=$1`, job)
	f.dispatch()
	if got := f.hostOf(victim); got != "windows" {
		t.Fatalf("after a successful host job the run must be placed again, got %q", got)
	}
}

func TestHostFaultKindClassification(t *testing.T) {
	for problem, want := range map[string]string{
		"preparation failed: working directory unavailable": "preparation",
		"preparation failed: workspace: no space left":      "preparation",
		gitFetchFault: "host-remote",
		"preparation failed: invalid start payload: x": "",
		"turn.failed: other: timed out":                "",
	} {
		if got := hostFaultKind(problem); got != want && !(want == "host-remote" && got != "") {
			t.Errorf("hostFaultKind(%q) = %q, want %q", problem, got, want)
		}
	}
}

// T-FLT-1003: a run lost on its host (unknown:abandoned) sends the next run of the same work to another host.
func (f *hostFaultFixture) abandon(run string) {
	f.t.Helper()
	var sid string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(session_id,'') FROM execution WHERE id=$1`, run).Scan(&sid); err != nil {
		f.t.Fatal(err)
	}
	if err := f.e.app.store.Write(f.e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + sid}, func(q *Request) error {
		_, err := executionAbandon(q, run, "reconciled (missing_from_host_active_executions): live host no longer reports execution active")
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *hostFaultFixture) sessionOf(run string) string {
	f.t.Helper()
	var sid string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(session_id,'') FROM execution WHERE id=$1`, run).Scan(&sid); err != nil || sid == "" {
		f.t.Fatalf("no session for %s: %v", run, err)
	}
	return sid
}

// latestRun: the newest agent run of a session.
func (f *hostFaultFixture) latestRun(session string) string {
	f.t.Helper()
	var id string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT id FROM execution WHERE session_id=$1 AND kind='agent_run' ORDER BY seq DESC LIMIT 1`, session).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *hostFaultFixture) succeed(run string) {
	f.t.Helper()
	lifecycleSQL(f.t, f.e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, run)
}

func TestHostLossMovesTheContinuationToAnotherHost(t *testing.T) {
	f := newHostFaultFixture(t, "windows", "owner-mac")
	_, run := f.taskRun("loss-move")
	f.dispatch()
	first := f.hostOf(run)
	if first == "" {
		t.Fatal("the run was not placed")
	}
	other := map[string]string{"windows": "owner-mac", "owner-mac": "windows"}[first]
	f.mustReceipt(first, run, "started", "")
	f.abandon(run)
	if got := f.state(run); got != "failed" {
		t.Fatalf("the lost run must stay abandoned: state %s", got)
	}
	session := f.sessionOf(run)
	f.e.opInto(t, "message_send", doc{"sessionId": session, "requestId": "loss-continue", "text": "Invented continuation after a lost run."}, f.e.ownerHeaders(), &doc{})
	next := f.latestRun(session)
	if next == run {
		t.Fatal("no continuation was queued")
	}
	f.dispatch()
	if got := f.hostOf(next); got != other {
		t.Fatalf("the continuation must leave %s, which lost the last run, for %s: got %q", first, other, got)
	}
	if marks, err := hostFaultMarksFor(f, next); err != nil || len(marks) != 1 || marks[0].Host != first || !marks[0].Lost {
		t.Fatalf("marks = %+v, %v", marks, err)
	}
}

// With no other host the work waits with host:<id>:lost. A run that started before the loss and succeeds later
// does not clear the mark; a run started after the loss that succeeds there does.
func TestHostLossOnlyHostWaitsForALaterSuccess(t *testing.T) {
	f := newHostFaultFixture(t, "windows")
	_, run := f.taskRun("loss-wait")
	before := f.run("loss-before")
	f.dispatch()
	if f.hostOf(run) != "windows" || f.hostOf(before) != "windows" {
		t.Fatal("both runs are placed on windows")
	}
	f.mustReceipt("windows", run, "started", "")
	f.mustReceipt("windows", before, "started", "")
	f.abandon(run)
	session := f.sessionOf(run)
	f.e.opInto(t, "message_send", doc{"sessionId": session, "requestId": "loss-wait-continue", "text": "Invented continuation after a lost run."}, f.e.ownerHeaders(), &doc{})
	next := f.latestRun(session)
	f.dispatch()
	if got := f.hostOf(next); got != "" {
		t.Fatalf("the only host lost the last run: the continuation must wait, not go back to %q", got)
	}
	var kind, detail string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(wait_reason,''), coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, next).Scan(&kind, &detail); err != nil ||
		kind != "placement" || !strings.Contains(detail, "windows lost the last run") {
		t.Fatalf("wait = %q %q %v", kind, detail, err)
	}
	f.succeed(before) // started before the loss: proves nothing about the host after it
	f.dispatch()
	if got := f.hostOf(next); got != "" {
		t.Fatalf("a run started before the loss cleared the mark: placed on %q", got)
	}
	later := f.run("loss-later")
	f.dispatch()
	if f.hostOf(later) != "windows" {
		t.Fatal("other work is not marked and takes the host")
	}
	f.mustReceipt("windows", later, "started", "")
	f.dispatch()
	if got := f.hostOf(next); got != "" {
		t.Fatalf("a start alone cleared a loss mark: placed on %q", got)
	}
	f.succeed(later)
	f.dispatch()
	if got := f.hostOf(next); got != "windows" {
		t.Fatalf("after a later run succeeded on windows the waiting continuation must be placed there, got %q", got)
	}
}

// A late terminal receipt of the lost run does not clear its mark: its start command predates the loss.
func TestHostLossLateReceiptKeepsTheMark(t *testing.T) {
	f := newHostFaultFixture(t, "windows")
	_, run := f.taskRun("loss-late")
	f.dispatch()
	f.mustReceipt("windows", run, "started", "")
	f.abandon(run)
	f.mustReceipt("windows", run, "completed", "")
	session := f.sessionOf(run)
	f.e.opInto(t, "message_send", doc{"sessionId": session, "requestId": "loss-late-continue", "text": "Invented continuation after a lost run."}, f.e.ownerHeaders(), &doc{})
	next := f.latestRun(session)
	f.dispatch()
	if got := f.hostOf(next); got != "" {
		t.Fatalf("a late receipt of the lost run cleared the mark: placed on %q", got)
	}
	if marks, err := hostFaultMarksFor(f, next); err != nil || len(marks) != 1 || !marks[0].Lost {
		t.Fatalf("marks = %+v, %v", marks, err)
	}
}

// A preparation mark and a loss mark on the same host: placement keeps the loss refusal.
func TestHostLossWinsOverPreparationMark(t *testing.T) {
	f := newHostFaultFixture(t, "windows")
	_, run := f.taskRun("loss-both")
	f.dispatch()
	f.mustReceipt("windows", run, "started", "")
	f.abandon(run)
	lifecycleSQL(t, f.e, `INSERT INTO execution(id,kind,state,observation,last_seen_at,project_id,task_id,session_id,account_id,host_id,harness,harness_version,model,config_ref,problem,ended_at,updated_at,data,directed_by,definitions,profile_id,profile_revision,pipeline_id,pipeline_revision,step_id,system_actor,bot_id,app_id,review_task_id,spend_bot_id,seq)
 SELECT id||'-prep',kind,'failed','confirmed',last_seen_at,project_id,task_id,session_id,account_id,host_id,harness,harness_version,model,config_ref,'host_fault',now(),now(),
 jsonb_build_object('hostFaultOf',id,'hostFaultCause','git'),directed_by,definitions,profile_id,profile_revision,pipeline_id,pipeline_revision,step_id,system_actor,bot_id,app_id,review_task_id,spend_bot_id,seq FROM execution WHERE id=$1`, run)
	session := f.sessionOf(run)
	f.e.opInto(t, "message_send", doc{"sessionId": session, "requestId": "loss-both-continue", "text": "Invented continuation after a lost run."}, f.e.ownerHeaders(), &doc{})
	next := f.latestRun(session)
	marks, err := hostFaultMarksFor(f, next)
	if err != nil || len(marks) != 1 || !marks[0].Lost {
		t.Fatalf("the loss mark must win on a host with both marks: %+v, %v", marks, err)
	}
}

// Deleting the project of the run that cleared a loss does not bring the skip back.
func TestHostLossClearSurvivesDeletedProject(t *testing.T) {
	f := newHostFaultFixture(t, "windows")
	_, run := f.taskRun("loss-del")
	f.dispatch()
	f.mustReceipt("windows", run, "started", "")
	f.abandon(run)
	session := f.sessionOf(run)
	f.e.opInto(t, "message_send", doc{"sessionId": session, "requestId": "loss-del-continue", "text": "Invented continuation after a lost run."}, f.e.ownerHeaders(), &doc{})
	next := f.latestRun(session)
	later := f.run("loss-del-later")
	f.dispatch()
	f.mustReceipt("windows", later, "started", "")
	f.succeed(later)
	tx, err := f.e.ownerStore.pool.Begin(f.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{`SELECT set_config('fleet.deleted','on',true)`, `SELECT set_config('fleet.project_ids','*',true)`,
		"UPDATE execution SET tombstoned_at=now() WHERE id='" + later + "'", "UPDATE command SET tombstoned_at=now() WHERE execution_id='" + later + "'"} {
		if _, err := tx.Exec(f.e.ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(f.e.ctx); err != nil {
		t.Fatal(err)
	}
	marks, err := hostFaultMarksFor(f, next)
	if err != nil || len(marks) != 0 {
		t.Fatalf("a deleted clearing run brought the skip back: %+v, %v", marks, err)
	}
}

// A preparation mark keeps ordinary visibility: a start in a deleted project does not clear it.
func TestHostFaultPreparationMarkIgnoresDeletedProjectRuns(t *testing.T) {
	f := newHostFaultFixture(t, "windows")
	run := f.run("fault-del")
	f.dispatch()
	f.mustReceipt("windows", run, "failed", gitFetchFault)
	other := f.run("fault-del-other")
	f.dispatch()
	f.mustReceipt("windows", other, "started", "")
	tx, err := f.e.ownerStore.pool.Begin(f.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{`SELECT set_config('fleet.deleted','on',true)`, `SELECT set_config('fleet.project_ids','*',true)`,
		"UPDATE execution SET tombstoned_at=now() WHERE id='" + other + "'", "UPDATE command SET tombstoned_at=now() WHERE execution_id='" + other + "'"} {
		if _, err := tx.Exec(f.e.ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(f.e.ctx); err != nil {
		t.Fatal(err)
	}
	if marks, err := hostFaultMarksFor(f, run); err != nil || len(marks) != 1 || marks[0].Lost {
		t.Fatalf("a deleted run's start cleared a preparation mark: %+v, %v", marks, err)
	}
}
