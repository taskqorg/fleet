package main

import (
	"errors"
	"testing"
)

var errForcedRollback = errors.New("forced rollback")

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

// An unoffered review harness is no install defect for an Auto review while another candidate can still place;
// an explicit harness, or an Auto review with every route defective, keeps the Problem.
func TestPlacementDefectReviewHarnessAuto(t *testing.T) {
	skipped := func() *candidate {
		return &candidate{Reviewer: reviewClaude, Skipped: "invented-host does not advertise the claude harness", Cause: "host:invented-host:review-harness"}
	}
	waiting := &candidate{Reviewer: reviewCodex, Skipped: "invented-mac is overloaded", Cause: "host:invented-mac:overloaded"}
	for _, tc := range []struct {
		name string
		cs   []*candidate
		auto bool
		want bool
	}{
		{"auto with a passing route", []*candidate{skipped(), waiting}, true, false},
		{"auto with a free route", []*candidate{skipped(), {Reviewer: reviewCodex}}, true, false},
		{"explicit harness", []*candidate{skipped(), waiting}, false, true},
		{"auto, every route defective", []*candidate{skipped()}, true, true},
		{"auto, other route barred by a setting", []*candidate{skipped(), {Reviewer: reviewCodex, Skipped: "Placement allows only invented-mac", Cause: "placement:only:host"}}, true, true},
		{"auto, other route barred by trust", []*candidate{skipped(), {Reviewer: reviewCodex, Skipped: "invented-mac is held by someone", Cause: "host:invented-mac:trust"}}, true, true},
	} {
		if got := !autoReviewSpared(tc.cs, tc.auto); got != tc.want {
			t.Errorf("%s: Problem kept = %v, want %v", tc.name, got, tc.want)
		}
	}
}
