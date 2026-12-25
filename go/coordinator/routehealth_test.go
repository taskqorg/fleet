package main

import (
	"fmt"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: docs/designs/fleet-route-health.md: a route that fails before the agent starts takes less work, then none,
// and returns through a check. Risk: a broken route takes and fails every run, or never opens again and its queue stops.
func TestRouteState(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	// Texts of the executor (executor.go, worker.go, worktree.go). A failure that is not the host's changes no route.
	t.Run("host fault", func(t *testing.T) {
		for problem, want := range map[string]string{
			"preparation failed: executor error before the harness started: disk I/O error": "preparation",
			"preparation failed: harness did not start: exec format error":                  "preparation",
			"preparation failed: working directory unavailable":                             "host-checkout",
			"preparation failed: readiness-check-failed: remote unreachable":                "host-remote",
			"preparation failed: readiness-check-failed: checkout missing":                  "host-checkout",
			"preparation failed: git worktree add: no space left on device":                 "host-files",
			"preparation failed: project-forge-unready":                                     "host-not-ready",
			browserGrantRefusal: "host-not-ready", // requeued, no route failure
			"preparation failed: native account/session binding mismatch":      "",
			"preparation failed: " + contract.ForgePermissionDenied + ": push": "",
			"harness exited with status 1":                                     "",
		} {
			if got := hostFaultKind(problem); got != want {
				t.Errorf("%s: host fault %q, want %q", problem, got, want)
			}
		}
	})

	t.Run("transitions", func(t *testing.T) {
		later := now.Add(routeProbeEvery)
		fail := routeEvent{Failure: true, Cause: "host-remote"}
		suspect := routeState{State: RouteSuspect, Cause: "host-remote", Failures: 1}
		down := routeState{State: RouteDown, Cause: "host-remote", Failures: 2, NextCheckAt: &later}
		for _, c := range []struct {
			name  string
			from  routeState
			ev    routeEvent
			state string
			share int
		}{
			{"first failure", routeState{}, fail, RouteSuspect, 50},
			{"another cause", suspect, routeEvent{Failure: true, Cause: "host-files"}, RouteSuspect, 50},
			{"the same cause again", suspect, fail, RouteDown, 0},
			{"suspect, then a run that started", suspect, routeEvent{Started: true}, RouteHealthy, 100},
			{"down, an ordinary success", down, routeEvent{Success: true}, RouteDown, 0},
			{"down, the check fails", down, routeEvent{Failure: true, Trial: true, Cause: "host-files"}, RouteDown, 0},
			{"down, the check passes", down, routeEvent{Success: true, Trial: true}, RouteRecovering, 25},
			{"recovering, a success", routeState{State: RouteRecovering, Step: 1}, routeEvent{Success: true}, RouteRecovering, 50},
			{"recovering, the last success", routeState{State: RouteRecovering, Step: 2}, routeEvent{Success: true}, RouteHealthy, 100},
			{"recovering, a failure", routeState{State: RouteRecovering, Step: 1}, fail, RouteDown, 0},
		} {
			got := routeNext(c.from, c.ev, now)
			if got.State != c.state || routeShare(got.State, got.Step) != c.share {
				t.Errorf("%s: %s at %d%%, want %s at %d%%", c.name, got.State, routeShare(got.State, got.Step), c.state, c.share)
			}
			if (got.State == RouteDown) != (got.NextCheckAt != nil) {
				t.Errorf("%s: next check %v with state %s: a down route needs one to open again", c.name, got.NextCheckAt, got.State)
			}
		}
	})

	t.Run("placement", func(t *testing.T) {
		k := routeKey{host: "a", kind: "claude", project: "app"}
		later, due := now.Add(time.Minute), now.Add(-time.Minute)
		loses := "" // a run that loses the suspect route's turn
		taken := 0
		for i := range 1000 {
			if id := fmt.Sprintf("run-%d", i); routeShareTurn(routeState{State: RouteSuspect}, id, k) {
				taken++
			} else {
				loses = id
			}
		}
		if taken < 440 || taken > 560 {
			t.Fatalf("a suspect route takes %d of 1000 runs, want about half", taken)
		}
		for _, c := range []struct {
			name  string
			state routeState
			home  string
			other bool   // a healthy route beside it
			want  string // the host that runs it
		}{
			{"down", routeState{State: RouteDown, NextCheckAt: &later}, "", true, "b"},
			{"down, nothing else", routeState{State: RouteDown, NextCheckAt: &later}, "", false, ""},
			{"down, its check is due", routeState{State: RouteDown, NextCheckAt: &due}, "", true, "a"},
			{"suspect", routeState{State: RouteSuspect}, "", true, "b"},
			{"suspect, nothing else", routeState{State: RouteSuspect}, "", false, "a"},
			{"suspect, the run's home", routeState{State: RouteSuspect}, "a", true, "a"},
		} {
			out := []*candidate{{Host: "a", Harness: "claude"}}
			if c.other {
				out = append(out, &candidate{Host: "b", Harness: "claude"})
			}
			(&App{}).applyRouteHealth(&dispatchExecution{ID: loses}, out, map[routeKey]routeState{k: c.state}, "claude", "app", c.home, "", now)
			got := ""
			if best, _, _ := dispatchChoice(out); best != nil {
				got = best.Host
			}
			if got != c.want {
				t.Errorf("%s: runs on %q, want %q", c.name, got, c.want)
			}
		}
	})
}
