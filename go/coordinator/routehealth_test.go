package main

import (
	"fmt"
	"testing"
	"time"

	"fleet/contract"
)

// Route health (docs/designs/fleet-route-health.md): the transitions of the model, then the model fed by real receipts.
func TestRouteNextTransitions(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	fail := func(cause string) routeEvent { return routeEvent{Failure: true, Cause: cause} }
	ok := routeEvent{Success: true}
	probeOK := routeEvent{Success: true, Probe: true}
	probeFail := func(cause string) routeEvent { return routeEvent{Failure: true, Probe: true, Cause: cause} }
	ranOther := routeEvent{Started: true}
	next := now.Add(routeProbeEvery)
	down := routeState{State: RouteDown, Cause: "host-remote", Failures: 2, NextCheckAt: &next}
	steps := []struct {
		name  string
		from  routeState
		ev    routeEvent
		state string
		step  int
		cause string
		share int
	}{
		{"no row reads healthy and one failure is suspect", routeState{}, fail("host-remote"), RouteSuspect, 0, "host-remote", 50},
		{"a different cause restarts the streak", routeState{State: RouteSuspect, Cause: "host-remote", Failures: 1}, fail("host-files"), RouteSuspect, 0, "host-files", 50},
		{"the same cause twice is down", routeState{State: RouteSuspect, Cause: "host-remote", Failures: 1}, fail("host-remote"), RouteDown, 0, "host-remote", 0},
		{"a success clears suspect", routeState{State: RouteSuspect, Cause: "host-remote", Failures: 1}, ok, RouteHealthy, 0, "", 100},
		{"a run that ran the agent clears suspect", routeState{State: RouteSuspect, Cause: "host-remote", Failures: 1}, ranOther, RouteHealthy, 0, "", 100},
		{"an unknown event changes nothing", routeState{State: RouteSuspect, Cause: "host-remote", Failures: 1}, routeEvent{}, RouteSuspect, 0, "host-remote", 50},
		{"an ordinary success never leaves down", routeState{State: RouteDown, Cause: "host-remote", Failures: 2, NextCheckAt: &now}, ok, RouteDown, 0, "host-remote", 0},
		{"an ordinary failure changes nothing on down", down, fail("host-files"), RouteDown, 0, "host-remote", 0},
		{"the admitted trial's success is recovering at 25%", routeState{State: RouteDown, Cause: "host-remote", Failures: 2, NextCheckAt: &now}, routeEvent{Success: true, Trial: true}, RouteRecovering, 1, "", 25},
		{"the admitted trial's failure names the cause", down, routeEvent{Failure: true, Trial: true, Cause: "host-files"}, RouteDown, 0, "host-files", 0},
		{"a trial that ran the agent and failed keeps down and cause", down, routeEvent{Started: true, Trial: true}, RouteDown, 0, "host-remote", 0},
		{"a failed probe keeps down with its cause", down, probeFail("host-files"), RouteDown, 0, "host-files", 0},
		{"a probe pass is recovering at 25%", down, probeOK, RouteRecovering, 1, "", 25},
		{"recovering steps to 50%", routeState{State: RouteRecovering, Step: 1}, ok, RouteRecovering, 2, "", 50},
		{"recovering ends healthy after the last step", routeState{State: RouteRecovering, Step: 2}, ok, RouteHealthy, 0, "", 100},
		{"a failure while recovering is down at once", routeState{State: RouteRecovering, Step: 1}, fail("host-remote"), RouteDown, 0, "host-remote", 0},
		{"a failed probe with a new cause restarts the count", routeState{State: RouteDown, Cause: "host-remote", Failures: 2, NextCheckAt: &next}, probeFail("host-files"), RouteDown, 0, "host-files", 0},
		{"healthy ignores an unrelated outcome", routeState{State: RouteHealthy}, ranOther, RouteHealthy, 0, "", 100},
	}
	for _, c := range steps {
		got := routeNext(c.from, c.ev, now)
		if got.State != c.state || got.Step != c.step || got.Cause != c.cause || routeShare(got.State, got.Step) != c.share {
			t.Errorf("%s: got %s step %d cause %q share %d", c.name, got.State, got.Step, got.Cause, routeShare(got.State, got.Step))
		}
		if c.name == "a failed probe with a new cause restarts the count" && got.Failures != 1 {
			t.Errorf("%s: failures %d, want 1", c.name, got.Failures)
		}
		if (got.State == RouteDown) != (got.NextCheckAt != nil) {
			t.Errorf("%s: next check %v with state %s", c.name, got.NextCheckAt, got.State)
		}
	}
	if got := routeNext(routeState{State: RouteSuspect, Cause: "host-remote", Failures: 1}, fail("host-remote"), now); !got.NextCheckAt.Equal(now) {
		t.Errorf("first probe is due %v after down, want at once", got.NextCheckAt.Sub(now))
	}
}

