package main

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement: task-lifecycle.md Scheduled start: a task with notBefore is not startable and not a stall before that
// time, shows "scheduled until <time> UTC", starts when the time has passed, and task_update reschedules or clears
// it. Risk: a measuring task starts at once, or a waiting task raises a Problem while it waits.
func TestTaskNotBefore(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const project = "desiign"
	future := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Minute)
	var task contract.TaskDetail
	e.opInto(t, "task_create", map[string]any{"title": "measure later", "projectId": project, "notBefore": future.Format(time.RFC3339)}, h, &task)
	want := "scheduled until " + future.Format("2006-01-02 15:04") + " UTC"
	if deref(task.WaitReason) != want || deref(task.NotBefore) == "" || task.State != "queued" {
		t.Fatalf("create: %v %v %v", task.State, task.WaitReason, task.NotBefore)
	}
	startable := func() bool {
		t.Helper()
		var rows []db.DispStartableTasksRow
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			var err error
			rows, err = q.db().DispStartableTasks(q.ctx(), db.DispStartableTasksParams{TaskID: &task.Id})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return len(rows) == 1
	}
	if startable() {
		t.Fatal("a task scheduled ahead is startable")
	}
	var page contract.TaskPageReply
	e.opInto(t, "task_page", map[string]any{"filter": map[string]any{"state": []string{"queued"}}}, h, &page)
	found := false
	for _, r := range page.Tasks {
		if r.Id == task.Id {
			found = true
			if deref(r.WaitReason) != want {
				t.Fatalf("task_page waitReason %v, want %q", r.WaitReason, want)
			}
		}
	}
	if !found {
		t.Fatal("task_page lacks the scheduled task")
	}

	var cleared contract.TaskDetail
	e.opInto(t, "task_update", map[string]any{"taskId": task.Id, "notBefore": ""}, h, &cleared)
	if cleared.NotBefore != nil || deref(cleared.WaitReason) == want || !startable() {
		t.Fatalf("cleared: %v %v startable %v", cleared.NotBefore, cleared.WaitReason, startable())
	}
	past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	e.opInto(t, "task_update", map[string]any{"taskId": task.Id, "notBefore": past}, h, &cleared)
	if !startable() || deref(cleared.WaitReason) != "" {
		t.Fatalf("due task: %v startable %v", cleared.WaitReason, startable())
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/task_update", map[string]any{"taskId": task.Id, "notBefore": "tomorrow"}, h); code != 400 {
		t.Fatalf("invalid notBefore: %d", code)
	}
}

