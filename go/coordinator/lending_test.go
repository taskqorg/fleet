package main

import (
	"strings"
	"testing"
)

// Requirement: an own route of a kind outranks a loan of that kind in any tier, and one cause names a set of kinds.
func TestLoanOrderingAndCauseAreStable(t *testing.T) {
	loan := &candidate{Harness: "claude", Model: "haiku", subscriptionRank: subscriptionRank{tier: 1, loan: 1}}
	own := &candidate{Harness: "claude", Model: "sonnet", subscriptionRank: subscriptionRank{tier: 1}}
	other := &candidate{Harness: "codex", Model: "gpt"}
	cs := []*candidate{loan, other, own}
	ownBeforeLoans(cs)
	if cs[0] != own || cs[1] != other || cs[2] != loan {
		t.Fatalf("own Sonnet must precede the routine loan, other kinds keep their slot: %+v", cs)
	}
	skip := func(h string) *candidate {
		return &candidate{Harness: h, Host: "h", drawnKind: h, Cause: "placement:only:subscription", Skipped: "Project placement excludes this subscription"}
	}
	_, _, a := eligibilityWait([]*candidate{skip("codex"), skip("claude")}, "d", "p")
	_, _, b := eligibilityWait([]*candidate{skip("claude"), skip("codex")}, "d", "p")
	if a == "" || a != b {
		t.Fatalf("causes differ by draw order: %q %q", a, b)
	}
	// T-FLT-1132: a fixed-harness run the project's subscription list refuses is named too, with the list as a fix.
	if r, fix, c := eligibilityWait([]*candidate{{Harness: "claude", Host: "h", Cause: "placement:only:subscription", Skipped: "x"}}, "d", "p"); c != "director:d:p:claude" ||
		r != "No Claude subscription is allowed for d in project p" || !strings.Contains(fix, "subscriptions p's placement allows") {
		t.Fatalf("a fixed run refused by the project's subscription list: %q %q %q", r, fix, c)
	}
}
