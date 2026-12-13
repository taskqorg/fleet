package main

import (
	"fmt"
	"time"
)

// Keep the reset from the actual placement pass, under the same account grants
// and switch points. The detail fences the observation when another gate takes over.
type startPlacementWait struct {
	Harness string `json:"harness"`
	ResetAt int64  `json:"resetAt"`
	Detail  string `json:"detail"`
	Reason  string `json:"reason"`
}

func dispatchPlacementWait(routes []*candidate, first *candidate, cause, detail string, now int64) *startPlacementWait {
	wait := &startPlacementWait{Detail: detail, Reason: "No eligible host can start this run"}
	switch code, _ := ClassifyCauseString(cause); code {
	case RefusalHostConcurrency:
		wait.Reason = "Eligible hosts are full"
	case RefusalHostOffline:
		wait.Reason = "Eligible hosts are offline"
	case RefusalHostOverloaded:
		wait.Reason = "Eligible hosts are overloaded"
	case RefusalHostUpdating:
		wait.Reason = "Waiting for a host update"
	case RefusalHostPaused:
		wait.Reason = "Eligible hosts are paused"
	case RefusalSubscriptionNotReady, RefusalSubscriptionRefused:
		wait.Reason = "Waiting for an eligible account sign-in"
	case RefusalBudgetReached:
		wait.Reason = "Waiting for budget"
	}
	if first == nil || first.Stop {
		return wait
	}
	if subscriptionCause(first) == "limit" {
		wait.Reason = "Quota availability unknown. Waiting for a fresh reading"
		if first.limitReading == nil {
			return wait
		}
	}
	for _, route := range routes {
		switch code, _ := ClassifyCauseString(route.Cause); code {
		case RefusalSubscriptionLimit:
			if reading := route.limitReading; reading != nil && reading.blockingResetAt > now &&
				(wait.ResetAt == 0 || reading.blockingResetAt < wait.ResetAt) {
				wait.Harness, wait.ResetAt = route.Harness, reading.blockingResetAt
			}
		case RefusalHostConcurrency, RefusalHostOverloaded, RefusalHostUpdating, RefusalBudgetReached:
			// Another route is waiting for capacity or budget.
			wait.Harness, wait.ResetAt = "", 0
			return wait
		}
	}
	if wait.ResetAt != 0 {
		wait.Reason = "Quota availability unknown. Waiting for a fresh reading"
	}
	return wait
}

func samePlacementWait(a, b *startPlacementWait) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (w *startPlacementWait) currentQuota(detail string, now int64) bool {
	return w != nil && w.Detail == detail && w.ResetAt > now
}

func (w startPlacementWait) quotaSentence() string {
	return fmt.Sprintf("Waiting for %s quota, resets %s", coverageHarnessLabel(w.Harness),
		time.UnixMilli(w.ResetAt).UTC().Format("15:04 UTC"))
}