// Requirement: a waiting task (for example one with a recovery Problem) can be held and rescheduled; a task still
// scheduled ahead raises no work stall. Risk: task_hold answers 409 "Task waiting cannot hold", or a stall opens
// for a task that waits for its window.
func TestTaskWaitingHoldAndReschedule(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	var task contract.TaskDetail
	e.opInto(t, "task_create", map[string]any{"title": "waiting measure"}, h, &task)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason='awaiting delivery proof (project delivery observer)' WHERE id=$1`, task.Id)
	lifecycleSQL(t, e, `UPDATE task SET state_at=now()-interval '3 days' WHERE id=$1`, task.Id)

	signals := func() int {
		t.Helper()
		var rows []db.TaskStallSignalsRow
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			var err error
			rows, err = q.db().TaskStallSignals(q.ctx(), db.TaskStallSignalsParams{TaskID: &task.Id,
				NowAt: pgTime(ptr(time.Now())), Started: pgTime(ptr(time.Now().Add(-time.Hour))), DeliveryProofSecs: 60})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	if signals() != 1 {
		t.Fatal("control: a task waiting for delivery proof raises no stall")
	}
	future := time.Now().UTC().Add(7 * 24 * time.Hour).Format(time.RFC3339)
	var rescheduled contract.TaskDetail
	e.opInto(t, "task_update", map[string]any{"taskId": task.Id, "notBefore": future}, h, &rescheduled)
	if rescheduled.State != "waiting" || len(deref(rescheduled.WaitReason)) < 16 || deref(rescheduled.WaitReason)[:15] != "scheduled until" {
		t.Fatalf("reschedule: %v %v", rescheduled.State, rescheduled.WaitReason)
	}
	if n := signals(); n != 0 {
		t.Fatalf("%d stall signals for a scheduled task", n)
	}

	var held contract.TaskDetail
	e.opInto(t, "task_hold", map[string]any{"taskId": task.Id}, h, &held)
	if held.State != "paused" || deref(held.PauseReason) != "held" {
		t.Fatalf("hold of a waiting task: %v %v", held.State, held.PauseReason)
	}
	var released contract.TaskDetail
	e.opInto(t, "task_release", map[string]any{"taskId": task.Id}, h, &released)
	if released.State != "waiting" {
		t.Fatalf("release of a held waiting task: %v", released.State)
	}
}

// Requirement: a task scheduled ahead is not recovered, not audited as idle and not named "Moving" before its time.
// Risk: the lifecycle wake that task_update queues restarts a stopped turn early, or the idle audit raises a Problem.
func TestTaskNotBeforeBlocksRecoveryAndIdleAudit(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "running")
	lifecycleSQL(t, e, "UPDATE task SET project_id='hello-world' WHERE id=$1", taskID)
	lifecycleSQL(t, e, "UPDATE session SET project_id='hello-world' WHERE id=$1", sid)
	lifecycleSQL(t, e, "UPDATE execution SET project_id='hello-world',state='cancelled',observation='confirmed' WHERE id=$1", run)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2,not_before=now()+interval '1 day' WHERE id=$1`, taskID, awaitingRecovery)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, taskID) }); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	var turns int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM task_recovery WHERE task_id=$1 AND turns>0`, taskID).Scan(&turns); err != nil || turns != 0 {
		t.Fatalf("a recovery turn started before notBefore: %d %v", turns, err)
	}
	idle := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,not_before) VALUES($1,'idle scheduled','hello-world','queued',now()+interval '1 day')`, idle)
	due := func() int {
		var ids []string
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			var err error
			ids, err = q.db().TaskLivenessDue(q.ctx(), db.TaskLivenessDueParams{IdleBefore: pgTime(ptr(time.Now().Add(time.Hour))), TaskID: &idle})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return len(ids)
	}
	if due() != 0 {
		t.Fatal("idle audit selects a scheduled task")
	}
	lifecycleSQL(t, e, `UPDATE task SET not_before=NULL WHERE id=$1`, idle)
	if due() != 1 {
		t.Fatal("control: the idle audit does not select the unscheduled task")
	}
	var out *contract.TaskOutcomeFacts
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		out = projectTaskOutcome(task, "not_delivered", false, taskProofObservation{})
		return err
	}); err != nil || out == nil || len(deref(out.Reason)) < 15 || deref(out.Reason)[:15] != "scheduled until" {
		t.Fatalf("outcome reason: %+v %v", out, err)
	}
}

// Requirement: changing notBefore brings a Problem continuation deferred to the old time forward, and an exhausted
// wake does not raise a Problem before the time. Risk: a cleared schedule leaves the continuation queued for days.
func TestTaskNotBeforeRescheduleWakesProblemContinuation(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	var task contract.TaskDetail
	e.opInto(t, "task_create", map[string]any{"title": "deferred continuation"}, h, &task)
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,next_attempt_at) VALUES('problem-task:p:1:'||$1,'problem-task','p',$1,now()+interval '1 day')`, task.Id)
	e.opInto(t, "task_update", map[string]any{"taskId": task.Id, "notBefore": ""}, h, &task)
	var due bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT next_attempt_at<=now() FROM task_wake WHERE id='problem-task:p:1:'||$1`, task.Id).Scan(&due); err != nil || !due {
		t.Fatalf("deferred Problem continuation not brought forward: %v %v", due, err)
	}
}

