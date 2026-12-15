package main

import (
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestReportOnlyTaskNeedsNoDelivery(t *testing.T) {
	for _, tc := range []struct {
		outcome, destination string
		want                 bool
	}{
		{"Investigation task with no code change. Report answers the task.", "", true},
		{"", "Fleet artifact attached to this task (report-only; no merge request).", true},
		{"Fix the crash and ship a reviewed pull request.", "", false},
		{"Investigation task with no code change.", "The reviewed pull request", false},
		{"report-only\nLanding: wait", "", false},
		{"Add the retry button.", "", false},
	} {
		task := db.Task{ExpectedOutcome: &tc.outcome, ResultDestination: &tc.destination}
		if got := reportOnlyTask(task); got != tc.want {
			t.Errorf("reportOnlyTask(%q, %q) = %v, want %v", tc.outcome, tc.destination, got, tc.want)
		}
	}
}

// T-FLT-1114: an investigation never waits for delivery proof, and
// complete_with_gap finishes a waiting task from its stored original.
func TestReportOnlyTaskCompletesWithGap(t *testing.T) {
	e := openTestCoordinator(t, false)
	const reason = "No delivery exists; the stored report answers the task."
	task, session, run, art := newID(), newID(), newID(), newID()
	lifecycleTask(t, e, task, session, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET expected_outcome='Investigation task, no code change; the report answers it.',
		completion_requirements='{"visualImpact":"nonvisual"}' WHERE id=$1`, task)
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, task) }); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, task, awaitingDeliveryProof)
	lifecycleSQL(t, e, `INSERT INTO artifact (id,task_id,execution_id,scope,content_hash,size,media_type,name,state,role)
		VALUES ($1,$2,$3,'prod',$4,6,'text/plain','report.md','stored','original')`,
		art, task, run, sha256hex([]byte("result")))
	var plan deliveredGap
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		current, err := taskLoad(q, task)
		if err != nil {
			return err
		}
		if plan, err = planRecoveryDeliveredGapFor(q, current, nil); err != nil {
			return err
		}
		plan.detail = reason
		return completeDeliveredWithGap(q, current, plan)
	}); err != nil {
		t.Fatalf("complete_with_gap: %v", err)
	}
	var detail contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &detail)
	if detail.State != "completed" {
		t.Fatalf("state = %q (%q), want completed", detail.State, deref(detail.WaitReason))
	}
}
