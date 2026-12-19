package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func seedPlacedRun(t *testing.T, e *testCoordEnv, handedOut bool, placedAt time.Time) (taskID, sid, run, host string) {
	t.Helper()
	host = "age-host-" + newID()[:8]
	e.registerHost(t, host)
	taskID, sid, run = seedPlacedRunOnHost(t, e, host, handedOut, placedAt)
	return
}

func seedPlacedRunOnHost(t *testing.T, e *testCoordEnv, host string, handedOut bool, placedAt time.Time) (taskID, sid, run string) {
	t.Helper()
	taskID, sid, run = newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "preparing")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2, started_at=NULL WHERE id=$1`, run, host)
	status := "pending"
	if handedOut {
		status = "accepted"
	}
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out,payload)
		VALUES($1,$2,$3,$4,'start',$5::command_status,$6,'{}')`, newID(), run, sid, host, status, handedOut)
	lifecycleSQL(t, e, `UPDATE command SET updated_at=$2 WHERE execution_id=$1`, run, placedAt)
	lifecycleSQL(t, e, `UPDATE execution SET data=data || jsonb_build_object('handoffPlacedAt',$2::bigint) WHERE id=$1`,
		run, placedAt.UnixMilli())
	return taskID, sid, run
}

func ageSignal(t *testing.T, e *testCoordEnv, taskID string, now time.Time) (kind, execution string) {
	t.Helper()
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		rows, err := q.db().TaskStallSignals(q.ctx(), taskStallSignalParams(now, &taskID))
		if len(rows) == 1 {
			kind, execution = rows[0].StallKind, rows[0].ExecutionID
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return kind, execution
}

func TestExecutionHandoffExpiryHonorsConcurrentHostHandout(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	_, _, run, _ := seedPlacedRun(t, e, false, now.Add(-20*time.Minute))
	var commandID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id FROM command WHERE execution_id=$1 AND kind='start'", run).Scan(&commandID); err != nil {
		t.Fatal(err)
	}
	// A host marks handout under the execution row lock before returning its response.
	acquired, committed, barrier := holdCaptureTestTx(t, e, func(q *Request) error {
		if err := q.db().DispExecLock(q.ctx(), run); err != nil {
			return err
		}
		return q.db().CommandHandOut(q.ctx(), commandID)
	})
	select {
	case <-acquired:
	case err := <-committed:
		t.Fatalf("host handout did not hold the execution: %v", err)
	}
	audit := make(chan error, 1)
	go func() { audit <- auditWorkStalls(e.ctx, e.app, now) }()
	waitCaptureTestBlocker(t, e, barrier.pid)
	barrier.commit()
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	if err := <-audit; err != nil {
		t.Fatal(err)
	}
	var state string
	var stop bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce((data->>'stopRequested')::boolean,false)
		FROM execution WHERE id=$1`, run).Scan(&state, &stop); err != nil || state != "preparing" || stop {
		t.Fatalf("the host received the start: state=%q stop=%v (%v)", state, stop, err)
	}
}

func TestExecutionHandoffExpiryRereadsConcurrentBlocker(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	task, sid, run, _ := seedPlacedRun(t, e, false, now.Add(-20*time.Minute))
	// The pending transition leaves the stall open after the automatic retry is refused.
	lifecycleSQL(t, e, `UPDATE session SET payload=payload||'{"pendingTransition":{}}' WHERE id=$1`, sid)
	var command string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id FROM command WHERE execution_id=$1 AND kind='start'", run).Scan(&command); err != nil {
		t.Fatal(err)
	}
	reason := (&handoutAccountLock{id: "invented-stall-account"}).Error()
	acquired, committed, barrier := holdCaptureTestTx(t, e, func(q *Request) error {
		if err := q.db().DispExecLock(q.ctx(), run); err != nil {
			return err
		}
		return setStartHandoutWait(q, pollCommandView{ID: command, ExecutionID: run, Kind: "start", HandedOut: new(false)}, handoffStall, reason)
	})
	select {
	case <-acquired:
	case err := <-committed:
		t.Fatalf("could not hold the poll transaction: %v", err)
	}
	audit := make(chan error, 1)
	go func() { audit <- auditWorkStalls(e.ctx, e.app, now) }()
	waitCaptureTestBlocker(t, e, barrier.pid)
	barrier.commit()
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	if err := <-audit; err != nil {
		t.Fatal(err)
	}
	var observed string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->>'reason' FROM problem
		WHERE data->>'taskId'=$1 AND state='open' AND data->>'stallKind'='handoff'`, task).Scan(&observed); err != nil ||
		!strings.Contains(observed, reason) {
		t.Fatalf("ordinary stall omitted the committed blocker: %q (%v)", observed, err)
	}
	if card := workStallCardText(workStallEvidence{Kind: handoffStall, Reason: observed}, db.Task{Title: "Task"}, "en"); !strings.Contains(card, reason) {
		t.Fatalf("owner card omitted the committed blocker: %q", card)
	}
}