// Requirement: T-CBZ-205's shape: a measurement task waiting in recovery with an open Problem waits for its window.
// Before notBefore its Problem continuation and an exhausted lifecycle wake defer to the time without a message, a
// recovery turn or a new Problem, recovery retry is refused, and the task can be held and released; the dispatch
// sweep does not spin on it. Risk: the task burns runs or raises Problems during a 7-day window.
func TestTaskNotBeforeMeasurementWindow(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	taskID, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "running")
	lifecycleSQL(t, e, "UPDATE task SET project_id='hello-world' WHERE id=$1", taskID)
	lifecycleSQL(t, e, "UPDATE session SET project_id='hello-world' WHERE id=$1", sid)
	lifecycleSQL(t, e, "UPDATE execution SET project_id='hello-world',state='failed',observation='confirmed',ended_at=now() WHERE id=$1", run)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2,not_before=date_trunc('minute',now())+interval '7 days' WHERE id=$1`, taskID, awaitingRecovery)
	var notBefore time.Time
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT not_before FROM task WHERE id=$1`, taskID).Scan(&notBefore); err != nil {
		t.Fatal(err)
	}
	write := func(fn func(q *Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	write(func(q *Request) error {
		return problemRaise(q, "direct", Problem{Cause: "measure-window-blocker", ProjectID: "hello-world", Text: "Archive F not yet measured"})
	})
	var p db.Problem
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
		p, err = q.db().ProblemOpenGet(q.ctx(), "measure-window-blocker")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	wakeID := "problem-task:" + p.ID + ":0:" + taskID
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,next_attempt_at) VALUES($1,'problem-task',$2,$3,now())`, wakeID, p.ID, taskID)
	wakeState := func(id string) (disposition string, next time.Time, messages int) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(w.disposition,''),w.next_attempt_at,
			(SELECT count(*) FROM message m WHERE m.request_id=w.id) FROM task_wake w WHERE w.id=$1`, id).Scan(&disposition, &next, &messages); err != nil {
			t.Fatal(err)
		}
		return
	}
	runLifecycleWake(t, e, wakeID, time.Now().Add(time.Second))
	if d, next, n := wakeState(wakeID); d != "" || !next.Equal(notBefore) || n != 0 {
		t.Fatalf("Problem continuation before notBefore: disposition %q next %v (want %v) messages %d", d, next, notBefore, n)
	}

	// An exhausted lifecycle wake waits for the time instead of raising wake_failed.
	write(func(q *Request) error { return wakeTask(q, taskID) })
	lifecycleSQL(t, e, `UPDATE task_wake SET attempts=$2 WHERE id=$1`, "task:"+taskID, kitFailingAttempts())
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	wakeFailed := func() bool {
		var open bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS(SELECT 1 FROM problem WHERE cause=$1 AND state='open')`,
			taskRecoveryCause(taskID, "wake_failed")).Scan(&open); err != nil {
			t.Fatal(err)
		}
		return open
	}
	if d, next, _ := wakeState("task:" + taskID); wakeFailed() || d != "" || !next.Equal(notBefore) {
		t.Fatalf("exhausted wake before notBefore: wake_failed %v disposition %q next %v", wakeFailed(), d, next)
	}

	// A recovery retry is refused before the time; without a schedule the refusal is gone.
	retry := func() error {
		var err error
		write(func(q *Request) error {
			task, lerr := taskLoad(q, taskID)
			if lerr != nil {
				return lerr
			}
			latest, _ := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &taskID})
			err = recoveryControlReady(q, task, latest, "run_failed", "retry", false, false)
			return nil
		})
		return err
	}
	var refusal *HTTPError
	if err := retry(); !errors.As(err, &refusal) || refusal.Code != 409 || !strings.Contains(refusal.Msg, "scheduled until") {
		t.Fatalf("recovery retry before notBefore: %v", err)
	}

	// The waiting task with its open Problem can be held and released.
	var held contract.TaskDetail
	e.opInto(t, "task_hold", map[string]any{"taskId": taskID}, h, &held)
	if held.State != "paused" {
		t.Fatalf("hold of a waiting task in recovery: %v", held.State)
	}
	var released contract.TaskDetail
	e.opInto(t, "task_release", map[string]any{"taskId": taskID}, h, &released)
	if released.State != "waiting" || !strings.HasPrefix(deref(released.WaitReason), "scheduled until") {
		t.Fatalf("release: %v %v", released.State, released.WaitReason)
	}

	// Controls: the same task without a schedule is retried and its exhausted wake raises wake_failed.
	lifecycleSQL(t, e, `UPDATE task SET not_before=NULL WHERE id=$1`, taskID)
	if err := retry(); errors.As(err, &refusal) && strings.Contains(refusal.Msg, "scheduled until") {
		t.Fatalf("control: retry refused without a schedule: %v", err)
	}
	lifecycleSQL(t, e, `UPDATE task_wake SET attempts=$2,next_attempt_at=now() WHERE id=$1`, "task:"+taskID, kitFailingAttempts())
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	if !wakeFailed() {
		t.Fatal("control: an exhausted wake of an unscheduled task raises no wake_failed Problem")
	}
}

// Requirement: a queued task scheduled ahead does not keep the dispatch fallback sweeping; once due it does.
// Risk: every 5-second fallback pass sweeps for a week, or a due task waits for an unrelated wake.
func TestTaskNotBeforeDispatchSweep(t *testing.T) {
	e := openTestCoordinator(t, false)
	needs := func() bool {
		t.Helper()
		var v bool
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
			v, err = q.db().DispNeedsSweep(q.ctx(), "^$never")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if needs() {
		t.Skip("the fixture already needs a sweep")
	}
	id := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,not_before) VALUES($1,'sweep scheduled','hello-world','queued',now()+interval '1 day')`, id)
	if needs() {
		t.Fatal("a task scheduled ahead needs a dispatch sweep")
	}
	lifecycleSQL(t, e, `UPDATE task SET not_before=now()-interval '1 minute' WHERE id=$1`, id)
	if !needs() {
		t.Fatal("a due scheduled task needs no dispatch sweep")
	}
}

