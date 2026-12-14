package main

import (
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
)

// startReplanForDeadline seeds two failed review rounds and runs the task wake
// until the replan execution is admitted. It answers the task and its plan.
func startReplanForDeadline(t *testing.T, e *testCoordEnv) (string, reviewReplan) {
	t.Helper()
	seedFleetReviewProject(t, e)
	seedReplanStore(t, e)
	return admitReplanForDeadline(t, e)
}

func admitReplanForDeadline(t *testing.T, e *testCoordEnv) (string, reviewReplan) {
	t.Helper()
	taskID, writer, executionID := seedWriterTask(t, e, "Narrow the delivery work",
		"Expected outcome:\nReturn a delivery receipt.\n\nAcceptance checks:\nRead task status.")
	now := time.Now().UTC()
	for i := range 2 {
		head := strings.Repeat("a", 40)
		review, _ := seedReviewRound(t, e, taskID, writer, executionID, head, reviewFail,
			"An in-scope defect", now.Add(time.Duration(i-5)*time.Minute), false)
		seedReviewText(t, e, review, "head_sha: "+head+"\n## Verdict\nFail: an in-scope defect\n\n"+
			"F1 [brief-design] docs/contracts/task-lifecycle.md#delivery-and-proof-states: The premise needs a design.\n")
	}
	status, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{
		"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false,
		"requestId": newID(), "callerSessionId": writer, "callerExecutionId": executionID,
	}, e.ownerHeaders())
	if status != 409 {
		t.Fatalf("review admission = %d %v", status, body)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', observation='confirmed', ended_at=now() WHERE id=$1`, executionID)
	if got := replanDeadlineStep(t, e, taskID, time.Now().UTC()); got != "" {
		t.Fatalf("start replan step = %q", got)
	}
	return taskID, replanDeadlinePlan(t, e, taskID)
}

func placeReplanForDeadline(t *testing.T, e *testCoordEnv, plan reviewReplan, host, account string) {
	t.Helper()
	lifecycleSQL(t, e, "UPDATE execution SET host_id=$2 WHERE id=$1", plan.ExecutionID, host)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out,payload)
		VALUES($1,$2,$3,$4,'start','pending',false,'{}')`, newID(), plan.ExecutionID, plan.SessionID, host)
	bindStartAccount(t, e, plan.ExecutionID, account)
}

func TestReviewReplanAccountContentionAndDeadline(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	seedReplanStore(t, e)
	const host = "replan-account-host"
	e.registerHost(t, host)
	accounts := []string{newID(), newID()}
	for _, id := range accounts {
		lifecycleSQL(t, e, "INSERT INTO managed_account(id,holder,intake,payload) VALUES($1,$2,'active','{}')", id, testOwnerEmail)
	}
	// Replans share the selected account and have cancelled evidence parents.
	// A later command for a different contended account must not delay either.
	task, expired := admitReplanForDeadline(t, e)
	placeReplanForDeadline(t, e, expired, host, accounts[0])
	_, first := admitReplanForDeadline(t, e)
	placeReplanForDeadline(t, e, first, host, accounts[0])
	_, second := admitReplanForDeadline(t, e)
	placeReplanForDeadline(t, e, second, host, accounts[0])
	placeTasklessStart(t, e, host, accounts[1])

	release := holdStartAccount(t, e, accounts[0])
	releaseLater := holdStartAccount(t, e, accounts[1])
	commands, retry, err := e.app.pollReadyCommands(e.ctx, host, nil)
	if len(commands) != 0 || !retry || err != nil {
		t.Fatalf("blocked replans returned %d starts, retry=%v (%v)", len(commands), retry, err)
	}
	lifecycleSQL(t, e, `UPDATE problem SET data=data||jsonb_build_object('startedAt',$2::timestamptz) WHERE cause=$1`,
		reviewReplanCause(task), time.Now().Add(-recoveryWindow-time.Minute))
	release()
	commands, retry, err = e.app.pollReadyCommands(e.ctx, host, nil)
	if err != nil || !retry || len(commands) != 2 ||
		commands[0].ExecutionId() != first.ExecutionID || commands[1].ExecutionId() != second.ExecutionID {
		t.Fatalf("ready replans did not pass the still contended start or withheld replan: %v retry=%v (%v)", commands, retry, err)
	}
	releaseLater()
	if got := replanDeadlineStep(t, e, task, time.Now().UTC()); got != "review replan awaits restart" {
		t.Fatalf("expired replan = %q", got)
	}
	checkReplanAccountReason(t, e, task, accounts[0])
}

func TestReviewReplanDeadlineRecordsAccountBeforePoll(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, plan := startReplanForDeadline(t, e)
	const host = "replan-no-poll"
	e.registerHost(t, host)
	account := newID()
	lifecycleSQL(t, e, "INSERT INTO managed_account(id,holder,intake,payload) VALUES($1,$2,'active','{}')", account, testOwnerEmail)
	placeReplanForDeadline(t, e, plan, host, account)
	release := holdStartAccount(t, e, account)
	if got := replanDeadlineStep(t, e, task, plan.StartedAt.Add(recoveryWindow+time.Second)); got != "review replan awaits restart" {
		t.Fatalf("expired replan = %q", got)
	}
	release()
	checkReplanAccountReason(t, e, task, account)
}

func checkReplanAccountReason(t *testing.T, e *testCoordEnv, task, account string) {
	t.Helper()
	// The account lock is a technical blocker: retained for duty, no owner scope question.
	if n := replanOwnerCards(t, e, task); n != 0 {
		t.Fatalf("owner cards for an account lock = %d, want 0", n)
	}
	if got := replanDeadlinePlan(t, e, task); !strings.Contains(got.StartBlocker, (&handoutAccountLock{id: account}).Error()) {
		t.Fatalf("account lock reason not retained: %+v", got)
	}
}

func replanDeadlineStep(t *testing.T, e *testCoordEnv, taskID string, now time.Time) string {
	t.Helper()
	var result string
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		var err error
		result, _, err = decideTaskAction(q, now, db.TaskWake{SourceID: taskID})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return result
}

func replanDeadlinePlan(t *testing.T, e *testCoordEnv, taskID string) reviewReplan {
	t.Helper()
	var plan reviewReplan
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		_, r, err := reviewReplanLoad(q, taskID)
		plan = r
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if plan.ExecutionID == "" {
		t.Fatalf("replan did not admit an execution: %+v", plan)
	}
	return plan
}

func replanOwnerCards(t *testing.T, e *testCoordEnv, taskID string) int {
	t.Helper()
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question
		WHERE task_id=$1 AND state='open' AND data ? 'reviewConvergence'`, taskID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// P-2568: a replan run that never left preparing kept its unowned Problem
