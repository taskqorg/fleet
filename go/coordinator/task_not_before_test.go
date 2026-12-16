package main

import (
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