// Requirement: one scheduled predicate (task-lifecycle.md Scheduled start): every query uses task_scheduled and Go
// uses scheduledAhead, so no start, wake, audit or display path compares notBefore on its own.
// Risk: a path drifts to its own comparison (or none) and starts or flags a scheduled task.
func TestTaskScheduledOnePredicate(t *testing.T) {
	inline := regexp.MustCompile(`(?i)not_before\s*(<|>|=\s*now|is\s+(not\s+)?null)`)
	files, _ := filepath.Glob("queries/*.sql")
	files = append(files, "sql_builder.go")
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if m := inline.Find(b); m != nil {
			t.Errorf("%s compares not_before inline (%q); use task_scheduled", f, m)
		}
	}
	goFiles, _ := filepath.Glob("*.go")
	cmp := regexp.MustCompile(`NotBefore\.(After|Before|Compare|Equal)\(`)
	for _, f := range goFiles {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		for _, m := range cmp.FindAllIndex(b, -1) {
			if f != "tasks.go" || !strings.Contains(string(b[max(0, m[0]-200):m[0]]), "func scheduledAhead(") {
				t.Errorf("%s compares NotBefore outside scheduledAhead", f)
			}
		}
	}
	queries := map[string][]string{
		"queries/dispatch.sql":       {"DispStartableTasks", "DispNeedsSweep"},
		"queries/task_lifecycle.sql": {"TaskLivenessDue", "DesignPicturesWaits"},
		"queries/task_stalls.sql":    {"TaskStallSignals", "SystemWorkStall", "WorkStallsView", "WorkStallRecoveryRows"},
	}
	for f, names := range queries {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			_, body, _ := strings.Cut(string(b), "-- name: "+name+" ")
			body, _, _ = strings.Cut(body, "-- name: ")
			if !strings.Contains(body, "task_scheduled(t.state, t.not_before,") {
				t.Errorf("%s does not use task_scheduled", name)
			}
		}
	}
	if !strings.Contains(sqlScheduledWait, "task_scheduled(t.state, t.not_before, now())") {
		t.Error("sqlScheduledWait does not use task_scheduled")
	}
}

