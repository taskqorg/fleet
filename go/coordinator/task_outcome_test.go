package main

import (
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestTaskOutcome(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		state                   db.TaskState
		delivery                string
		accepted, verified, ask bool
		gap                     string
		active                  int64
		wantState, wantProof    string
	}{
		{name: "working", state: "in_progress", delivery: "not_delivered", active: 1, wantState: "moving", wantProof: "not_yet_proven"},
		{name: "dependency", state: "waiting", delivery: "not_delivered", wantState: "moving", wantProof: "not_yet_proven"},
		{name: "human question", state: "waiting", delivery: "not_delivered", ask: true, wantState: "waiting_for_you", wantProof: "not_yet_proven"},
		{name: "paused with active run", state: "paused", delivery: "not_delivered", active: 1, wantState: "waiting_for_you", wantProof: "not_yet_proven"},
		{name: "failed without change", state: "failed", delivery: "not_delivered", wantState: "lost", wantProof: "not_yet_proven"},
		{name: "merged before failure", state: "failed", delivery: "merged", wantState: "delivered", wantProof: "not_yet_proven"},
		{name: "accepted without forge", state: "completed", delivery: "not_delivered", accepted: true, wantState: "delivered", wantProof: "proven"},
		{name: "installed with gap", state: "completed", delivery: "installed", accepted: true, gap: "fixture missing", wantState: "delivered", wantProof: "cannot_be_proven"},
		{name: "later check pays debt", state: "completed", delivery: "installed", accepted: true, gap: "fixture missing", verified: true, wantState: "delivered", wantProof: "proven"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := taskOutcome(tc.state, tc.delivery, tc.accepted, tc.verified, tc.ask, tc.gap, tc.active)
			if got.State != tc.wantState || got.Proof != tc.wantProof || got.ActiveRuns != tc.active || got.Delivery != tc.delivery {
				t.Fatalf("unexpected outcome facts: %+v", got)
			}
			if (got.ProofReason != nil) != (tc.wantProof == "cannot_be_proven") ||
				got.ProofReason != nil && *got.ProofReason != tc.gap {
				t.Fatalf("unexpected proof reason: %q", deref(got.ProofReason))
			}
		})
	}
}

func TestHistoricalDeliveryTransition(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Invented historical delivery"}, e.ownerHeaders(), &task)
	pr := installedRecoveryTestPR("invented-session", time.Now().UTC().Truncate(time.Second).Add(-time.Hour))
	lifecycleSQL(t, e, `UPDATE task SET state='failed',result_destination=$2 WHERE id=$1`, task.Id, pr.URL)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		row, err := taskLoad(q, task.Id)
		if err != nil {
			return err
		}
		if err := q.db().DeliveryReleasePut(q.ctx(), db.DeliveryReleasePutParams{
			ID: pr.Release, ProjectID: project, Tag: pr.Release,
			Payload: jsonBytes(contract.DeliveryRelease{Tag: pr.Release, Target: pr.ReleaseTarget,
				Installed: map[string]string{"coordinator": pr.DeliveredAt}}),
		}); err != nil {
			return err
		}
		return retainTaskDelivery(q, row, pr)
	}); err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &task)
	if task.State != "failed" || task.OutcomeFacts.State != "delivered" {
		t.Fatalf("retaining proof changed the lifecycle or lost delivery: %+v", task.OutcomeFacts)
	}
	if status, reply := e.callJSON(t, "POST", "/api/ops/problem_recover", doc{
		"id": deref(task.Code), "action": "complete_with_gap", "reason": "Invented recent failure.",
	}, e.ownerHeaders()); status != 409 {
		t.Fatalf("a newer failure should use current recovery, got %d %v", status, reply)
	}
	lifecycleSQL(t, e, `UPDATE task SET state_at=$2 WHERE id=$1`, task.Id, historicalDeliverySnapshot.Add(-time.Second))
	var result contract.ProblemRecoverReply
	e.opInto(t, "problem_recover", doc{
		"id": deref(task.Code), "action": "complete_with_gap", "reason": "Invented historical observations are unavailable.",
	}, e.ownerHeaders(), &result)
	e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &task)
	if task.State != "completed" || task.OutcomeFacts.Proof != "cannot_be_proven" || task.OutcomeFacts.ProofReason == nil {
		t.Fatalf("gap was not recorded: %+v", task.OutcomeFacts)
	}
	key := taskDeliveryCheckKey(db.Task{ID: task.Id}, historicalDeliveryCriterion, pr)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,project_id,ended_at,data)
		VALUES($1,'agent_run','succeeded','confirmed',$2,$3,now(),jsonb_build_object('report',
		jsonb_build_object('outcome','succeeded','liveCheck',$4::text)))`, newID(), task.Id, project, key)
	var verified contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &verified)
	if verified.OutcomeFacts.Proof != "proven" || verified.OutcomeFacts.ProofReason != nil {
		t.Fatalf("matching later evidence did not pay the debt: %+v", verified.OutcomeFacts)
	}
}

func TestTaskStopRequiresMatchingPauseScope(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Invented paused task"}, e.ownerHeaders(), &task)
	lifecycleSQL(t, e, `INSERT INTO execution (id, kind, state, observation, task_id, project_id)
		VALUES ($1, 'agent_run', 'running', 'confirmed', $2, $3)`, newID(), task.Id, project)
	e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "pause"}, e.ownerHeaders(), &task)
	if task.State != "paused" || task.OutcomeFacts == nil || task.OutcomeFacts.ActiveRuns != 1 {
		t.Fatalf("paused task should retain its active run: %s %+v", task.State, task.OutcomeFacts)
	}
	status, reply := e.callJSON(t, "POST", "/api/ops/task_update", doc{
		"taskId": task.Id, "action": "cancel", "expectedPausedRuns": 2,
	}, e.ownerHeaders())
	if status != 409 {
		t.Fatalf("stale confirmation should be rejected, got %d %v", status, reply)
	}
	e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "cancel", "expectedPausedRuns": 1}, e.ownerHeaders(), &task)
	if task.State != "cancelled" || len(task.Executions) != 1 {
		t.Fatalf("Stop should cancel the task and retain its run: %s, %d executions", task.State, len(task.Executions))
	}
}
