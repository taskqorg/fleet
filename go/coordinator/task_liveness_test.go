package main

import (
	"testing"
	"time"

	"fleet/contract"
)

// A green PR can still be idle when neither auto-merge nor the merge queue carries it.
func TestGreenOpenPRRemainsEligibleForLiveness(t *testing.T) {
	now := time.Now().UTC()
	const head = "invented-head"
	repo := ghRepo{
		open:     []ghPull{{Number: 42, Head: ghPullHead{SHA: head}, CreatedAt: now.Add(-3 * time.Hour).Format(time.RFC3339)}},
		finished: []ghRun{{HeadSHA: head, Event: "pull_request", Conclusion: "success", UpdatedAt: now.Add(-3 * time.Hour).Format(time.RFC3339)}},
	}
	items, _, _ := deliveryStagesWithMerged("fleet", "taskqorg/fleet", repo, taskDeliveryRollout{}, now)
	if len(items) != 1 || items[0].Stage != contract.DeliveryStagePrOpen {
		t.Fatalf("expected one idle pr_open delivery item, got %+v", items)
	}
	if deliveryInFlight(items[0].Stage) {
		t.Fatal("liveness would skip the green PR with no auto-merge")
	}
}
