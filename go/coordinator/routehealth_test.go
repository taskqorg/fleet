package main

import (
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
		{"a real success does not leave down", down, ok, RouteDown, 0, "host-remote", 0},
		{"a failed real run keeps down unchanged", down, fail("host-files"), RouteDown, 0, "host-remote", 0},
		{"a failed probe keeps down with its cause", down, probeFail("host-files"), RouteDown, 0, "host-files", 0},
		{"a probe pass is recovering at 25%", down, probeOK, RouteRecovering, 1, "", 25},
		{"recovering steps to 50%", routeState{State: RouteRecovering, Step: 1}, ok, RouteRecovering, 2, "", 50},
		{"recovering ends healthy after the last step", routeState{State: RouteRecovering, Step: 2}, ok, RouteHealthy, 0, "", 100},
		{"a failure while recovering is down at once", routeState{State: RouteRecovering, Step: 1}, fail("host-remote"), RouteDown, 0, "host-remote", 0},
		{"healthy ignores an unrelated outcome", routeState{State: RouteHealthy}, ranOther, RouteHealthy, 0, "", 100},
	}
	for _, c := range steps {
		got := routeNext(c.from, c.ev, now)
		if got.State != c.state || got.Step != c.step || got.Cause != c.cause || routeShare(got.State, got.Step) != c.share {
			t.Errorf("%s: got %s step %d cause %q share %d", c.name, got.State, got.Step, got.Cause, routeShare(got.State, got.Step))
		}
		if (got.State == RouteDown) != (got.NextCheckAt != nil) {
			t.Errorf("%s: next check %v with state %s", c.name, got.NextCheckAt, got.State)
		}
	}
	if got := routeNext(routeState{State: RouteSuspect, Cause: "host-remote", Failures: 1}, fail("host-remote"), now); !got.NextCheckAt.Equal(now.Add(routeProbeEvery)) {
		t.Errorf("first probe is due %v after down", got.NextCheckAt.Sub(now))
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

// The T-FLT-994 preparation failure is an input: one is suspect, a second with the same cause is down, a success
// elsewhere on the route does not skip the model, and the list shows the state and share.
func TestRoutePreparationFailuresFeedRouteHealth(t *testing.T) {
	f := newHostFaultFixture(t, "windows")
	_, first := f.taskRun("route-one")
	f.dispatch()
	f.mustReceipt("windows", first, "failed", gitFetchFault)
	rows := routeRows(t, f)
	if len(rows) != 1 || rows[0].Host != "windows" || rows[0].State != RouteSuspect || rows[0].Share != 50 || !routeFailureCause(rows[0].LastCause) {
		t.Fatalf("after one failure: %+v", rows)
	}
	cause := rows[0].LastCause
	_, second := f.taskRun("route-two")
	f.dispatch()
	if f.hostOf(second) != "windows" {
		t.Fatalf("the suspect route still takes work: %q", f.hostOf(second))
	}
	f.mustReceipt("windows", second, "failed", gitFetchFault)
	rows = routeRows(t, f)
	if len(rows) != 1 || rows[0].State != RouteDown || rows[0].Share != 0 || rows[0].LastCause != cause || rows[0].Failures != 2 || rows[0].NextCheckAt == nil {
		t.Fatalf("after two failures with one cause: %+v", rows)
	}
	var changes int
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT count(*) FROM audit_log WHERE target LIKE 'route:windows/%' AND field='state'`).Scan(&changes); err != nil || changes != 2 {
		t.Fatalf("state changes written = %d %v, want 2", changes, err)
	}
}
