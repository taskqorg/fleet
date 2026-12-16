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