// T-FLT-947: a run placed on a host sat in preparing with no event and hid its
// task from every stall check. Past the handoff limit it is a stall, the run is
// cancelled (it never started) and the task is retried once.
func TestExecutionHandoffLimitCancelsAndRetriesOnce(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	young, _, _, _ := seedPlacedRun(t, e, false, now.Add(-5*time.Minute))
	if kind, _ := ageSignal(t, e, young, now); kind != "" {
		t.Fatalf("a run inside its handoff limit is a %q stall", kind)
	}
	taskID, sid, run, _ := seedPlacedRun(t, e, false, now.Add(-20*time.Minute))
	if kind, execution := ageSignal(t, e, taskID, now); kind != handoffStall || execution != run {
		t.Fatalf("20-minute placed run without events: kind=%q execution=%q", kind, execution)
	}
	if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
		t.Fatal(err)
	}
	var state, stop string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce(data->>'automaticStop','') FROM execution WHERE id=$1`, run).Scan(&state, &stop); err != nil ||
		state != "cancelled" || stop != handoffLimitStop {
		t.Fatalf("expired handoff: state=%q stop=%q (%v)", state, stop, err)
	}
	var retries, continuations int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field=$2),
		(SELECT count(*) FROM message WHERE session_id=$3 AND (request_id LIKE 'recover:%' OR request_id LIKE 'first-start:%'))`, taskID, handoffRetry, sid).Scan(&retries, &continuations); err != nil {
		t.Fatal(err)
	}
	if retries != 1 || continuations != 1 {
		t.Fatalf("handoff retry: audits=%d continuations=%d, want 1/1", retries, continuations)
	}
	// The retry's run also never starts: no second automatic retry, the
	// stall goes to its ladder.
	var next string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM execution WHERE task_id=$1 AND id<>$2 ORDER BY seq DESC LIMIT 1`, taskID, run).Scan(&next); err != nil {
		t.Fatalf("retry admitted no execution: %v", err)
	}
	host := "age-host-retry"
	e.registerHost(t, host)
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2, state='preparing', started_at=NULL WHERE id=$1`, next, host)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out,payload)
		VALUES($1,$2,$3,$4,'start','pending',false,'{}')`, newID(), next, sid, host)
	later := now.Add(time.Hour)
	lifecycleSQL(t, e, `UPDATE execution SET data=data || jsonb_build_object('handoffPlacedAt',$2::bigint) WHERE id=$1`,
		next, later.Add(-20*time.Minute).UnixMilli())
	if err := auditWorkStalls(e.ctx, e.app, later); err != nil {
		t.Fatal(err)
	}
	var stalls int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field=$2),
		(SELECT count(*) FROM problem WHERE data->>'taskId'=$1 AND state='open' AND stall_since IS NOT NULL AND data->>'stallKind'=$3)`,
		taskID, handoffRetry, handoffStall).Scan(&retries, &stalls); err != nil {
		t.Fatal(err)
	}
	if retries != 1 || stalls != 1 {
		t.Fatalf("second handoff expiry: retries=%d stalls=%d, want 1 retry and one stall", retries, stalls)
	}
}

