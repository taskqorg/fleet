package main

import (
	"testing"
)

// Requirement: eligibilityWait applies only when every candidate is refused for eligibility, apart from a paused
// subscription. Risk: renaming a wait that clears by itself (an offline host) or one the director can resume alone.
func TestEligibilityWaitOnlyWhenNothingIsAllowed(t *testing.T) {
	paused := &candidate{Harness: "codex", Host: "h", Subscription: &candidateSubscription{ID: "s", Name: ptr("own")},
		Cause: "subscription:s:paused", Skipped: "Subscription own is Paused"}
	director := &candidate{Harness: "codex", Host: "h", Cause: "director:d:codex", Skipped: "no codex subscription of d applies"}
	offline := &candidate{Harness: "codex", Host: "h", Cause: "host:h:offline", Skipped: "h is offline"}
	if reason, fix, cause := eligibilityWait([]*candidate{director}, "d", ""); cause != "director:d::codex" ||
		reason != "No Codex subscription is allowed for d" ||
		fix != "To let it start, add the project to the take rule of a Codex subscription or give d a Codex subscription of its own." {
		t.Fatalf("eligibility only: %q %q %q", reason, fix, cause)
	}
	for name, cs := range map[string][]*candidate{
		"paused only":     {paused},
		"offline route":   {paused, director, offline},
		"startable route": {director, {Harness: "codex", Host: "h"}},
	} {
		if reason, fix, cause := eligibilityWait(cs, "d", "p"); cause != "" || reason != "" || fix != "" {
			t.Fatalf("%s: eligibility wait %q %q %q", name, reason, fix, cause)
		}
	}
}
