package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5/pgtype"
)

// L4 Delivery recovery: from the facts of a change, wait, wake the author with the true reason, or open a Problem for CI
// that hangs. The failures are a change that nobody wakes, a wake while CI still works, and a wake for an old head.
func TestDeliveryRecovery(t *testing.T) {
	head, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	ended := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC) // the run ended and its change was ready
	at := func(minutes int) time.Time { return ended.Add(time.Duration(minutes) * time.Minute) }
	type facts = deliveryRecoveryObservation
	absent, cancelled := []string{"check"}, []deliveryCancelledCheck{{"check", "https://forge.test/job/2"}}
	for _, c := range []struct {
		name     string
		minutes  int // from the end of the run to this read
		o        facts
		reviewed bool
		want     deliveryRecoveryCode
		stalled  bool
	}{
		{"draft", 180, facts{draft: true}, false, deliveryDraft, false},
		{"conflict with the target", 5, facts{rebase: true, mergeState: "dirty"}, true, deliveryRebase, false},
		{"required check failed while another runs", 5, facts{check: "go", running: true}, false, deliveryCheckFailed, false},
		{"required check cancelled", 5, facts{cancelledChecks: cancelled}, true, deliveryCheckCancelled, false},
		{"required check cancelled while another runs", 59, facts{cancelledChecks: cancelled, running: true}, true, "", false},
		{"required check cancelled while another hangs", 60, facts{cancelledChecks: cancelled, running: true}, true, deliveryCheckCancelled, true},
		{"checks run", 59, facts{running: true}, false, "", false},
		{"checks hang", 60, facts{running: true}, false, "", true},
		{"checks started again a while after the run", 180, facts{running: true, pendingSince: at(165)}, false, "", false},
		{"in the merge queue", 59, facts{queued: true}, true, "", false},
		{"stuck in the merge queue", 90, facts{queued: true}, true, "", true},
		{"green without a review", 5, facts{}, false, deliveryReview, false},
		{"green, reviewed and not merging", 5, facts{mergeState: "clean"}, true, deliveryMerge, false},
		{"required CI not started yet", 9, facts{absentCI: absent}, true, "", false},
		{"required CI never started", 11, facts{absentCI: absent}, true, deliveryCheckFailed, false},
		{"required CI waits for a check that runs", 11, facts{absentCI: absent, headCIRunning: true, headCISince: at(1)}, true, "", false},
		{"required CI waits for a check that just ended", 11, facts{absentCI: absent, headCIEndedAt: at(10)}, true, "", false},
		{"required CI waits for a check that hangs", 75, facts{absentCI: absent, headCIRunning: true, headCISince: at(1)}, true, "", true},
		{"required CI never started after its wake", 75, facts{absentCI: absent}, true, deliveryCheckFailed, true},
	} {
		o := c.o
		o.head, o.url, o.readAt, o.requiredCIComplete = head, "https://forge.test/pull/7", at(c.minutes), true
		ready := db.DeliveryCIWorkersRow{Head: head, ReadyAt: pgtype.Timestamptz{Time: ended, Valid: true}, ReadyObserved: true}
		o.missingCI = missingRequiredCI(ready, o, o.readAt, "/checks")
		work := o.work(c.reviewed)
		latest := db.TaskAcceptanceExecutionRow{EndedAt: &ended}
		if len(o.cancelledChecks) > 0 && o.cancelledCheckWaits(latest) {
			work = deliveryRecoveryWork{}
		}
		_, _, stalled := ciPendingStall(o, latest)
		if work.code != c.want || stalled != c.stalled {
			t.Errorf("%s: wake %q, Problem %t; want %q, %t", c.name, work.code, stalled, c.want, c.stalled)
		}
		if c.o.absentCI != nil && c.want != "" && !strings.Contains(work.evidence, "Missing: check") {
			t.Errorf("%s: the wake does not name the check: %q", c.name, work.evidence)
		}
	}
	// Fleet's go check exists only after its parts have ended: a running part is running CI.
	if _, running := ciGoPartsRunning([]deliveryGitHubCheck{{ID: 1, Name: "go", Head: head, Status: "completed"},
		{ID: 2, Name: "go-test", Head: head, Status: "in_progress"}}, head); !running {
		t.Error("a running part of go is not seen")
	}

	// A newer or merged head ends the failure of the older one; anything else keeps it.
	for _, c := range []struct {
		name string
		o    changeObservation
		want bool
	}{
		{"a newer head", changeObservation{other, contract.DeliveryStagePrOpen, true, at(1)}, true},
		{"merged", changeObservation{other, contract.DeliveryStageMerged, false, ended}, true},
		{"the failed head", changeObservation{head, contract.DeliveryStagePrCi, true, at(1)}, false},
		{"a head read before the failure", changeObservation{other, contract.DeliveryStagePrCi, true, ended}, false},
		{"closed without a merge", changeObservation{other, "", false, at(1)}, false},
	} {
		if got := c.o.supersedesFailedHead(head, ended); got != c.want {
			t.Errorf("%s: ends the older failure %t, want %t", c.name, got, c.want)
		}
	}
	// A newer open change on the branch replaces a failed or closed one; a second branch or an ambiguous proof does not.
	newer := selectedDeliveryChange{stage: contract.DeliveryStagePrOpen, repo: "invented/project", branch: "fleet/topic", number: 8}
	for _, c := range []struct {
		stage, branch string
		number        int64
		after         time.Duration
		want          bool
	}{
		{"pr_failed", newer.branch, 7, 0, true}, {"closed", newer.branch, 7, 0, true}, {"ambiguous", newer.branch, 7, 0, false},
		{"pr_failed", "fleet/other", 7, 0, false}, {"pr_failed", newer.branch, 8, 0, false},
		{"closed", newer.branch, 7, deliveryProofStallLimit, false}, // the wait ends, also when no pass retains the new change
	} {
		if got := newer.replaces(deliveryMergedPR{Stage: c.stage, Repo: newer.repo, Branch: c.branch, Number: c.number}, &ended, ended.Add(c.after)); got != c.want {
			t.Errorf("%+v: replaced %t", c, got)
		}
	}
	// An answer of the forge counts from the start of its read, so a head published during a slow read is newer.
	slow := facts{startedAt: at(-1), readAt: at(1)}
	if !(changeObservation{other, contract.DeliveryStagePrOpen, true, ended}).supersedesFailedHead(head, slow.formedAt()) {
		t.Error("a head published during the read does not end the failure of its answer")
	}
	if lists := (deliveryEvidence{OpenListStartedAt: at(0), ClosedListStartedAt: at(-1), OpenListReadAt: at(1), ReadAt: at(1)}); !lists.formedAt().Equal(at(-1)) || !lists.openListFormedAt().Equal(at(0)) {
		t.Error("the lists of a slow read do not count from its start")
	}
	for _, c := range []struct {
		name string
		o    facts
		want recoveryHeadOutcome
	}{
		{"newer head", facts{head: other}, recoveryHeadSuperseded},
		{"newer head with its own failure", facts{head: other, check: "go"}, recoveryHeadBlocked},
		{"failed head", facts{head: head, check: "go"}, recoveryHeadStillOld},
		{"no answer of the forge", facts{}, recoveryHeadUnread},
	} {
		if got := c.o.recoveryOutcome(head, ended); got != c.want {
			t.Errorf("recovery, %s: %q, want %q", c.name, got, c.want)
		}
	}

	// The same failure on a new head goes one step up, to a person at last; another failure starts again.
	failure := func(line string) string {
		return facts{head: other, check: "go", firstLine: line}.fingerprint(deliveryCheckFailed)
	}
	last := deliveryRecoveryAdmission{Fingerprint: facts{head: head, check: "go", firstLine: "job 41 failed after 93s"}.fingerprint(deliveryCheckFailed), Rung: deliverySameSession}
	if got := nextDeliveryRung(last, failure("another error")); got != deliverySameSession {
		t.Errorf("another failure goes to step %d, want %d", got, deliverySameSession)
	}
	for _, want := range []deliveryRecoveryRung{deliveryOtherHost, deliveryStrongerClass, deliveryOtherAgent, deliveryPerson, deliveryPerson} {
		if got := nextDeliveryRung(last, failure("job 52 failed after 101s")); got != want {
			t.Errorf("after step %d the same failure goes to step %d, want %d", last.Rung, got, want)
		}
		last.Rung = want
	}
}