func TestRouteFailureCauses(t *testing.T) {
	for cause, want := range map[string]bool{"host-checkout": true, "host-remote": true, "host-not-ready": true, "host-files": true, "preparation": true,
		"provider-limit": false, "agent-crashed": false, "other": false, "host-login": false, "": false} {
		if routeFailureCause(cause) != want {
			t.Errorf("routeFailureCause(%q) != %v", cause, want)
		}
	}
}

func routeRows(t *testing.T, f *hostFaultFixture) []contract.RouteHealthRow {
	t.Helper()
	var reply contract.RouteHealthListReply
	f.e.opInto(t, "route_health_list", doc{}, f.e.ownerHeaders(), &reply)
	return reply.Routes
}

// Placement reads the state: a down route is skipped until its check is due, a suspect or recovering one takes its share,
// and a share skip never leaves work with nothing to run.
func TestRouteSkipByState(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	later, due := now.Add(5*time.Minute), now.Add(-time.Minute)
	k := routeKey{"windows", "claude", "acct", "fleet"}
	for _, c := range []struct {
		name         string
		s            routeState
		continuation bool
		want         RefusalCode
	}{
		{"healthy takes work", routeState{State: RouteHealthy}, false, ""},
		{"down before its check is skipped", routeState{State: RouteDown, NextCheckAt: &later}, false, RefusalRouteDown},
		{"down continuation before its check is skipped", routeState{State: RouteDown, NextCheckAt: &later}, true, RefusalRouteDown},
		{"down with the check due admits the trial", routeState{State: RouteDown, NextCheckAt: &due}, false, ""},
		{"a continuation keeps its home on a share", routeState{State: RouteRecovering, Step: 1}, true, ""},
	} {
		if code, _, _ := routeSkip(c.s, "run", k, now, c.continuation); code != c.want {
			t.Errorf("%s: %q, want %q", c.name, code, c.want)
		}
	}
	for _, s := range []routeState{{State: RouteSuspect}, {State: RouteRecovering, Step: 1}, {State: RouteRecovering, Step: 2}} {
		taken := 0
		for i := 0; i < 1000; i++ {
			if routeShareTurn(s, fmt.Sprintf("run-%d", i), k) {
				taken++
			}
		}
		share := routeShare(s.State, s.Step)
		if taken < share*10-60 || taken > share*10+60 {
			t.Errorf("%s step %d: %d of 1000 turns, want about %d%%", s.State, s.Step, taken, share)
		}
		if routeShareTurn(s, "run-7", k) != routeShareTurn(s, "run-7", k) {
			t.Errorf("%s: the turn is not deterministic", s.State)
		}
	}
	if routeShareTurn(routeState{State: RouteDown}, "run", k) {
		t.Error("a down route takes no turn")
	}
}

func TestApplyRouteHealthSkipsAndDispatchChoiceLiftsShare(t *testing.T) {
	now := time.Now()
	e := &dispatchExecution{}
	a := &App{}
	mk := func(host string) *candidate { return &candidate{Host: host} }
	k := routeKey{"windows", "claude", "", "fleet"}
	for i := 0; ; i++ { // a work item that loses the suspect route's turn
		e.ID = fmt.Sprintf("run-%d", i)
		if !routeShareTurn(routeState{State: RouteSuspect}, e.ID, k) {
			break
		}
	}
	routes := map[routeKey]routeState{k: {State: RouteSuspect}}
	out := []*candidate{mk("windows"), mk("mac")}
	for _, c := range out {
		c.Harness = "claude"
	}
	a.applyRouteHealth(e, out, routes, "claude", "fleet", "", "", now)
	if out[0].Cause != "route:windows:share" || out[1].Skipped != "" {
		t.Fatalf("share skip with a healthy route live: %+v %+v", out[0], out[1])
	}
	if best, _, _ := dispatchChoice(out); best != out[1] {
		t.Fatalf("the healthy route runs: %+v", best)
	}
	// With nothing else to run the first-ranked share skip is lifted, across the whole candidate list.
	out = []*candidate{{Host: "windows", Harness: "claude"}}
	a.applyRouteHealth(e, out, routes, "claude", "fleet", "", "", now)
	if best, _, _ := dispatchChoice(out); best != out[0] || out[0].Skipped != "" {
		t.Fatalf("share skip left the work with nothing to run: %+v", out[0])
	}
	// A continuation is exempt on its home only: an alternate that loses its turn is skipped.
	out = []*candidate{{Host: "windows", Harness: "claude"}, mk("mac")}
	a.applyRouteHealth(e, out, routes, "claude", "fleet", "windows", "", now)
	if out[0].Skipped != "" {
		t.Fatalf("home keeps its share: %+v", out[0])
	}
	routes[routeKey{"mac", "claude", "", "fleet"}] = routeState{State: RouteSuspect}
	out = []*candidate{{Host: "mac", Harness: "claude"}}
	a.applyRouteHealth(e, out, routes, "claude", "fleet", "windows", "", now)
	if out[0].Skipped == "" == routeShareTurn(routeState{State: RouteSuspect}, e.ID, routeKey{"mac", "claude", "", "fleet"}) {
		// consistent with its own hash: not exempt
	} else {
		t.Fatalf("an alternate is not the home and follows its share: %+v", out[0])
	}
	// A down route is never lifted.
	routes[k] = routeState{State: RouteDown, NextCheckAt: ptr(now.Add(time.Minute))}
	out = []*candidate{{Host: "windows", Harness: "claude"}}
	a.applyRouteHealth(e, out, routes, "claude", "fleet", "", "", now)
	if best, _, _ := dispatchChoice(out); best != nil || out[0].Cause != "route:windows:down" {
		t.Fatalf("down route: %+v", out[0])
	}
}

