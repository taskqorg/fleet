package main

import (
	"strings"
	"testing"
)

func TestDeliveryRecoveryProgress(t *testing.T) {
	head := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name        string
		observation deliveryRecoveryObservation
		reviewed    bool
		want        deliveryRecoveryCode
	}{
		{"draft", deliveryRecoveryObservation{draft: true}, false, deliveryDraft},
		{"rebase", deliveryRecoveryObservation{rebase: true, mergeState: "need_rebase"}, true, deliveryRebase},
		{"required check failed", deliveryRecoveryObservation{check: "go", running: true}, false, deliveryCheckFailed},
		{"pipeline failed", deliveryRecoveryObservation{check: "unit"}, true, deliveryCheckFailed},
		{"checks running", deliveryRecoveryObservation{running: true}, false, ""},
		{"merge queued", deliveryRecoveryObservation{queued: true}, true, ""},
		{"missing exact-head review", deliveryRecoveryObservation{}, false, deliveryReview},
		{"merge idle", deliveryRecoveryObservation{mergeState: "clean"}, true, deliveryMerge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.observation.head = head
			if got := tc.observation.work(tc.reviewed).code; got != tc.want {
				t.Fatalf("work = %q, want %q", got, tc.want)
			}
		})
	}
	o := deliveryRecoveryObservation{head: head, check: "go", firstLine: "example.go: error: invented failure"}
	fingerprint := o.fingerprint(deliveryCheckFailed)
	var history deliveryRecoveryAdmission
	for _, want := range []deliveryRecoveryRung{
		deliverySameSession, deliveryOtherHost, deliveryStrongerClass, deliveryOtherAgent, deliveryPerson, deliveryPerson,
	} {
		o.head = strings.Repeat("b", 40)
		got := nextDeliveryRung(history, o.fingerprint(deliveryCheckFailed))
		if got != want {
			t.Fatalf("unchanged diagnostic landed on rung %d, want %d", got, want)
		}
		history = deliveryRecoveryAdmission{Fingerprint: fingerprint, Rung: got}
	}
	o.firstLine = "example.go: error: different invented failure"
	if got := nextDeliveryRung(history, o.fingerprint(deliveryCheckFailed)); got != deliverySameSession {
		t.Fatalf("changed diagnostic landed on rung %d, want %d", got, deliverySameSession)
	}
	// Run-specific numbers and ids do not make a new diagnostic.
	o.firstLine = "error: job 4107 failed after 93s at 0a1b2c3d4e"
	first := o.fingerprint(deliveryCheckFailed)
	o.firstLine = "error: job 4212 failed after 101s at 9f8e7d6c5b"
	if o.fingerprint(deliveryCheckFailed) != first {
		t.Fatal("run-specific text changed the diagnostic fingerprint")
	}
}
