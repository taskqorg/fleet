package main

import (
	"errors"
	"slices"
	"testing"
	"time"

	"fleet/contract"
)

var errForcedRollback = errors.New("forced rollback")

func placementDefectOpen(t *testing.T, e *testCoordEnv, cause string) bool {
	t.Helper()
	var open bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS(SELECT 1 FROM problem WHERE cause=$1 AND state='open')`, cause).Scan(&open); err != nil {
		t.Fatal(err)
	}
	return open
}

// placementDefectPass runs fn in a write transaction, as a dispatch pass does,
// and rolls it back when rollback is set.
func placementDefectPass(t *testing.T, e *testCoordEnv, rollback bool, fn func(q *Request)) {
	t.Helper()
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		fn(q)
		if rollback {
			return errForcedRollback
		}
		return nil
	})
	if rollback && !errors.Is(err, errForcedRollback) || !rollback && err != nil {
		t.Fatalf("pass error = %v", err)
	}
}

// A pass that raises a placement-defect Problem and then rolls back leaves no
// Problem, so its observation must stay unopened for the next pass to raise it.
// A pass that closes the Problem and then rolls back leaves it open, so the
// observation must stay for the next pass to close it.
func TestPlacementDefectObservationFollowsCommit(t *testing.T) {
	e := openTestCoordinator(t, false)
	producer := NewPlacementDefectProducer(time.Minute)
	e.app.defectProducer = producer
	cs := []*candidate{{Skipped: "Forge merge permission denied", Cause: contract.ForgePermissionDenied}}
	cause := defectProblemCause("forge", RefusalForgePermissionDenied)
	t0 := time.Now().UTC()

	placementDefectPass(t, e, false, func(q *Request) { e.app.raisePlacementDefects(q, cs, "", t0) })
	if placementDefectOpen(t, e, cause) {
		t.Fatal("raised before the persistence window")
	}

	placementDefectPass(t, e, true, func(q *Request) { e.app.raisePlacementDefects(q, cs, "", t0.Add(time.Minute)) })
	if placementDefectOpen(t, e, cause) || len(producer.OpenedCauses("forge")) != 0 {
		t.Fatalf("rolled-back raise: open %v, opened causes %v; want neither", placementDefectOpen(t, e, cause), producer.OpenedCauses("forge"))
	}

	placementDefectPass(t, e, false, func(q *Request) { e.app.raisePlacementDefects(q, cs, "", t0.Add(time.Minute+time.Second)) })
	if !placementDefectOpen(t, e, cause) || !slices.Equal(producer.OpenedCauses("forge"), []string{cause}) {
		t.Fatalf("next raise: open %v, opened causes %v; want the Problem raised again", placementDefectOpen(t, e, cause), producer.OpenedCauses("forge"))
	}

	placementDefectPass(t, e, true, func(q *Request) {
		e.app.clearPlacementDefects(q, "forge")
		var open bool
		if err := q.tx.QueryRow(q.ctx(), `SELECT EXISTS(SELECT 1 FROM problem WHERE cause=$1 AND state='open')`, cause).Scan(&open); err != nil || open {
			t.Errorf("the pass did not close the Problem: open %v, error %v", open, err)
		}
	})
	if !placementDefectOpen(t, e, cause) || !slices.Equal(producer.OpenedCauses("forge"), []string{cause}) {
		t.Fatalf("rolled-back close: open %v, opened causes %v; want both kept", placementDefectOpen(t, e, cause), producer.OpenedCauses("forge"))
	}

	placementDefectPass(t, e, false, func(q *Request) { e.app.clearPlacementDefects(q, "forge") })
	if placementDefectOpen(t, e, cause) || len(producer.OpenedCauses("forge")) != 0 {
		t.Fatalf("next close: open %v, opened causes %v; want both cleared", placementDefectOpen(t, e, cause), producer.OpenedCauses("forge"))
	}
}
