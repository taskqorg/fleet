package main

import (
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement: docs/designs/fleet-route-health.md: a route that fails before the agent starts is tested, closes when a
// test or a second run fails, and opens again only on a passing test or a started run. Risk: a broken route takes and
// fails every run, a flapping route opens and closes without end, or a route stays closed and its queue stops.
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
			"preparation failed: " + contract.GitReadRefused + ": HTTP 403":                 "",
			"preparation failed: " + contract.CheckoutSetting + "http-proxy: Remove it":     "host-setting",
			"preparation failed: " + contract.CheckoutLayout + ": Replace it":               "host-setting",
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
		ago, soon := now.Add(-time.Minute), now.Add(time.Minute)
		fail := routeEvent{Failure: true, Cause: "host-remote"}
		pass, failed := routeEvent{Test: routeTestPassed}, routeEvent{Test: routeTestFailed, Cause: "host-files"}
		suspect := db.RouteHealth{State: RouteSuspect, LastCause: "host-remote", Failures: 1, Since: ago}
		down := db.RouteHealth{State: RouteDown, LastCause: "host-remote", Since: ago, TestFailures: 1}
		held := db.RouteHealth{State: RouteDown, Since: ago, HeldUntil: &soon}
		for _, c := range []struct {
			name  string
			from  db.RouteHealth
			ev    routeEvent
			state string
		}{
			{"first failure", db.RouteHealth{}, fail, RouteSuspect},
			{"the same cause again", suspect, fail, RouteDown},
			{"soon after a passing test", db.RouteHealth{State: RouteHealthy, PassedAt: &ago}, fail, RouteDown},
			{"suspect, a run started", suspect, routeEvent{Proof: true, Began: now}, RouteHealthy},
			{"suspect, a run from before the fall", suspect, routeEvent{Proof: true, Began: now.Add(-time.Hour)}, RouteSuspect},
			{"suspect, the test passes", suspect, pass, RouteHealthy},
			{"suspect, the test fails", suspect, failed, RouteDown},
			{"down, the test passes", down, pass, RouteHealthy},
			{"held, the test passes", held, pass, RouteDown},
			{"down, the test fails again", down, failed, RouteDown},
			{"down, no verdict", down, routeEvent{Test: routeTestUnknown}, RouteDown},
		} {
			got := routeNext(c.from, c.ev, now)
			if got.State != c.state {
				t.Errorf("%s: %s, want %s", c.name, got.State, c.state)
			}
			if (got.State != RouteHealthy) != (got.NextCheckAt != nil) && c.ev.Test != "" {
				t.Errorf("%s: next test %v with state %s: a route that is not healthy needs one", c.name, got.NextCheckAt, got.State)
			}
		}
	})

	t.Run("verdict", func(t *testing.T) {
		ok := func(check string) contract.ReadinessCheck {
			return contract.ReadinessCheck{Check: check, Status: contract.CheckStatusOk}
		}
		bad := contract.ReadinessCheck{Check: contract.RouteCheckFetch, Status: contract.CheckStatusFailed}
		refused := contract.ReadinessCheck{Check: contract.RouteCheckFetch, Status: contract.CheckStatusFailed, Reason: new(contract.GitReadRefused + ": HTTP 403")}
		for name, c := range map[string]struct {
			checks []contract.ReadinessCheck
			want   string
		}{
			"pass":            {[]contract.ReadinessCheck{ok(contract.RouteCheckFetch), ok(contract.RouteCheckWorktree)}, routeTestPassed},
			"an old executor": {[]contract.ReadinessCheck{ok("remote")}, routeTestUnknown},
			"a refused read":  {[]contract.ReadinessCheck{refused, ok(contract.RouteCheckWorktree)}, routeTestUnknown},
			"the fetch fails": {[]contract.ReadinessCheck{bad, ok(contract.RouteCheckWorktree)}, routeTestFailed},
		} {
			if got := routeVerdict(jsonBytes(contract.Readiness{Checks: c.checks})).Test; got != c.want {
				t.Errorf("%s: %q, want %q", name, got, c.want)
			}
		}
	})

	t.Run("placement", func(t *testing.T) {
		k := routeKey{host: "a", kind: "claude", project: "app"}
		for state, want := range map[string]string{RouteSuspect: "a", RouteDown: "b"} {
			out := []*candidate{{Host: "a", Harness: "claude"}, {Host: "b", Harness: "claude"}}
			applyRouteHealth(out, map[routeKey]db.RouteHealth{k: {State: state}}, "claude", "app", false)
			if best, _, _ := dispatchChoice(out); best == nil || best.Host != want {
				t.Errorf("%s: runs on %v, want %q", state, best, want)
			}
		}
	})
}
