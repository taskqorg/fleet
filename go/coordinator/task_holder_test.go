package main

import (
	"testing"

	"fleet/contract"
)

// Requirement: a held task records who held it (fleet-pm-agent.md §4): a held create and task_hold set the holder,
// task_get and task_page return it, and release clears it with the held reason. Risk: the row names no holder, or a
// released task keeps a stale one.
func TestTaskHolder(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	var created contract.TaskDetail
	e.opInto(t, "task_create", map[string]any{"title": "held at create", "held": true}, h, &created)
	if deref(created.PauseReason) != "held" || deref(created.HeldBy) == "" || deref(created.HeldByName) == "" {
		t.Fatalf("held create: %v %v %v", created.PauseReason, created.HeldBy, created.HeldByName)
	}

	var task contract.TaskDetail
	e.opInto(t, "task_create", map[string]any{"title": "held later"}, h, &task)
	if task.HeldBy != nil {
		t.Fatalf("queued task has a holder: %v", *task.HeldBy)
	}
	var held contract.TaskDetail
	e.opInto(t, "task_hold", map[string]any{"taskId": task.Id}, h, &held)
	if deref(held.HeldBy) != deref(created.HeldBy) || deref(held.HeldByName) != deref(created.HeldByName) {
		t.Fatalf("task_hold: %v %v, want %v %v", held.HeldBy, held.HeldByName, created.HeldBy, created.HeldByName)
	}
	var page contract.TaskPageReply
	e.opInto(t, "task_page", map[string]any{"filter": map[string]any{"state": []string{"held"}}}, h, &page)
	if len(page.Tasks) != 2 || deref(page.Tasks[0].HeldByName) != deref(created.HeldByName) || deref(page.Tasks[1].HeldByName) != deref(created.HeldByName) {
		t.Fatalf("task_page held rows: %+v", page.Tasks)
	}

	var released contract.TaskDetail
	e.opInto(t, "task_release", map[string]any{"taskId": task.Id}, h, &released)
	if released.PauseReason != nil || released.HeldBy != nil || released.HeldByName != nil {
		t.Fatalf("release keeps the holder: %v %v %v", released.PauseReason, released.HeldBy, released.HeldByName)
	}
}

// Requirement: fleet-pm-agent.md §4 "fplan": a task held with reason fplan reports holdReason, task_release by a
// a person without control is refused, an operator with control releases it, and an unknown reason is 400.
// Risk: the agreement-round hold mixes with ordinary holds or a non-owner releases it.
func TestTaskHoldReasonFplan(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	var created contract.TaskDetail
	e.opInto(t, "task_create", map[string]any{"title": "round at create", "held": true, "holdReason": "fplan"}, h, &created)
	if deref(created.HoldReason) != "fplan" || deref(created.PauseReason) != "held" {
		t.Fatalf("create: holdReason %v pauseReason %v", created.HoldReason, created.PauseReason)
	}
	var plain contract.TaskDetail
	e.opInto(t, "task_create", map[string]any{"title": "ordinary hold", "held": true}, h, &plain)
	if plain.HoldReason != nil {
		t.Fatalf("ordinary hold has reason %v", *plain.HoldReason)
	}
	var queued contract.TaskDetail
	e.opInto(t, "task_create", map[string]any{"title": "hold later"}, h, &queued)
	var held contract.TaskDetail
	e.opInto(t, "task_hold", map[string]any{"taskId": queued.Id, "reason": "fplan"}, h, &held)
	if deref(held.HoldReason) != "fplan" {
		t.Fatalf("task_hold reason: %v", held.HoldReason)
	}
	var page contract.TaskPageReply
	e.opInto(t, "task_page", map[string]any{"filter": map[string]any{"state": []string{"held"}}}, h, &page)
	n := 0
	for _, r := range page.Tasks {
		if deref(r.HoldReason) == "fplan" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("task_page rows with fplan: %d, want 2", n)
	}

	// A person without control gets the usual refusal; an operator who can control the task releases the hold.
	stranger := e.ownerHeaders()
	stranger["X-Fleet-Person"] = "stranger@nowhere.test"
	status, body := e.callJSON(t, "POST", "/api/ops/task_release", doc{"taskId": created.Id}, stranger)
	if status != 403 && status != 404 {
		t.Fatalf("release without control: %d %v", status, body)
	}
	member := e.ownerHeaders()
	member["X-Fleet-Person"] = "agents@trial.test"
	var byOperator contract.TaskDetail
	e.opInto(t, "task_release", map[string]any{"taskId": created.Id}, member, &byOperator)
	if byOperator.HoldReason != nil || byOperator.PauseReason != nil {
		t.Fatalf("operator release keeps the reason: %v %v", byOperator.HoldReason, byOperator.PauseReason)
	}
	e.opInto(t, "task_hold", map[string]any{"taskId": created.Id, "reason": "fplan"}, h, &held)
	var plainReleased contract.TaskDetail
	e.opInto(t, "task_release", map[string]any{"taskId": plain.Id}, h, &plainReleased)
	var released contract.TaskDetail
	e.opInto(t, "task_release", map[string]any{"taskId": created.Id}, h, &released)
	if released.HoldReason != nil || released.PauseReason != nil {
		t.Fatalf("release keeps the reason: %v %v", released.HoldReason, released.PauseReason)
	}
	status, _ = e.callJSON(t, "POST", "/api/ops/task_hold", doc{"taskId": created.Id, "reason": "later"}, h)
	if status != 400 {
		t.Fatalf("unknown reason status %d, want 400", status)
	}
}
