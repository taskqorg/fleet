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
	case RefusalHostTool:
		wait.Reason = "A required coding tool is unavailable"
	case RefusalHostRoots, RefusalHostDesignCheckout, RefusalHostReviewCheckout:
		wait.Reason = "No compatible project checkout is configured"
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
			reading := route.limitReading
			if reading == nil || reading.blockingResetAt != 0 && reading.blockingResetAt <= now {
				continue
			}
			routeWait := startPlacementWait{Harness: route.Harness, ResetAt: reading.blockingResetAt}
			if wait.Harness == "" || routeWait.quotaBefore(wait) {
				wait.Harness, wait.ResetAt = routeWait.Harness, routeWait.ResetAt
			}
		case RefusalHostConcurrency, RefusalHostOverloaded, RefusalHostUpdating, RefusalBudgetReached:
			// Another route is waiting for capacity or budget.
			wait.Harness, wait.ResetAt = "", 0
			return wait
		}
	}
	if wait.Harness != "" {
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
	return w != nil && w.Detail == detail && w.Harness != "" && (w.ResetAt == 0 || w.ResetAt > now)
}

func (w startPlacementWait) quotaBefore(other *startPlacementWait) bool {
	return other == nil || w.ResetAt != 0 && (other.ResetAt == 0 || w.ResetAt < other.ResetAt)
}

func (w startPlacementWait) resetTime() *int64 {
	if w.ResetAt == 0 {
		return nil
	}
	return &w.ResetAt
}

func (w startPlacementWait) quotaSentence() string {
	harness := coverageHarnessLabel(w.Harness)
	if w.ResetAt == 0 {
		return fmt.Sprintf("Waiting for %s quota, reset time unknown", harness)
	}
	return fmt.Sprintf("Waiting for %s quota, resets %s", harness, time.UnixMilli(w.ResetAt).UTC().Format("15:04 UTC"))
}