// Requirement (route health slice 3 with work-allocation.md shares): the route-share fallback never starts a kind the
// owner gave no share, never bypasses a reached stop budget, and still lifts an ordinary share skip when nothing else
// can run. Risk: a suspect route of a zero-share kind starting work the owner's shares exclude.
func TestRouteShareLiftRespectsOwnerShares(t *testing.T) {
	claudeOnly := []int64{0, 0, 10}
	share := func(kind, host string) *candidate {
		return &candidate{Harness: kind, Host: host, Skipped: host + " is suspect", Cause: "route:" + host + ":share"}
	}
	// A zero-share kind whose route lost its share turn waits on the owner share, not on the route share.
	out := orderBalanceDraw("conversation-1", claudeOnly, []*candidate{
		{Harness: "claude", Host: "a", Skipped: "Full", Cause: "host:a:concurrency"}, share("codex", "b")})
	if best, _, _ := dispatchChoice(out); best != nil {
		t.Fatalf("route-share lift started a zero-share kind: %+v", best)
	}
	for _, c := range out {
		if c.Harness == "codex" && c.Cause != balanceSharesCause {
			t.Fatalf("zero-share kind keeps the route-share cause: %+v", c)
		}
	}
	// A reached stop budget is never lifted.
	stop := share("claude", "a")
	stop.stopBudget = &budgetStop{"b1", "Budget reached"}
	if best, _, _ := dispatchChoice([]*candidate{stop}); best != nil {
		t.Fatalf("route-share lift bypassed a stop budget: %+v", best)
	}
	// An ordinary share skip of a kind with a share runs when nothing else can.
	out = orderBalanceDraw("conversation-1", claudeOnly, []*candidate{share("claude", "a"),
		{Harness: "codex", Host: "b", Skipped: "Full", Cause: "host:b:concurrency"}})
	if best, _, _ := dispatchChoice(out); best == nil || best.Harness != "claude" || best.Skipped != "" {
		t.Fatalf("share skip left the work with nothing to run: %+v", best)
	}
	// Zero share override: every kind with a share is unusable, so the zero-share route that lost its share turn runs.
	out = orderBalanceDraw("conversation-1", claudeOnly, []*candidate{
		{Harness: "claude", Host: "a", Skipped: "Paused", Cause: "subscription:s:paused"}, share("codex", "b")})
	if best, _, _ := dispatchChoice(out); best == nil || best.Harness != "codex" || !best.shareOverride {
		t.Fatalf("zero share override with a route-share skip: %+v", best)
	}
}

// Requirement: a continuation is exempt from the route share on its home route only, host and account.
func TestRouteShareHomeExemptionMatchesAccount(t *testing.T) {
	e := &dispatchExecution{}
	k := routeKey{"windows", "claude", "acc-2", "fleet"}
	for i := 0; ; i++ {
		e.ID = fmt.Sprintf("run-%d", i)
		if !routeShareTurn(routeState{State: RouteSuspect}, e.ID, k) {
			break
		}
	}
	routes := map[routeKey]routeState{k: {State: RouteSuspect}}
	other := &candidate{Host: "windows", Harness: "claude", binding: &resolvedAccount{AccountID: "acc-2"}, Subscription: &candidateSubscription{ID: "acc-2"}}
	(&App{}).applyRouteHealth(e, []*candidate{other}, routes, "claude", "fleet", "windows", "acc-1", time.Now())
	if other.Cause != "route:windows:share" {
		t.Fatalf("another account on the home host took the home exemption: %+v", other)
	}
	home := &candidate{Host: "windows", Harness: "claude", binding: &resolvedAccount{AccountID: "acc-2"}, Subscription: &candidateSubscription{ID: "acc-2"}}
	(&App{}).applyRouteHealth(e, []*candidate{home}, routes, "claude", "fleet", "windows", "acc-2", time.Now())
	if home.Skipped != "" {
		t.Fatalf("home route keeps its share exemption: %+v", home)
	}
}
