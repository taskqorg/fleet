package main

import (
	"fmt"
	"strings"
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

func startPlacementReason(cause, detail string) string {
	code, _ := ClassifyCauseString(cause)
	if code == "" {
		// Retained runs may have a wait detail but no route decision. Recognize
		// these scheduler messages without displaying host paths or account names.
		switch {
		case strings.HasPrefix(detail, "coding tool unavailable: "):
			code = RefusalHostTool
		case strings.HasPrefix(detail, "No compatible repository checkout on "),
			strings.HasPrefix(detail, "Fleet Design requires one configured Fleet checkout on "),
			strings.Contains(detail, " is outside FLEET_PROJECT_ROOTS on "):
			code = RefusalHostReviewCheckout
		case strings.Contains(detail, " worktree root is read-only for "):
			code = RefusalHostWorktreeReadOnly
		}
	}
	switch code {
	case RefusalHostConcurrency:
		return "Eligible hosts are full"
	case RefusalHostOffline:
		return "Eligible hosts are offline"
	case RefusalHostOverloaded:
		return "Eligible hosts are overloaded"
	case RefusalHostUpdating:
		return "Waiting for a host update"
	case RefusalHostPaused:
		return "Eligible hosts are paused"
	case RefusalHostTool:
		return "A required coding tool is unavailable"
	case RefusalHostRoots, RefusalHostDesignCheckout, RefusalHostReviewCheckout:
		return "No compatible project checkout is configured"
	case RefusalHostWorktreeReadOnly:
		return "The project worktree is read-only"
	case RefusalSubscriptionNotReady, RefusalSubscriptionRefused, RefusalReadinessSignInExpired:
		return "Waiting for an eligible account sign-in"
	case RefusalSubscriptionLimit:
		return "Waiting for an account quota reading"
	case RefusalSubscriptionPaused:
		return "Eligible accounts are paused"
	case RefusalBudgetReached:
		return "Waiting for budget"
	case RefusalHostForge, RefusalForgePermissionDenied:
		return "Waiting for repository access"
	case RefusalConnectionService, RefusalConnectionCaller, RefusalConnectionKey, RefusalConnectionIntake, RefusalHostConnection:
		return "A required connection is unavailable"
	case RefusalHostTrust, RefusalHostHolder, RefusalPlacementReviewAuthority:
		return "Waiting for project or host access"
	case RefusalDirectorSubscription, RefusalHostSubscriptionHarness, RefusalSubscriptionNotTaken, RefusalPlacementReviewBinding,
		RefusalPlacementRequestedSubscription, RefusalSubscriptionModel, RefusalSubscriptionHarness:
		return "No eligible account can run this work"
	case RefusalPlacementOnlyHost, RefusalPlacementOnlySubscription, RefusalHostRequested, RefusalHostRemoved:
		return "Placement settings exclude the available routes"
	case RefusalHostReviewHarness, RefusalPlacementHarness, RefusalPlacementReviewProfile:
		return "The requested harness is unavailable"
	case RefusalPlacementHomeLogin:
		return "Waiting for the conversation’s current account"
	case RefusalHostDesignPlatform:
		return "Waiting for a Linux host"
	case RefusalHostStartAccess, RefusalHostWorkspaceVersion, RefusalHostCapabilityVersion:
		return "An eligible host needs an executor update"
	case RefusalHostAntigravitySandboxWrite:
		return "The sandbox lacks worktree write access"
	case RefusalHostAntigravitySandboxMeasuring:
		return "Waiting for the sandbox write check"
	case RefusalPlacementStartRefused:
		return "The host refused to prepare the start"
	}
	return ""
}

func dispatchPlacementWait(routes []*candidate, first *candidate, cause, detail string, now int64) *startPlacementWait {
	wait := &startPlacementWait{Detail: detail, Reason: firstString(startPlacementReason(cause, detail), "No eligible host can start this run")}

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
