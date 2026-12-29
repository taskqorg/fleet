package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement: docs/designs/fleet-route-health.md: a route that fails before the agent starts is tested, closes when a
// test or a second run fails, and opens again only on a passing test or a run that succeeded. Risk: a broken route takes and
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
			"preparation failed: " + contract.CheckoutLayout + ": Replace it":               "host-setting",
			"preparation failed: checkout-setting-http-proxy: Remove it":                    "host-setting", // an older host
			"preparation failed: git worktree add: no space left on device":                 "host-files",
			"preparation failed: project-forge-unready":                                     "host-not-ready",
			browserGrantRefusal: "host-not-ready", // requeued, no route failure
			"preparation failed: native account/session binding mismatch":                                       "",
			"preparation failed: " + contract.ForgePermissionDenied + ": push":                                  "",
			"preparation failed: forge-actor-auth-unready: no working gitlab login for gitlab.example.com on a": "host-forge-login",
			"harness exited with status 1":                                                                      "",
		} {
			if got := hostFaultKind(problem); got != want {
				t.Errorf("%s: host fault %q, want %q", problem, got, want)
			}
		}
		// The same texts of a failed run as the duty feed reports them: the cause and who acts (fleet-telemetry.md, channels).
		for problem, want := range map[string]string{
			contract.RunOutOfMemory:                                                                    "out-of-memory services",
			oomRetry{Host: "invented"}.noRouteReason():                                                 "out-of-memory services",
			"project-push-unconfirmed; inspect remote branch before retry":                             "push-unconfirmed tools",
			"rebase recovery push refused or unconfirmed; read status before retrying: invented words": "push-unconfirmed tools",
			"authority_denied":       "authority-denied tools",
			"something not foreseen": "other services",
		} {
			if cause, channel := signalRunCause(problem); cause+" "+string(channel) != want {
				t.Errorf("%s: reported as %s to %s, want %s", problem, cause, channel, want)
			}
		}
		if got := signalProblemCause(signalObserved{Source: deliveryGapSource, Cause: deliveryGapCause("0a1b2c3d")}); got != deliveryGapSource {
			t.Errorf("four tasks with one delivery gap are four groups: %s", got)
		}
		empty, login := nothingDelivered, "preparation failed: forge-actor-auth-unready"
		for name, c := range map[string]struct {
			run            db.Execution
			proof, failure bool
		}{
			"started":                      {run: db.Execution{State: db.ExecutionStateRunning, StartedAt: &now}},
			"started, then lost":           {run: db.Execution{State: db.ExecutionStateFailed, Observation: db.ObservationUnconfirmed, StartedAt: &now}},
			"ended with nothing delivered": {run: db.Execution{State: db.ExecutionStateFailed, StartedAt: &now, Problem: &empty}},
			"succeeded":                    {run: db.Execution{State: db.ExecutionStateSucceeded, StartedAt: &now}, proof: true},
			"no forge login for the start": {run: db.Execution{State: db.ExecutionStateFailed, Problem: &login}, failure: true},
		} {
			c.run.Observation = db.Observation(firstString(string(c.run.Observation), string(db.ObservationConfirmed)))
			if ev := routeRunEvent(c.run); ev.Proof != c.proof || ev.Failure != c.failure {
				t.Errorf("a run %s: proof %t, failure %t", name, ev.Proof, ev.Failure)
			}
		}
	})

	t.Run("transitions", func(t *testing.T) {
		ago, soon := now.Add(-time.Minute), now.Add(time.Minute)
		fail := routeEvent{Failure: true, Cause: "host-remote"}
		pass, failed := routeEvent{Test: routeTestPassed}, routeEvent{Test: routeTestFailed, Cause: "host-files"}
		suspect := db.RouteHealth{State: RouteSuspect, LastCause: "host-remote", Failures: 1, Since: ago}
		down := db.RouteHealth{State: RouteDown, LastCause: "host-remote", Since: ago, TestFailures: 1}
		login := db.RouteHealth{State: RouteDown, LastCause: "host-forge-login", Since: ago}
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
			{"suspect, a run succeeded", suspect, routeEvent{Proof: true, Began: now}, RouteHealthy},
			{"suspect, a run from before the fall", suspect, routeEvent{Proof: true, Began: now.Add(-time.Hour)}, RouteSuspect},
			{"no forge login, a run that did not publish", login, routeEvent{Proof: true, Began: now, NoLogin: true}, RouteDown},
			{"no forge login, a run that published", login, routeEvent{Proof: true, Began: now}, RouteHealthy},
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
		login := contract.ReadinessCheck{Check: "forge", Status: contract.CheckStatusFailed, Reason: new("forge-actor-auth-unready")}
		refused := contract.ReadinessCheck{Check: contract.RouteCheckFetch, Status: contract.CheckStatusFailed, Reason: new(contract.GitReadRefused + ": HTTP 403")}
		for name, c := range map[string]struct {
			checks      []contract.ReadinessCheck
			want, cause string
		}{
			"pass":                            {[]contract.ReadinessCheck{ok(contract.RouteCheckFetch), ok(contract.RouteCheckWorktree)}, routeTestPassed, ""},
			"an old executor":                 {[]contract.ReadinessCheck{ok("remote")}, routeTestUnknown, ""},
			"a refused read":                  {[]contract.ReadinessCheck{refused, ok(contract.RouteCheckWorktree)}, routeTestUnknown, ""},
			"the fetch fails":                 {[]contract.ReadinessCheck{bad, ok(contract.RouteCheckWorktree)}, routeTestFailed, "host-remote"},
			"no forge login":                  {[]contract.ReadinessCheck{login, ok(contract.RouteCheckFetch), ok(contract.RouteCheckWorktree)}, routeTestFailed, "host-forge-login"},
			"no forge login, the fetch fails": {[]contract.ReadinessCheck{login, bad, ok(contract.RouteCheckWorktree)}, routeTestFailed, "host-remote"},
		} {
			if got := routeVerdict(jsonBytes(contract.Readiness{Checks: c.checks})); got.Test != c.want || got.Cause != c.cause {
				t.Errorf("%s: %q for %q, want %q for %q", name, got.Test, got.Cause, c.want, c.cause)
			}
		}
		blocked := contract.RouteFetchFailed + ": " + contract.GitReadBlocked + ": invented"
		if got := routeCheckLine(contract.ReadinessCheck{Check: contract.RouteCheckFetch, Reason: &blocked}); !strings.Contains(got, "before Fleet") {
			t.Errorf("a blocked read: %q", got)
		}
	})

	t.Run("readiness repeat", func(t *testing.T) {
		// Whether the other host can take the work is placement's answer: then no start waits.
		for name, c := range map[string]struct {
			hold         string
			second, wait bool
			want         bool
		}{
			"held, another host takes the work":              {hold: "no podman", want: false},
			"held, placement excludes the other host":        {hold: "no podman", wait: true, want: true},
			"held, the other host is paused or has no quota": {hold: "no podman", wait: true, want: true},
			"free, a start waits for another cause":          {wait: true, want: false},
			"a refusal waits for its second look":            {second: true, want: true},
		} {
			gate := readinessGate{ReadyAt: 1, Hosts: map[string]string{"a": c.hold, "b": ""}, Recheck: c.second}
			if got := gate.recheckSoon("a", c.wait); got != c.want {
				t.Errorf("%s: checked again soon %t, want %t", name, got, c.want)
			}
		}
		for reason, unread := range map[string]bool{"unknown: rules" + contract.ForgeRepositoryVisible: true, "unknown: API read timed out": false} {
			r := contract.Readiness{Checks: []contract.ReadinessCheck{{Check: "forge-merge", Status: contract.CheckStatusUnknown, Reason: &reason}}}
			row := db.ProjectHostPreparationLatestRow{ExecutionState: db.ExecutionStateFailed, ReadinessData: jsonBytes(r)}
			if r.HostPasses() != unread || readinessForgeUnknown(row) == unread {
				t.Errorf("%s: host passes %t, repeated %t", reason, r.HostPasses(), readinessForgeUnknown(row))
			}
		}
	})

	t.Run("placement", func(t *testing.T) {
		k := routeKey{host: "a", kind: "claude", project: "app"}
		for _, c := range []struct {
			state, cause string
			noLogin      bool
			want         string
		}{
			{RouteSuspect, "", false, "a"},
			{RouteDown, "", false, "b"},
			{RouteDown, "host-forge-login", false, "b"},
			{RouteDown, "host-forge-login", true, "a"}, // a review needs no forge login
			{RouteDown, "host-remote", true, "b"},
		} {
			out := []*candidate{{Host: "a", Harness: "claude"}, {Host: "b", Harness: "claude"}}
			applyRouteHealth(out, map[routeKey]db.RouteHealth{k: {State: c.state, LastCause: c.cause}}, "claude", "app", false, c.noLogin)
			if best, _, _ := dispatchChoice(out); best == nil || best.Host != c.want {
				t.Errorf("%+v: runs on %v", c, best)
			}
		}
	})
}