// working for hours. At the replan limit it now goes to the owner at once.
func TestReviewReplanPreparingAtLimitGoesToOwner(t *testing.T) {
	t.Run("unplaced", func(t *testing.T) { testReviewReplanPreparingAtLimit(t, false, false) })
	t.Run("pending start", func(t *testing.T) { testReviewReplanPreparingAtLimit(t, true, false) })
	t.Run("handed out", func(t *testing.T) { testReviewReplanPreparingAtLimit(t, true, true) })
}

func testReviewReplanPreparingAtLimit(t *testing.T, placed, handedOut bool) {
	t.Helper()
	e := openTestCoordinator(t, false)
	taskID, plan := startReplanForDeadline(t, e)
	if placed {
		host := "replan-prep-host"
		e.registerHost(t, host)
		lifecycleSQL(t, e, `UPDATE execution SET state='preparing', host_id=$2, data=data-'stopRequested' WHERE id=$1`, plan.ExecutionID, host)
		lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out,payload)
			VALUES($1,$2,$3,$4,'start','pending',$5,'{}')`, newID(), plan.ExecutionID, plan.SessionID, host, handedOut)
	}
	limit := plan.StartedAt.Add(recoveryWindow)
	if got := replanDeadlineStep(t, e, taskID, limit.Add(-time.Minute)); got != "" {
		t.Fatalf("before the limit = %q", got)
	}
	// The old coordinator settled the wake after requesting the stop.
	wakeID := "task:" + taskID
	lifecycleSQL(t, e, `UPDATE problem SET data=data||'{"timedOut":true}'::jsonb WHERE cause=$1`, reviewReplanCause(taskID))
	lifecycleSQL(t, e, `UPDATE task_wake SET disposition='review replan timed out, awaiting stop' WHERE id=$1`, wakeID)
	if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, wakeID, limit.Add(time.Minute))
	if n := replanOwnerCards(t, e, taskID); n != 1 {
		t.Fatalf("owner cards after a preparing replan expired = %d, want 1", n)
	}
	var state string
	var stop bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce((data->>'stopRequested')::boolean,false)
		FROM execution WHERE id=$1`, plan.ExecutionID).Scan(&state, &stop); err != nil {
		t.Fatal(err)
	}
	if handedOut && (state != "preparing" || stop) || !handedOut && (state != "cancelled" || !stop) {
		var commands string
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(string_agg(kind||':'||status||':'||handed_out,','),'')
			FROM command WHERE execution_id=$1`, plan.ExecutionID).Scan(&commands)
		t.Fatalf("handed_out=%v state=%s stop=%v commands=%s (%v)", handedOut, state, stop, commands, err)
	}
	if got := replanDeadlineStep(t, e, taskID, limit.Add(2*time.Minute)); got != "question" {
		t.Fatalf("after escalation the task waits on the owner card, got %q", got)
	}
	if n := replanOwnerCards(t, e, taskID); n != 1 {
		t.Fatalf("owner cards after a second pass = %d, want 1", n)
	}
}

// An overdue running replan goes to the owner after a grace period.
func TestReviewReplanRunningGoesToOwnerAfterGrace(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, plan := startReplanForDeadline(t, e)
	host := "replan-run-host"
	e.registerHost(t, host)
	lifecycleSQL(t, e, `UPDATE execution SET state='running', host_id=$2 WHERE id=$1`, plan.ExecutionID, host)
	limit := plan.StartedAt.Add(recoveryWindow)
	if got := replanDeadlineStep(t, e, taskID, limit.Add(time.Minute)); got != "review replan timed out, awaiting completion" {
		t.Fatalf("at the limit = %q", got)
	}
	if n := replanOwnerCards(t, e, taskID); n != 0 {
		t.Fatalf("owner cards during the grace period = %d, want 0", n)
	}
	if got := replanDeadlineStep(t, e, taskID, limit.Add(2*time.Minute)); got != "review replan timed out, awaiting completion" {
		t.Fatalf("inside the grace period = %q", got)
	}
	if got := replanDeadlineStep(t, e, taskID, limit.Add(reviewReplanStopGrace+time.Minute)); got != "review replan timed out" {
		t.Fatalf("after the grace period = %q", got)
	}
	if n := replanOwnerCards(t, e, taskID); n != 1 {
		t.Fatalf("owner cards after the grace period = %d, want 1", n)
	}
	var state string
	var stop bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce((data->>'stopRequested')::boolean,false)
		FROM execution WHERE id=$1`, plan.ExecutionID).Scan(&state, &stop); err != nil || state != "running" || stop {
		t.Fatalf("replan state = %q stop requested = %v (%v)", state, stop, err)
	}
}