// Requirement: T-CBZ-205's live shape. A waiting task "awaiting recovery" with a spent recovery lease, a failed last
// run and an open recovery_exhausted Problem is rescheduled with task_update notBefore: its lease is renewed from
// the new time and its recovery Problem closes; before the time its wake starts nothing; when the time has passed
// the wake starts a real recovery turn. Risk: the wake settles "recovery lease exhausted" with no run.
func TestTaskNotBeforeRescheduledRecoveryRunsWhenDue(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	taskID, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "failed")
	lifecycleSQL(t, e, "UPDATE task SET project_id='hello-world' WHERE id=$1", taskID)
	lifecycleSQL(t, e, "UPDATE session SET project_id='hello-world' WHERE id=$1", sid)
	lifecycleSQL(t, e, "UPDATE execution SET project_id='hello-world',ended_at=now()-interval '3 hours' WHERE id=$1", run)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2,state_at=now()-interval '3 hours' WHERE id=$1`, taskID, awaitingRecovery)
	lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,generation,turns,execution_id,progress,explicit_retry)
		VALUES($1,'hello-world',now()-interval '1 hour',1,1,$2,'{}',false)`, taskID, run)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		return taskRecoveryProblem(q, task, run, sid, "The recovery lease is exhausted.", recoveryExhaustedStall)
	}); err != nil {
		t.Fatal(err)
	}
	problemOpen := func() bool {
		var open bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS(SELECT 1 FROM problem WHERE cause=$1 AND state='open')`,
			taskRecoveryCause(taskID, recoveryExhaustedStall)).Scan(&open); err != nil {
			t.Fatal(err)
		}
		return open
	}
	runs := func() (n int) {
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE task_id=$1 AND kind='agent_run'`, taskID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if !problemOpen() {
		t.Fatal("fixture: no open recovery_exhausted Problem")
	}
	future := time.Now().UTC().Add(7 * 24 * time.Hour).Truncate(time.Minute)
	var detail contract.TaskDetail
	e.opInto(t, "task_update", map[string]any{"taskId": taskID, "notBefore": future.Format(time.RFC3339)}, h, &detail)
	var turns int
	var deadline time.Time
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT turns,deadline FROM task_recovery WHERE task_id=$1`, taskID).Scan(&turns, &deadline); err != nil {
		t.Fatal(err)
	}
	if problemOpen() || turns != 0 || !deadline.Equal(future.Add(recoveryWindow)) {
		t.Fatalf("reschedule: problem open %v, turns %d, deadline %v (want %v)", problemOpen(), turns, deadline, future.Add(recoveryWindow))
	}
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	if n := runs(); n != 1 {
		t.Fatalf("a run started before notBefore: %d runs", n)
	}
	// The time passes.
	lifecycleSQL(t, e, `UPDATE task SET not_before=now()-interval '1 second' WHERE id=$1`, taskID)
	lifecycleSQL(t, e, `UPDATE task_wake SET next_attempt_at=now()-interval '1 day' WHERE id=$1`, "task:"+taskID)
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	var disposition string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, "task:"+taskID).Scan(&disposition); err != nil {
		t.Fatal(err)
	}
	if n := runs(); n != 2 || disposition != "scheduled start" {
		t.Fatalf("no run when due: %d runs, disposition %q", n, disposition)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, taskID) }); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE task_wake SET next_attempt_at=now()-interval '1 day' WHERE id=$1`, "task:"+taskID)
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	if n := runs(); n != 2 {
		t.Fatalf("a second scheduled start: %d runs", n)
	}
}

