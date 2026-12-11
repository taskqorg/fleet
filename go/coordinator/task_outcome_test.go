package main

import (
	"testing"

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
