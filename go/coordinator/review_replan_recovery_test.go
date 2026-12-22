package main

import (
	"testing"

	"fleet/coordinator/db"
)

// One restart per replan (fleet-delivery-pipeline.md#review-rounds-are-bounded): a restarted
// replan that ends without a proposal again is never offered a second restart.
func TestReviewReplanCanRestartOnlyOnce(t *testing.T) {
	task := db.Task{ID: "t1", State: db.TaskStateWaiting, WaitReason: ptr(awaitingReviewReplan), ProjectID: ptr("p")}
	prob := db.Problem{State: "open", Cause: reviewReplanCause("t1"), ProjectID: ptr("p")}
	e := &agentExecution{ID: "e1", SessionID: "s1", TaskID: "t1", ProjectID: "p", ReviewReplan: true, Observation: "confirmed"}
	e.State = "succeeded"
	r := reviewReplan{TaskID: "t1", ExecutionID: "e1", SessionID: "s1"}
	if !reviewReplanCanRestart(task, prob, r, e) {
		t.Fatal("the first restart is not offered")
	}
	r.Restarted = true
	if reviewReplanCanRestart(task, prob, r, e) {
		t.Fatal("a second restart is offered")
	}
}
