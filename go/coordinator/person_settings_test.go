package main

import "testing"

// Requirement: fleet-people-access.md section 8 "Dispatch": order soonest_reset puts the ready candidate whose weekly
// limit resets first (with weekly left above 0) ahead; a full or unknown one keeps its place after; skipped candidates
// stay where they are. Risk: limit about to reset is wasted while a candidate with a later reset is used.
func TestSoonestResetOrder(t *testing.T) {
	pf := func(v float64) *float64 { return &v }
	sub := func(id string) *candidateSubscription { return &candidateSubscription{ID: id} }
	cs := []*candidate{{Subscription: sub("late")}, {Subscription: sub("skip"), Skipped: "offline"}, {Subscription: sub("full")}, {Subscription: sub("soon-alias")}, {Subscription: sub("none")}}
	readings := map[string][]Reading{
		"late": {{Period: "weekly", Pct: pf(10), ResetsAt: pf(9e12), State: "known"}},
		"full": {{Period: "weekly", Pct: pf(100), ResetsAt: pf(1e12), State: "known"}},
		"soon": {{Period: "weekly-opus", Pct: pf(50), ResetsAt: pf(2e12), State: "known"}},
	}
	soonestReset(cs, readings, map[string]string{"soon-alias": "soon"})
	got := ""
	for _, c := range cs {
		got += c.Subscription.ID + " "
	}
	if got != "soon-alias skip late full none " {
		t.Fatal(got)
	}
}

// Requirement: an overall weekly limit at 100 % keeps a subscription out of the soonest-reset front even when a
// per-model weekly window resets sooner. Risk: a used-up subscription is ranked first.
func TestSoonestResetSkipsUsedUpWeekly(t *testing.T) {
	pf := func(v float64) *float64 { return &v }
	sub := func(id string) *candidateSubscription { return &candidateSubscription{ID: id} }
	cs := []*candidate{{Subscription: sub("a")}, {Subscription: sub("b")}}
	soonestReset(cs, map[string][]Reading{
		"a": {{Period: "weekly", Pct: pf(100), ResetsAt: pf(5e12), State: "known"}, {Period: "weekly-opus", Pct: pf(50), ResetsAt: pf(1e12), State: "known"}},
		"b": {{Period: "weekly", Pct: pf(10), ResetsAt: pf(3e12), State: "known"}},
	}, nil)
	if cs[0].Subscription.ID != "b" {
		t.Fatal(cs[0].Subscription.ID)
	}
}
