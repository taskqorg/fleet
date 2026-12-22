package main

import (
	"testing"
	"time"
)

func TestTaskOutcomeObservationOrder(t *testing.T) {
	now := time.Now()
	gap := taskProofObservation{id: "gap", at: now, verdict: "cannot_be_proven", reason: "Fixture unavailable"}
	proof := taskProofObservation{id: "check", at: now.Add(time.Minute), verdict: "proven"}
	failure := taskProofObservation{id: "failed check", at: now.Add(2 * time.Minute), verdict: "not_yet_proven"}
	if got := latestTaskProof([]taskProofObservation{proof, gap}); got != proof {
		t.Fatalf("late gap superseded a later affirmative check: %+v", got)
	}
	order := []taskProofObservation{gap, proof, failure}
	var permutations func(int)
	permutations = func(i int) {
		if i == len(order) {
			if got := latestTaskProof(order); got != failure {
				t.Fatalf("order %v returned %+v, want the latest failure", order, got)
			}
			return
		}
		for j := i; j < len(order); j++ {
			order[i], order[j] = order[j], order[i]
			permutations(i + 1)
			order[i], order[j] = order[j], order[i]
		}
	}
	permutations(0)
}