// A known placement refusal on a replan that never started is technical: the
// owner gets no scope question and duty gets the restart route.
func TestReviewReplanPlacementRefusalKeepsTechnicalRoute(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, plan := startReplanForDeadline(t, e)
	lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"dispatchPlacementWait":{"code":"host-offline","detail":"No host matches the antigravity parent"}}'::jsonb WHERE id=$1`, plan.ExecutionID)
	limit := plan.StartedAt.Add(recoveryWindow)
	if got := replanDeadlineStep(t, e, taskID, limit.Add(time.Minute)); got != "review replan awaits restart" {
		t.Fatalf("at the limit = %q", got)
	}
	if n := replanOwnerCards(t, e, taskID); n != 0 {
		t.Fatalf("owner cards for a placement blocker = %d, want 0", n)
	}
	if got := replanDeadlinePlan(t, e, taskID); !strings.Contains(got.StartBlocker, "No host matches") {
		t.Fatalf("blocker not retained: %+v", got)
	}
	replanDeadlineStep(t, e, taskID, limit.Add(2*time.Minute))
	if got := replanDeadlinePlan(t, e, taskID); got.RestartState != replanRestartAvailable || got.Escalated {
		t.Fatalf("restart route not offered: %+v", got)
	}
	if n := replanOwnerCards(t, e, taskID); n != 0 {
		t.Fatalf("owner cards after restart offer = %d, want 0", n)
	}
}

// A recorded wait detail (for example a missing capability) is technical too.
func TestReviewReplanWaitDetailKeepsTechnicalRoute(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, plan := startReplanForDeadline(t, e)
	lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"waitDetail":"The host lacks executor capability start-access-v1."}'::jsonb WHERE id=$1`, plan.ExecutionID)
	if got := replanDeadlineStep(t, e, taskID, plan.StartedAt.Add(recoveryWindow+time.Minute)); got != "review replan awaits restart" {
		t.Fatalf("at the limit = %q", got)
	}
	if n := replanOwnerCards(t, e, taskID); n != 0 {
		t.Fatalf("owner cards = %d, want 0", n)
	}
	if got := replanDeadlinePlan(t, e, taskID); !strings.Contains(got.StartBlocker, "start-access-v1") {
		t.Fatalf("blocker not retained: %+v", got)
	}
}

// A permission refusal is an authority matter and goes to the owner, even when
// an earlier placement wait is still recorded.
func TestReviewReplanPermissionWaitStaysWithOwner(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, plan := startReplanForDeadline(t, e)
	lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"waitReason":"permission","waitDetail":"The director lost project write access.","dispatchPlacementWait":{"code":"host_offline","detail":"hosts are full"}}'::jsonb WHERE id=$1`, plan.ExecutionID)
	replanDeadlineStep(t, e, taskID, plan.StartedAt.Add(recoveryWindow+time.Minute))
	if n := replanOwnerCards(t, e, taskID); n != 1 {
		t.Fatalf("owner cards for a permission refusal = %d, want 1", n)
	}
}
