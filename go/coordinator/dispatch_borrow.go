package main

import "sort"

const (
	ownState    = "own"    // the director has a ready subscription of the kind
	borrowState = "borrow" // none of the director's is ready and another is: lend it without a question
	askState    = "ask"    // no ready subscription of the kind exists: the existing wait and one Problem per cause
)

// subscriptionReady: not paused and some binding is signed in and ready. Intake overrides are the balance preview's.
func subscriptionReady(s *dispatchAccountRec, overrides map[string]string, hostOK func(string) bool) bool {
	if firstString(overrides[s.ID], deref(s.Intake)) == "paused" {
		return false
	}
	for _, b := range s.parsedBindings {
		if b.AuthFailedAt == 0 && deref(b.Readiness) == "ready" && (hostOK == nil || hostOK(deref(b.HostID))) {
			return true
		}
	}
	return false
}

// borrowPlan: the people-access §6 state table. own holds the director's usable subscriptions of the kind, all every
// subscription of the kind. In the borrow state the ready, unpaused ones come back with the owner's first; a pause is
// never lifted, so a paused subscription is never lent.
func borrowPlan(own, all []*dispatchAccountRec, owner string, overrides map[string]string, hostOK func(string) bool) (string, []*dispatchAccountRec) {
	for _, s := range own {
		if subscriptionReady(s, overrides, hostOK) {
			return ownState, nil
		}
	}
	lent := []*dispatchAccountRec{}
	for _, s := range all {
		if subscriptionReady(s, overrides, hostOK) {
			lent = append(lent, s)
		}
	}
	if len(lent) == 0 {
		return askState, nil
	}
	sort.SliceStable(lent, func(i, j int) bool {
		return sameText(lent[i].Holder, &owner) && !sameText(lent[j].Holder, &owner)
	})
	return borrowState, lent
}

// subID: the subscription's id, "" for the unmanaged native login (nil).
func subID(s *dispatchAccountRec) string {
	if s == nil {
		return ""
	}
	return s.ID
}