// Requirement: the system stall check skips a task scheduled ahead. Risk: an hour-old queued task waiting for its
// window raises the system work stall.
func TestTaskNotBeforeSystemWorkStall(t *testing.T) {
	e := openTestCoordinator(t, false)
	id := newID()
	lifecycleSQL(t, e, `UPDATE task SET tombstoned_at=now()`)
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,state_at,not_before) VALUES($1,'system scheduled','hello-world','queued',now()-interval '2 hours',now()+interval '1 day')`, id)
	stalled := func() bool {
		var v bool
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
			v, err = q.db().SystemWorkStall(q.ctx(), pgTime(ptr(time.Now().Add(-time.Hour))))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if stalled() {
		t.Fatal("a task scheduled ahead raises the system work stall")
	}
	lifecycleSQL(t, e, `UPDATE task SET not_before=NULL WHERE id=$1`, id)
	if !stalled() {
		t.Fatal("control: an unscheduled hour-old queued task raises no system work stall")
	}
}

// Requirement: a new notBefore is new progress for the stall retry signature, so a rescheduled task is retried once
// when due. Risk: "The same blocker was already retried" refuses the task after its window opens.
func TestTaskNotBeforeRetrySignature(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "failed")
	lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_build_object('report',jsonb_build_object('outcome','blocked','summary','blocked'::text)) WHERE id=$1`, run)
	key := workStallKey{TaskID: taskID, ExecutionID: run, Kind: "blocked", Blocker: "connection"}
	sign := func() (string, error) {
		var sig string
		var err error
		if werr := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			task, lerr := taskLoad(q, taskID)
			if lerr != nil {
				return lerr
			}
			latest, _ := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &taskID})
			sig, err = stallRetrySignature(q, task, key, latest, "retry")
			if err == nil {
				return recordStallRetry(q, task, "retry", sig)
			}
			return nil
		}); werr != nil {
			t.Fatal(werr)
		}
		return sig, err
	}
	first, err := sign()
	if err != nil || first == "" {
		t.Fatalf("first signature: %q %v", first, err)
	}
	if _, err := sign(); err == nil {
		t.Fatal("control: the same blocker retried twice")
	}
	lifecycleSQL(t, e, `UPDATE task SET not_before=now()-interval '1 minute' WHERE id=$1`, taskID)
	if second, err := sign(); err != nil || second == first {
		t.Fatalf("a rescheduled task is refused as the same blocker: %q %v", second, err)
	}
}

// Requirement: a task waiting for its review replan cannot be held, while any other waiting task can.
func TestTaskHoldRefusesReviewReplan(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	var task contract.TaskDetail
	e.opInto(t, "task_create", map[string]any{"title": "replan wait"}, h, &task)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason=$2 WHERE id=$1`, task.Id, awaitingReviewReplan)
	if code, body := e.callJSON(t, "POST", "/api/ops/task_hold", map[string]any{"taskId": task.Id}, h); code != 409 {
		t.Fatalf("hold of a task waiting for its review replan: %d %s", code, body)
	}
}

// Requirement: an automatic continuation (submitTaskContinuation, used by delivery, review and live-check
// recovery) does not start a turn for a task scheduled ahead. Risk: a side path runs the task before its window.
func TestTaskNotBeforeBlocksContinuation(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2,not_before=now()+interval '1 day' WHERE id=$1`, taskID, awaitingRecovery)
	submit := func() *agentExecution {
		var got *agentExecution
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			s, err := sessionLocked(q, sid)
			if err != nil {
				return err
			}
			got, err = submitTaskContinuation(q, &s, "scheduled-continuation:"+newID(), "continue")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if submit() != nil {
		t.Fatal("a continuation started before notBefore")
	}
	lifecycleSQL(t, e, `UPDATE task SET not_before=NULL WHERE id=$1`, taskID)
	if submit() == nil {
		t.Fatal("control: no continuation for the unscheduled task")
	}
}
