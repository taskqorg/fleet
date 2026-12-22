package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement (FLT-114 C08): a newer confirmed head ends the effect of an older failure, and a failure of the current
// head stays visible.
func TestRecoveryHeadSupersession(t *testing.T) {
	seen := time.Date(2026, 12, 21, 8, 48, 0, 0, time.UTC)
	older, newer := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, c := range []struct {
		name string
		o    changeObservation
		want bool
	}{
		{"newer open head", changeObservation{newer, contract.DeliveryStagePrOpen, true, seen.Add(time.Second)}, true},
		{"open head seen before the failure", changeObservation{newer, contract.DeliveryStagePrCi, true, seen}, false},
		{"the failed head itself", changeObservation{older, contract.DeliveryStagePrCi, true, seen.Add(time.Second)}, false},
		{"closed without a merge", changeObservation{newer, "", false, seen.Add(time.Second)}, false},
		{"merged", changeObservation{newer, contract.DeliveryStageMerged, false, seen}, true},
		{"installing", changeObservation{newer, contract.DeliveryStageInstalling, false, seen}, true},
	} {
		if got := c.o.supersedesFailedHead(older, seen); got != c.want {
			t.Errorf("%s: supersedes %t, want %t", c.name, got, c.want)
		}
	}
	// The forge formed this answer before the publication, although it arrived after it.
	slow := deliveryRecoveryObservation{startedAt: seen.Add(-time.Second), readAt: seen.Add(time.Second)}
	if !(changeObservation{newer, contract.DeliveryStagePrOpen, true, seen}).supersedesFailedHead(older, slow.formedAt()) {
		t.Error("a head published during the read does not supersede the failed head of its answer")
	}
	for _, c := range []struct {
		name string
		o    deliveryRecoveryObservation
		want recoveryHeadOutcome
	}{
		{"draft", deliveryRecoveryObservation{head: newer, draft: true}, recoveryHeadSuperseded},
		{"draft behind its target", deliveryRecoveryObservation{head: newer, draft: true, rebase: true}, recoveryHeadSuperseded},
		{"checks not started", deliveryRecoveryObservation{head: newer}, recoveryHeadSuperseded},
		{"merged", deliveryRecoveryObservation{head: newer, closed: true, merged: true}, recoveryHeadSuperseded},
		{"own failed check", deliveryRecoveryObservation{head: newer, check: "go"}, recoveryHeadBlocked},
		{"ready but behind its target", deliveryRecoveryObservation{head: newer, rebase: true}, recoveryHeadBlocked},
		{"closed", deliveryRecoveryObservation{head: newer, closed: true}, recoveryHeadBlocked},
		{"failed head is live", deliveryRecoveryObservation{head: older, check: "go"}, recoveryHeadStillOld},
		{"nothing read", deliveryRecoveryObservation{}, recoveryHeadUnread},
	} {
		if got := c.o.recoveryOutcome(older, seen); got != c.want {
			t.Errorf("%s: outcome %q, want %q", c.name, got, c.want)
		}
	}
}
