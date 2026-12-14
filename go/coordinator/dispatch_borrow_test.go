package main

import "testing"

func borrowSub(id, holder, intake, readiness string) *dispatchAccountRec {
	s := &dispatchAccountRec{}
	s.ID, s.Name, s.Holder, s.Intake = id, &id, &holder, &intake
	s.parsedBindings = []accountBinding{{Readiness: &readiness}}
	return s
}

// One row per row of the people-access §6 state table.
func TestBorrowPlanStateTable(t *testing.T) {
	const owner = "owner@x"
	mine := borrowSub("mine", "tight@x", "all", "ready")
	ownersReady := borrowSub("claude-owner", owner, "all", "ready")
	otherReady := borrowSub("other", "bob@x", "all", "ready")
	ownersPaused := borrowSub("paused-owner", owner, "paused", "ready")
	notReady := borrowSub("down", owner, "all", "not-ready")
	cases := []struct {
		name      string
		own, all  []*dispatchAccountRec
		state     string
		firstLent string
	}{
		{"director has a ready subscription", []*dispatchAccountRec{mine}, []*dispatchAccountRec{mine, ownersReady}, ownState, ""},
		{"none of the director's, another is ready: owner's first", nil, []*dispatchAccountRec{otherReady, ownersReady}, borrowState, "claude-owner"},
		{"paused and signed-out ones are never lent", nil, []*dispatchAccountRec{ownersPaused, notReady, otherReady}, borrowState, "other"},
		{"director's own is paused, another is ready", []*dispatchAccountRec{borrowSub("p", "tight@x", "paused", "ready")}, []*dispatchAccountRec{ownersReady}, borrowState, "claude-owner"},
		{"none is ready: ask once", nil, []*dispatchAccountRec{ownersPaused, notReady}, askState, ""},
	}
	for _, c := range cases {
		state, lent := borrowPlan(c.own, c.all, owner, nil, nil)
		if state != c.state {
			t.Fatalf("%s: state %s, want %s", c.name, state, c.state)
		}
		if c.firstLent != "" && (len(lent) == 0 || lent[0].ID != c.firstLent) {
			t.Fatalf("%s: lent %v, want first %s", c.name, lent, c.firstLent)
		}
		if c.state != borrowState && len(lent) != 0 {
			t.Fatalf("%s: lent %v, want none", c.name, lent)
		}
	}
}