// A running run with no progress for an hour is reported and never stopped.
func TestExecutionSilentRunIsReportedNotStopped(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	taskID, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "running")
	lifecycleSQL(t, e, `UPDATE execution SET started_at=$2 WHERE id=$1`, run, now.Add(-61*time.Minute))
	if kind, _ := ageSignal(t, e, taskID, now); kind != silentStall {
		t.Fatalf("silent run: kind=%q", kind)
	}
	if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
		t.Fatal(err)
	}
	var state string
	var stop bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce((data->>'stopRequested')::boolean,false) FROM execution WHERE id=$1`, run).Scan(&state, &stop); err != nil ||
		state != "running" || stop {
		t.Fatalf("silent run was touched: state=%q stop=%v (%v)", state, stop, err)
	}
	var live contract.WorkStallsViewReply
	e.opInto(t, "work_stalls_view", doc{}, e.ownerHeaders(), &live)
	found := false
	for _, row := range live.Stalls {
		found = found || row.TaskId == taskID && row.Kind == silentStall
	}
	if !found {
		t.Fatalf("silent run missing from the stalls view: %+v", live.Stalls)
	}
}

// A run that waits for a host past the dispatch-wait limit shows on the
// stalls view without a Problem.
func TestExecutionDispatchWaitVisibleInStallsView(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	taskID, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "preparing")
	lifecycleSQL(t, e, `UPDATE execution SET started_at=NULL, wait_reason='permission',
		data=jsonb_build_object('createdAt',$2::bigint) WHERE id=$1`, run, time.Now().Add(-11*time.Minute).UnixMilli())
	review := newID()
	lifecycleSQL(t, e, `INSERT INTO session(id,task_id,payload) VALUES($1,$2,'{"access":"read","branch":false,"role":"reviewer"}')`,
		review, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,task_id,session_id)
		VALUES($1,'agent_run','preparing',$2,$3)`, newID(), taskID, review)

	now := time.Now().UTC()
	placedTask, _, _, host := seedPlacedRun(t, e, true, now.Add(-11*time.Minute))
	youngTask, _, _, _ := seedPlacedRun(t, e, true, now.Add(-9*time.Minute))
	quotaTask, quotaSession, quotaRun := newID(), newID(), newID()
	lifecycleTask(t, e, quotaTask, quotaSession, quotaRun, "preparing")
	quota := dispatchQuotaWait{Harness: "codex", ResetAt: now.Add(time.Hour).UnixMilli(), Detail: "switch point reached"}
	lifecycleSQL(t, e, `UPDATE execution SET task_id=NULL, started_at=NULL, wait_reason='placement',
		data=jsonb_build_object('createdAt',$2::bigint,'waitDetail',$3::text,'dispatchQuotaWait',$4::jsonb) WHERE id=$1`,
		quotaRun, now.Add(-11*time.Minute).UnixMilli(), quota.Detail, jsonBytes(quota))

	waitTask, waitSession, waitRun := newID(), newID(), newID()
	lifecycleTask(t, e, waitTask, waitSession, waitRun, "waiting")
	lifecycleSQL(t, e, `UPDATE execution SET wait_reason='artifacts', data=jsonb_build_object('waitingSince',$2::bigint)
		WHERE id=$1`, waitRun, time.Now().Add(-61*time.Minute).UnixMilli())

	var live contract.WorkStallsViewReply
	e.opInto(t, "work_stalls_view", doc{}, e.ownerHeaders(), &live)
	got := map[string]contract.WorkStallRow{}
	for _, row := range live.Stalls {
		got[row.TaskId] = row
	}
	for id, reason := range map[string]string{
		taskID: "No host assigned · Waiting for permission", placedTask: host + " · Preparing", quotaTask: quota.message(now.UnixMilli()),
	} {
		if row := got[id]; row.Kind != "preparing" || row.Reason != reason || now.UnixMilli()-row.Since < 10*time.Minute.Milliseconds() {
			t.Errorf("preparing run %s was not visible with its reason and age: %+v", id, row)
		}
	}
	if live.NextPreparingAt == nil {
		t.Error("preparing run under ten minutes has no upcoming threshold")
	}
	if _, exists := got[youngTask]; exists {
		t.Errorf("preparing run under ten minutes is shown: %+v", got[youngTask])
	}
	if row := got[waitTask]; row.Kind != "waiting" || row.Reason != "The run waits: artifacts" {
		t.Errorf("artifact wait missing from the stalls view: %+v", row)
	}

	// A newer session-linked primary attempt wins over a direct task run,
	// even when its running state means the task no longer has a stall.
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,session_id)
		VALUES($1,'agent_run','running',$2)`, newID(), waitSession)
	e.opInto(t, "work_stalls_view", doc{}, e.ownerHeaders(), &live)
	for _, row := range live.Stalls {
		if row.TaskId == waitTask {
			t.Fatalf("older direct run still contributes a stall: %+v", row)
		}
	}

	// The scoped operator may see the reason without seeing names from the placement details.
	lifecycleSQL(t, e, `UPDATE task SET project_id='specq' WHERE id=$1`, quotaTask)
	lifecycleSQL(t, e, `UPDATE session SET project_id='specq' WHERE id=$1`, quotaSession)
	for _, tc := range []struct {
		code RefusalCode
		want string
	}{{RefusalHostOffline, "Eligible hosts are offline"}, {RefusalHostConcurrency, "Eligible hosts are full"}} {
		const detail = "Private host and account detail"
		lifecycleSQL(t, e, `UPDATE execution SET project_id='specq', data=(data-'dispatchQuotaWait') ||
			jsonb_build_object('waitDetail',$2::text,'dispatchPlacementWait',$3::jsonb) WHERE id=$1`,
			quotaRun, detail, jsonBytes(placementWait{Code: tc.code, Detail: detail}))
		operator := e.ownerHeaders()
		operator["X-Fleet-Person"] = "agents@trial.test"
		e.opInto(t, "work_stalls_view", doc{"projectIds": []string{"specq"}}, operator, &live)
		if len(live.Stalls) != 1 || live.Stalls[0].Reason != "No host assigned · "+tc.want {
			t.Errorf("scoped placement reason for %s: %+v", tc.code, live.Stalls)
		}
	}
}

func TestDetachedReviewShowsUnhandedStallInExecutionStatus(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	_, sid, run, host := seedPlacedRun(t, e, false, time.Now().Add(-20*time.Minute))
	lifecycleSQL(t, e, `UPDATE session SET payload='{"access":"read","branch":false,"role":"reviewer"}' WHERE id=$1`, sid)
	reason := (&handoutAccountLock{id: "invented-review-account"}).Error()
	lifecycleSQL(t, e, `UPDATE execution SET data=data||jsonb_build_object('waitDetail',$2::text) WHERE id=$1`, run, reason)
	var status contract.ExecutionStatusReply
	e.opInto(t, "execution_status", doc{"executionId": run}, e.ownerHeaders(), &status)
	if s := status.StartHandout; s == nil || !s.Stalled || s.HostId != host || s.Reason != reason {
		t.Fatalf("detached review hand-out stall = %+v", s)
	}
}

// Events reach Fleet through the host outbox: a start the host already took
// may be running behind a stuck outbox. It is reported, never stopped.
func TestExecutionHandoffHandedOutWaitsForHostStop(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	taskID, _, run, _ := seedPlacedRun(t, e, true, now.Add(-20*time.Minute))
	lifecycleSQL(t, e, `UPDATE command SET updated_at=$2 WHERE execution_id=$1`, run, now.Add(-6*time.Minute))
	if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
		t.Fatal(err)
	}
	var state string
	var stop bool
	var retries, stalls int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT x.state::text, coalesce((x.data->>'stopRequested')::boolean,false),
		(SELECT count(*) FROM audit_log WHERE target='task:'||$2 AND field=$3),
		(SELECT count(*) FROM problem WHERE data->>'taskId'=$2 AND state='open' AND stall_since IS NOT NULL)
		FROM execution x WHERE x.id=$1`, run, taskID, handoffRetry).Scan(&state, &stop, &retries, &stalls); err != nil {
		t.Fatal(err)
	}
	if state != "preparing" || stop || retries != 0 || stalls != 1 {
		t.Fatalf("handed-out handoff: state=%q stop=%v retries=%d stalls=%d, want a reported stall and no stop", state, stop, retries, stalls)
	}
}

