package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement: docs/designs/fleet-conversations.md#rules: a continuation keeps its host and its subscription, waits for
// a short pressure or outage of that host, and moves when the host cannot serve it. Risk: it leaves unpushed work
// behind, waits for ever for a dead host, or fails at every launch on a native session that another host or
// subscription holds.
func TestContinuationPlace(t *testing.T) {
	const host = "home"
	const now, expired = int64(10_000_000), int64(10_000_000) - continuationHostWait
	cause := func(suffix string) string { return "host:" + host + ":" + suffix }
	for _, c := range []struct {
		name, cause string
		seen        int64 // the home's last heartbeat
		change      func(*dispatchExecution, *dispatchContext)
		canMove     bool // the work may leave a home under pressure
		noOther     bool // no other route can take the run
		held        bool
	}{
		{name: "full", cause: cause("concurrency"), held: true},
		{name: "overloaded", cause: cause("overloaded"), held: true},
		{name: "overloaded, movable work", cause: cause("overloaded"), canMove: true},
		{name: "paused", cause: cause("paused"), held: true},
		{name: "paused, movable work", cause: cause("paused"), canMove: true},
		{name: "short outage", cause: cause("offline"), seen: now - onlineMs, held: true},
		{name: "long outage", cause: cause("offline"), seen: expired - onlineMs},
		{name: "updating", cause: cause("updating"), held: true},
		{name: "update never ends", cause: cause("updating"), change: func(e *dispatchExecution, _ *dispatchContext) { e.HomeUpdateWaitSince = ptr(expired) }},
		{name: "sandbox probe pending", cause: antigravitySandboxWriteCause(host), held: true},
		{name: "sandbox probe never ends", cause: antigravitySandboxWriteCause(host), change: func(e *dispatchExecution, _ *dispatchContext) { e.HomeProbeWaitSince = ptr(expired) }},
		{name: "sandbox probe failed", cause: antigravitySandboxWriteCause(host), change: func(_ *dispatchExecution, k *dispatchContext) { k.sandboxRefused = map[string]bool{host: true} }},
		{name: "checkout gone", cause: cause("path-missing"), change: func(e *dispatchExecution, _ *dispatchContext) { e.TaskID = ptr("t") }},
		{name: "checkout gone, no other route", cause: cause("path-missing"), change: func(e *dispatchExecution, _ *dispatchContext) { e.TaskID = ptr("t") }, noOther: true},
		{name: "tool gone", cause: cause("tool:codex"), change: func(e *dispatchExecution, _ *dispatchContext) { e.TaskID = ptr("t") }},
		{name: "the bot's last wake had no Fleet operations", cause: cause("no-operations")},
		{name: "host removed", cause: cause("offline"), change: func(_ *dispatchExecution, k *dispatchContext) { delete(k.hosts, host) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			k := &dispatchContext{hosts: map[string]dispatchHost{host: {ID: host}}, persistedSeen: map[string]float64{host: float64(c.seen)}}
			run := &dispatchExecution{CreatedAt: now}
			if c.change != nil {
				c.change(run, k)
			}
			home := &candidate{Host: host, Subscription: &candidateSubscription{ID: "a"}, Cause: c.cause, Skipped: "not now"}
			denied, other := &candidate{Host: "denied", Skipped: "missing grant"}, &candidate{Host: "other"}
			if c.noOther {
				other.Skipped = "full"
			}
			routes := (&App{}).placeContinuation([]*candidate{denied, other, home}, k, dispatchSpec{Last: ptr(host), LastAccount: ptr("a")}, nil, run, now, c.canMove)
			best, wait, held := dispatchChoice(routes)
			switch {
			case c.held:
				if best != nil || wait != home || held != home || other.move != nil {
					t.Fatalf("left its home: best %+v, wait %+v, held %+v", best, wait, held)
				}
			case c.noOther:
				if best != nil || wait != home || held != nil {
					t.Fatalf("a run without a route waits on its home's refusal: best %+v, wait %+v, held %+v", best, wait, held)
				}
			case best != other || held != nil || other.move == nil || other.move.Host != host || !strings.Contains(other.move.Note, "unpushed work may remain"):
				t.Fatalf("still waits for its home, or moved without a record: best %+v, wait %+v, move %+v", best, wait, other.move)
			}
			if denied.move != nil {
				t.Fatal("a denied route took the run")
			}
		})
	}

	t.Run("same host and subscription first", func(t *testing.T) {
		sub := func(id string) *candidateSubscription { return &candidateSubscription{ID: id} }
		k := &dispatchContext{hosts: map[string]dispatchHost{host: {ID: host}}}
		got := (&App{}).placeContinuation([]*candidate{{Host: "other", Subscription: sub("b")}, {Host: host, Subscription: sub("a")}, {Host: host, Subscription: sub("b")}},
			k, dispatchSpec{Last: ptr(host), LastAccount: ptr("b")}, nil, &dispatchExecution{}, now, false)
		if got[0].Host != host || got[0].Subscription.ID != "b" {
			t.Fatalf("first route %s/%s, want the last one", got[0].Host, got[0].Subscription.ID)
		}
	})

	// Dispatch keeps the start of the wait only while probeWaits; without the start the wait never ends.
	t.Run("a pending probe is timed beside a budget stop", func(t *testing.T) {
		for _, failed := range []bool{false, true} {
			k := &dispatchContext{hosts: map[string]dispatchHost{host: {ID: host}}, sandboxRefused: map[string]bool{host: failed}}
			home := &candidate{Host: host, Subscription: &candidateSubscription{ID: "a"}, Cause: antigravitySandboxWriteCause(host), Skipped: "no proof"}
			stopped := &candidate{Host: "other", Cause: "budget:b1:reached", Skipped: "budget reached", Stop: true}
			routes := (&App{}).placeContinuation([]*candidate{stopped, home}, k, dispatchSpec{Last: ptr(host), LastAccount: ptr("a")}, nil, &dispatchExecution{}, now, false)
			if timed := probeWaits(routes); timed == failed {
				t.Errorf("probe failed %v: the wait is timed %v", failed, timed)
			}
		}
		// The wait names its day and the host's reason (pds18-native, 15 to 23 December 2026).
		probe := &contract.AntigravitySandboxProbe{State: ptr(contract.ReadinessProbeStateNotMeasured), Since: ptr(int64(1797342025414)), Detail: ptr("a trusted path\nis a link")}
		if got := sandboxProbeWait(host, probe); got != "sandbox write: measuring since 15 December 13:40 UTC: a trusted path is a link" || !capacityRefusal(antigravitySandboxMeasuringCause(host), got) {
			t.Errorf("the wait reads %q", got)
		}
		probe.State = ptr(contract.ReadinessProbeStateUnknown) // what a host reports after 30 minutes without a result
		if got := sandboxProbeWait(host, probe); got != "sandbox write: unknown since 15 December 13:40 UTC: a trusted path is a link" {
			t.Errorf("the wait of an unknown probe reads %q", got)
		}
		wantQuota := "sandbox write: not measured, Antigravity quota on " + host + " is used up"
		for _, detail := range []string{contract.AntigravityQuotaStop, "provider rejected the turn because quota was reached"} {
			for _, prefix := range []string{"", contract.AntigravityLegacySandboxPrefix} {
				for _, state := range []contract.ReadinessProbeState{contract.ReadinessProbeStateNotMeasured, contract.ReadinessProbeStateUnknown} {
					if got := sandboxProbeWait(host, &contract.AntigravitySandboxProbe{State: ptr(state), Since: probe.Since, Detail: ptr(prefix + detail)}); got != wantQuota || !capacityRefusal(antigravitySandboxMeasuringCause(host), got) {
						t.Errorf("quota stop (%s, %q) reads %q", state, prefix+detail, got)
					}
				}
			}
		}
		for _, state := range []contract.ReadinessProbeState{contract.ReadinessProbeStatePassed, contract.ReadinessProbeStateFailed} {
			if got := sandboxProbeWait(host, &contract.AntigravitySandboxProbe{State: ptr(state), Detail: ptr(contract.AntigravityQuotaStop)}); got != "" {
				t.Errorf("%s probe reads %q, want empty", state, got)
			}
		}
	})

	// The owner's goal of 13 December 2026: work goes on when a subscription is paused, used up or ended.
	t.Run("the bound harness has no subscription left", func(t *testing.T) {
		paused, limit := "subscription:a:paused", "subscription:a:limit"
		for _, c := range []struct {
			name   string
			causes []string
			resets int64 // from now
			waited int64 // the wait on the pause so far
			change func(*dispatchExecution)
			leaves bool
		}{
			{name: "paused for long", causes: []string{paused}, waited: continuationHostWait, leaves: true},
			{name: "paused just now", causes: []string{paused}},
			{name: "a distant reset", causes: []string{limit}, resets: continuationHostWait + 1, leaves: true},
			{name: "a reset more than an hour away with other hosts filtered by platform", causes: []string{limit, "host:other:required-platform"}, resets: int64(2 * time.Hour / time.Millisecond), leaves: true},
			{name: "a near reset", causes: []string{limit}, resets: continuationHostWait},
			{name: "an unknown reset", causes: []string{limit}, resets: -now},
			{name: "one paused just now, one used up", causes: []string{paused, limit}, resets: 2 * continuationHostWait},
			{name: "one paused for long, one on a full host", causes: []string{paused, cause("concurrency")}, waited: continuationHostWait},
			{name: "a bot", causes: []string{paused, limit}, resets: 2 * continuationHostWait, waited: continuationHostWait,
				change: func(e *dispatchExecution) { e.BotContext = &botExecutionContext{} }, leaves: true},
			{name: "a reviewer", causes: []string{limit}, resets: 2 * continuationHostWait,
				change: func(e *dispatchExecution) { e.Dispatch.Reviewer = reviewCodex }},
			{name: "task placement names another harness", causes: []string{taskPlacementCause},
				change: func(e *dispatchExecution) { e.taskPlacement = &contract.TaskPlacement{HostId: ptr(host), Harness: ptr("claude")} }, leaves: true},
			{name: "task placement names another model", causes: []string{taskPlacementCause},
				change: func(e *dispatchExecution) { e.taskPlacement = &contract.TaskPlacement{Model: ptr("claude-opus-4-7")} }, leaves: true},
			{name: "task placement pins only a host", causes: []string{taskPlacementCause},
				change: func(e *dispatchExecution) { e.taskPlacement = &contract.TaskPlacement{HostId: ptr(host)} }},
		} {
			run := &dispatchExecution{SessionID: "s", Dispatch: &dispatchSpec{}}
			if c.waited > 0 {
				run.PauseWaitSince = ptr(now - c.waited)
			}
			if c.change != nil {
				c.change(run)
			}
			// A refused route of the other harness, ranked in an earlier step, does not restart the wait.
			routes := []*candidate{{Cause: cause("overloaded"), Skipped: "full", continuationSwitch: true}}
			for _, text := range c.causes {
				routes = append(routes, &candidate{Cause: text, Skipped: "not now", quotaResetAt: now + c.resets})
			}
			if leaves, _ := harnessOut(run, &dispatchContext{}, routes, now); leaves != c.leaves {
				t.Errorf("%s: leaves its harness %v, want %v", c.name, leaves, c.leaves)
			}
		}
	})

	t.Run("another harness by the shares", func(t *testing.T) {
		for _, c := range []struct {
			name, busy string
			weights    contract.BalanceWeights
			want       string // the harness that takes the run; empty: it waits
		}{
			{name: "no shares", want: "antigravity"},
			{name: "a kind without a share waits while the others are only busy", busy: cause("concurrency"), weights: contract.BalanceWeights{5, 0, 5}},
			{name: "a kind with a share is free", weights: contract.BalanceWeights{5, 0, 5}, want: "claude"},
			{name: "no kind with a share can serve", busy: cause("offline"), weights: contract.BalanceWeights{5, 0, 5}, want: "antigravity"},
		} {
			out := []*candidate{{Harness: "codex", Cause: "subscription:a:paused", Skipped: "paused"}}
			alt := []*candidate{{Harness: "antigravity", Host: host}, {Harness: "claude", Host: "other", Cause: c.busy, Skipped: c.busy}}
			var installation contract.PersonSettings
			if c.weights != nil {
				installation.Weights = &c.weights
			}
			alt = (&dispatchContext{}).switchRoutes("s", host, installation, out, alt)
			best, _, _ := dispatchChoice(alt)
			if best == nil {
				best = &candidate{}
			}
			if best.Harness != c.want || len(alt) != 2 {
				t.Errorf("%s: %q takes the run, want %q", c.name, best.Harness, c.want)
			}
		}
	})

	t.Run("another harness takes the old host first", func(t *testing.T) {
		for _, c := range []struct{ name, full, model, want string }{
			{name: "both hosts free", model: "m", want: host},
			{name: "the old host is full", full: "full", model: "m", want: "other"},
			{name: "the old host has only a later model", model: "later", want: "other"},
		} {
			routes := []*candidate{{Host: "denied", Model: "m", Skipped: "missing grant"}, {Host: "other", Model: "m"}, {Host: host, Model: c.model, Skipped: c.full}}
			oldHostFirst(routes, host)
			if best, _, held := dispatchChoice(routes); best == nil || best.Host != c.want || held != nil || len(routes) != 3 || routes[0].Host != "denied" {
				t.Errorf("%s: best %+v, held %+v, want host %s", c.name, best, held, c.want)
			}
		}
	})

	t.Run("native session", func(t *testing.T) {
		native := ptr("native-session")
		if nativeFor(native, ptr(host), host) != native || nativeFor(native, nil, host) != native {
			t.Error("the same host starts a fresh session")
		}
		if got := nativeFor(native, ptr(host), "other"); got != nil {
			t.Errorf("another host resumes %s", *got)
		}
		if accountMoved("a", &resolvedAccount{AccountID: "a"}) || accountMoved("a", nil) || !accountMoved("a", &resolvedAccount{AccountID: "b"}) {
			t.Error("only another subscription drops the native session")
		}
	})

	// P-6209: a session resumed on codex after antigravity runs must not fall back to an
	// unmanaged host login (FLEET_NATIVE_HOME) when managed codex accounts exist or the host
	// uses FLEET_NATIVE_ACCOUNTS (codex-home-provision-v1).
	t.Run("unmanaged codex fallback", func(t *testing.T) {
		s := &agentSession{AgentConfig: []byte(`{"harness":"antigravity"}`)}
		homes := conversationHomes(s, []db.ExecutionTurnsOfSessionRow{{
			ID: "prev", Kind: "agent_run", HostID: "windows", Started: true,
			Harness: "antigravity", EffectiveAccountID: "1e6aa2e7-d0b5-42d5-8dd2-73e12172a0ab",
			EffectiveBinding: "fleet-antigravity-windows",
		}})
		spec := dispatchSpec{Homes: homes}
		spec.selectHarness("codex")
		if spec.Last != nil || spec.LastAccount != nil {
			t.Fatalf("switched harness kept prior home: last=%v account=%v", spec.Last, spec.LastAccount)
		}
		managedCaps := []string{string(contract.CapabilityCodexHomeProvisionV1)}
		accounts := []dispatchAccountRec{{parsedBindings: []accountBinding{{HostID: ptr("windows")}}}}
		for _, tc := range []struct {
			name        string
			harness     string
			reviewer    string
			host        string
			last        *string
			lastAccount *string
			managed     bool
			caps        []string
			want        bool
		}{
			{"harness switch on managed host with binding and cap", "codex", "", "windows", spec.Last, spec.LastAccount, hostHasManagedCodex(accounts, "windows"), managedCaps, false},
			{"harness switch on host with managed codex binding", "codex", "", "windows", spec.Last, spec.LastAccount, hostHasManagedCodex(accounts, "windows"), nil, false},
			{"host with FLEET_NATIVE_ACCOUNTS and no codex binding", "codex", "", "other", nil, nil, hostHasManagedCodex(accounts, "other"), managedCaps, false},
			{"unmanaged codex host while another host has managed accounts", "codex", "", "trial", nil, nil, hostHasManagedCodex(accounts, "trial"), nil, true},
			{"existing unmanaged codex continuation on home host", "codex", "", "legacy", ptr("legacy"), nil, true, managedCaps, true},
			{"existing unmanaged codex continuation on other host", "codex", "", "other", ptr("legacy"), nil, true, managedCaps, false},
			{"reviewer never uses unmanaged codex", "codex", reviewCodex, "trial", nil, nil, false, nil, false},
			{"non-codex harness never uses unmanaged login", "antigravity", "", "trial", nil, nil, false, nil, false},
		} {
			if got := unmanagedCodexAllowed(tc.harness, tc.reviewer, tc.host, tc.last, tc.lastAccount, tc.managed, tc.caps); got != tc.want {
				t.Errorf("%s: unmanagedCodexAllowed=%v, want %v", tc.name, got, tc.want)
			}
		}
	})
}