func TestExecutionHandoffRetryRefusalIsRetained(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	taskID, sid, run, _ := seedPlacedRun(t, e, false, now.Add(-20*time.Minute))
	lifecycleSQL(t, e, `UPDATE session SET payload=payload || '{"pendingTransition":{}}' WHERE id=$1`, sid)
	if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE session SET payload=payload-'pendingTransition' WHERE id=$1`, sid)
	if err := auditWorkStalls(e.ctx, e.app, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var reason string
	var executions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->>'reason',
		(SELECT count(*) FROM execution WHERE task_id=$1)
		FROM problem WHERE cause=$2 AND state='open'`, taskID,
		taskRecoveryCause(taskID, recoveryRetryRefused)).Scan(&reason, &executions); err != nil {
		t.Fatal(err)
	}
	if reason != "A session transition is pending" || executions != 1 {
		t.Fatalf("handoff refusal for %s: reason=%q executions=%d", run, reason, executions)
	}
}

// Runs older than the coordinator's start count from the start: no burst on deploy.
func TestExecutionAgeCountsFromDeploy(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now().UTC()
	taskID, _, run, _ := seedPlacedRun(t, e, false, now.Add(-48*time.Hour))
	if kind, _ := ageSignal(t, e, taskID, coordinatorStart.Add(time.Minute)); kind != "" {
		t.Fatalf("a deploy made an old run a %q stall at once", kind)
	}
	if kind, _ := ageSignal(t, e, taskID, coordinatorStart.Add(executionHandoffLimit+time.Minute)); kind != handoffStall {
		t.Fatalf("one handoff limit after the deploy: kind=%q", kind)
	}
	lifecycleSQL(t, e, `UPDATE execution SET data=data-'handoffPlacedAt' WHERE id=$1`, run)
	lifecycleSQL(t, e, `UPDATE command SET handed_out=true, updated_at=$2 WHERE execution_id=$1`,
		run, coordinatorStart.Add(executionHandoffLimit-time.Minute))
	if kind, _ := ageSignal(t, e, taskID, coordinatorStart.Add(executionHandoffLimit+time.Minute)); kind != handoffStall {
		t.Fatalf("legacy handout restarted the clock after deployment: kind=%q", kind)
	}
}

// One pass opens at most limitPassCap new execution-age stalls.
func TestExecutionAgeStallsAreCappedPerPass(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	taskIDs := make([]string, limitPassCap+3)
	for i := range taskIDs {
		taskIDs[i] = newID()
	}
	slices.Sort(taskIDs)
	for i, taskID := range taskIDs {
		sid, run := newID(), newID()
		lifecycleTask(t, e, taskID, sid, run, "running")
		lifecycleSQL(t, e, `UPDATE execution SET started_at=$2 WHERE id=$1`, run, now.Add(-2*time.Hour))
		kind := silentStall
		if i < limitPassCap {
			kind = "idle"
		}
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,text,data,stall_since,stall_stage)
			VALUES($1,$2,'task-recovery','Previous stall',
			jsonb_build_object('taskId',$3::text,'stallKind',$4::text,'executionId',$5::text),$6,'system')`,
			newID(), taskRecoveryCause(taskID, "stalled"), taskID, kind, newID(), now.Add(-2*time.Hour))
	}
	count := func() int {
		var n int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE state='open' AND data->>'stallKind'=$1`, silentStall).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != limitPassCap {
		t.Fatalf("first pass opened %d silent stalls, want %d", n, limitPassCap)
	}
	if err := auditWorkStalls(e.ctx, e.app, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != limitPassCap+3 {
		t.Fatalf("second pass: %d silent stalls, want %d", n, limitPassCap+3)
	}
}

func TestExecutionAgeStallCardNamesObservedState(t *testing.T) {
	for kind, want := range map[string]string{handoffStall: "no event", silentStall: "no progress updates"} {
		text := workStallCardText(workStallEvidence{Kind: kind}, db.Task{Title: "Task"}, "en")
		if !strings.Contains(text, want) || strings.Contains(text, "failed") {
			t.Errorf("%s card text = %q", kind, text)
		}
	}
}

func TestStallCardTextNothingDeliveredAwaitingRecovery(t *testing.T) {
	code := "T-INV-1"
	task := db.Task{Code: &code, Title: "Invented task", WaitReason: ptr(awaitingRecovery)}
	for _, lang := range []string{"en", "ru"} {
		text := workStallCardText(workStallEvidence{Kind: "blocked", Blocker: nothingDelivered}, task, lang)
		for _, want := range []string{"T-INV-1 Invented task", nothingDelivered, awaitingRecovery} {
			if !strings.Contains(text, want) {
				t.Errorf("%s card text = %q, want %q", lang, text, want)
			}
		}
	}
}

func TestStallCardTextAlwaysNamesWaitReason(t *testing.T) {
	task := db.Task{Title: "Invented task", WaitReason: ptr(awaitingRecovery)}
	for _, e := range []workStallEvidence{
		{Kind: "idle"}, {Kind: "question"}, {Kind: recoveryExhaustedStall}, {Kind: deliveryProofStall}, {Kind: handoffStall, Reason: "host wait detail"}, {Kind: silentStall},
		{Kind: "blocked", Blocker: "failed"}, {Kind: "blocked", Blocker: "unknown_blocker"},
	} {
		if text := workStallCardText(e, task, "en"); !strings.Contains(text, awaitingRecovery) {
			t.Errorf("%s/%s card text = %q", e.Kind, e.Blocker, text)
		}
	}
}

func TestEmptyAskGivesOneProblemPerProject(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	e.registerHost(t, host)
	lifecycleSQL(t, e, `INSERT INTO session (id,project_id) VALUES ('ask-a','hello-world'), ('ask-b','specq'), ('ask-none',NULL)`)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,session_id,project_id,host_id,directed_by)
		SELECT id,'agent_run','running',id,project_id,$1,$2 FROM session WHERE id LIKE 'ask-%'`, host, testOwnerEmail)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=NULL WHERE id='ask-b'`) // project only on the session
	first := &Request{app: e.app, person: &Person{Email: testOwnerEmail, Owner: true}, agent: "execution:ask-a"}
	if _, err := e.app.runOp(first, "ask", jsonBytes(doc{"executionId": "ask-a", "question": "Valid?", "requestId": "empty-ask-a"}), nil); err != nil {
		t.Fatal(err)
	}
	for _, run := range []string{"ask-a", "ask-b", "ask-none"} { // ask-a reuses a request ID with blank text
		q := &Request{app: e.app, person: &Person{Email: testOwnerEmail, Owner: true}, agent: "execution:" + run}
		_, err := e.app.runOp(q, "ask", jsonBytes(doc{"executionId": run, "question": "  ", "requestId": "empty-" + run}), nil)
		if err == nil {
			t.Fatalf("%s: empty ask was accepted", run)
		}
	}
	rows, err := e.ownerStore.pool.Query(e.ctx, `SELECT coalesce(project_id,'') FROM problem WHERE data->>'cause' LIKE 'problem:empty-question:%' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		got = append(got, p)
	}
	if want := []string{"", "hello-world", "specq"}; !slices.Equal(got, want) {
		t.Fatalf("empty-ask Problems by project = %q, want %q", got, want)
	}
}

func TestTelegramStallSummaryKeepsCause(t *testing.T) {
	task := db.Task{Code: ptr("T-INV-1"), Title: "Fix API. Restore delivery", WaitReason: ptr(awaitingRecovery)}
	for _, lang := range []string{"en", "ru"} {
		text := workStallCardText(workStallEvidence{Kind: "blocked", Blocker: nothingDelivered}, task, lang)
		if got := telegramCardSummary(text, true); !strings.Contains(got, awaitingRecovery) {
			t.Errorf("%s summary = %q", lang, got)
		}
	}
}
