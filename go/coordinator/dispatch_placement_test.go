package main

import (
	"encoding/json"
	"strings"
	"testing"

	"fleet/contract"
)

// FLT-80: the measured ratio only breaks an eligibility and preference tie.
// Skipped, spare, preferred and unknown-capacity routes cannot exchange positions across groups.
func TestDispatchLoadRespectsPlacementOrder(t *testing.T) {
	route := func(host string, running, slots int64, rank subscriptionRank) *candidate {
		return &candidate{Host: host, RunningAgents: &running, EffectiveSlots: &slots, subscriptionRank: rank}
	}
	preferred := route("preferred", 7, 8, subscriptionRank{tier: 0})
	loaded := route("loaded", 1, 2, subscriptionRank{tier: 1})
	unknown := &candidate{Host: "unknown", subscriptionRank: loaded.subscriptionRank}
	spare := route("spare", 0, 8, subscriptionRank{tier: 1, spare: true})
	larger := route("larger", 2, 8, loaded.subscriptionRank)
	tied := route("tied", 1, 4, loaded.subscriptionRank)
	overloaded := route("overloaded", 0, 8, loaded.subscriptionRank)
	overloaded.Skipped = "overloaded"
	laterReset := route("later-reset", 0, 8, subscriptionRank{tier: 1, resetAt: 100})
	routes := []*candidate{preferred, loaded, unknown, larger, tied, overloaded, laterReset, spare}
	rankHostLoad(routes)
	want := []*candidate{preferred, larger, unknown, tied, loaded, overloaded, laterReset, spare}
	for i := range want {
		if routes[i] != want[i] {
			t.Fatalf("route %d = %s, want %s", i, routes[i].Host, want[i].Host)
		}
	}
}

// T-FLT-419: a later managed subscription can put a fresh turn on the idle host.
func TestDispatchLoadPrefersIdleHostAcrossSubscriptions(t *testing.T) {
	rank := subscriptionRank{tier: 1}
	windows := &candidate{Host: "windows", Subscription: &candidateSubscription{ID: "fleet-codex-windows"},
		RunningAgents: ptr(int64(3)), EffectiveSlots: ptr(int64(8)), subscriptionRank: rank}
	mac := &candidate{Host: "owner-mac", Subscription: &candidateSubscription{ID: "fleet-secondary"},
		RunningAgents: ptr(int64(0)), EffectiveSlots: ptr(int64(8)), subscriptionRank: rank}
	overloaded := &candidate{Host: "pds18-native", Skipped: "overloaded",
		RunningAgents: ptr(int64(8)), EffectiveSlots: ptr(int64(8)), subscriptionRank: rank}
	limited := &candidate{Host: "owner-mac", Subscription: &candidateSubscription{ID: "fleet-primary"},
		Skipped: "rate limited", subscriptionRank: rank}
	routes := []*candidate{overloaded, windows, limited, mac}
	rankHostLoad(routes)
	if routes[0] != overloaded || routes[1] != mac || routes[2] != limited || routes[3] != windows {
		t.Fatal("the first eligible route should be the idle Mac on its available subscription")
	}
}

// FLT-80: a home survives transient pressure. An expired offline or update hold
// releases it with a forcing reason, and hard eligibility still applies to the alternate.
func TestDispatchContinuationHolds(t *testing.T) {
	const host = "owner-mac"
	const now = int64(10_000_000)
	k := &dispatchContext{hosts: map[string]dispatchHost{host: {ID: host}},
		persistedSeen: map[string]float64{host: float64(now - onlineMs - continuationHostWait)}}
	d := dispatchSpec{Last: ptr(host), LastAccount: ptr("home-account")}
	for _, tc := range []struct {
		name, reason string
		waitSince    *int64
		seen         float64
		held         bool
	}{
		{name: "capacity", reason: "concurrency", held: true},
		{name: "overloaded", reason: "overloaded", held: true},
		{name: "recent outage", reason: "offline", seen: float64(now - onlineMs), held: true},
		{name: "expired outage", reason: "offline", seen: k.persistedSeen[host]},
		{name: "new update", reason: "updating", held: true},
		{name: "expired update", reason: "updating", waitSince: ptr(now - continuationHostWait)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k.persistedSeen[host] = tc.seen
			cause := "host:" + host + ":" + tc.reason
			home := &candidate{Host: host, Subscription: &candidateSubscription{ID: "home-account"}, Cause: cause, Skipped: tc.reason}
			denied := &candidate{Host: "denied", Skipped: "missing grant"}
			alternate := &candidate{Host: "windows"}
			run := &dispatchExecution{CreatedAt: now, HomeUpdateWaitSince: tc.waitSince}
			got := (&App{}).placeContinuation([]*candidate{denied, alternate, home}, k, d, nil, run, now, false)
			if got[0] != home || got[0].HoldsHome != tc.held || denied.move != nil {
				t.Fatalf("unexpected home or denied route: %+v / %+v", got[0], denied)
			}
			if tc.held && alternate.move != nil || !tc.held && (alternate.move == nil || alternate.move.Cause != cause) {
				t.Fatalf("alternate move = %+v, want held=%v or cause=%s", alternate.move, tc.held, cause)
			}
		})
	}
}

// Production 2026-12-09: a home whose Antigravity sandbox write probe failed held its continuations with an
// eligible route on another host. A failed probe moves at once. Absence without a failed probe (restart,
// version change, invalidated proof) holds the home for continuationHostWait. A version gap still holds.
func TestDispatchContinuationSandboxWriteHome(t *testing.T) {
	const host = "windows"
	const now = int64(10_000_000)
	absent := antigravitySandboxWriteCause(host)
	const reason = host + " antigravity sandbox lacks write access to worktree and git directory"
	d := dispatchSpec{Last: ptr(host), LastAccount: ptr("home-account"), Harness: "antigravity"}
	for _, tc := range []struct {
		name, cause, reason string
		refused, alone      bool
		waitSince           *int64
		held                bool
	}{
		{name: "failed probe", cause: absent, reason: reason, refused: true},
		{name: "failed probe without alternate", cause: absent, reason: reason, refused: true, alone: true},
		{name: "probe pending", cause: absent, reason: reason, held: true},
		{name: "probe pending within the hold", cause: absent, reason: reason, waitSince: ptr(now - continuationHostWait + 1), held: true},
		{name: "probe never completed", cause: absent, reason: reason, waitSince: ptr(now - continuationHostWait)},
		{name: "executor version gap", cause: "host:" + host + ":workspace-version",
			reason: host + " executor lacks workspace-key-v1; update required", held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := &dispatchContext{hosts: map[string]dispatchHost{host: {ID: host}}, sandboxRefused: map[string]bool{host: tc.refused}}
			home := &candidate{Host: host, Subscription: &candidateSubscription{ID: "home-account"}, Cause: tc.cause, Skipped: tc.reason}
			denied := &candidate{Host: "denied", Skipped: "missing grant"}
			alternate := &candidate{Host: "pds18-native", Subscription: &candidateSubscription{ID: "fleet-antigravity-pds"}}
			if tc.alone {
				alternate.Skipped = "concurrency"
			}
			run := &dispatchExecution{CreatedAt: now, HomeProbeWaitSince: tc.waitSince}
			routes := (&App{}).placeContinuation([]*candidate{denied, home, alternate}, k, d, nil, run, now, false)
			best, wait, held := dispatchChoice(routes)
			switch move := alternate.move; {
			case tc.held:
				if best != nil || wait != home || held != home || !home.HoldsHome || move != nil {
					t.Fatalf("dispatch didn't hold the home: best=%+v wait=%+v held=%+v move=%+v", best, wait, held, move)
				}
			case tc.alone:
				// Nothing can take the run: it waits with the home's refusal as its reason, and no route is marked moved.
				if best != nil || wait != home || wait.Cause != absent || wait.Skipped != reason || held != nil || move != nil || denied.move != nil {
					t.Fatalf("dispatch didn't wait on the refused home: best=%+v wait=%+v held=%+v move=%+v", best, wait, held, move)
				}
			default:
				if best != alternate || held != nil || home.HoldsHome || denied.move != nil || move == nil ||
					move.Host != host || deref(move.Account) != "home-account" || move.Cause != tc.cause || move.Reason != tc.reason ||
					!strings.Contains(move.Note, "unpushed work may remain on "+host+" in the session worktree") {
					t.Fatalf("alternate didn't take the run with the capability move: best=%+v held=%+v move=%+v", best, held, move)
				}
			}
		})
	}
}

// A budget stop is reported as the wait reason ahead of the held home. The timed wait must still be seen, or its
// start is cleared on every pass and the hold never ends.
func TestDispatchSandboxWriteHomeHoldBesideBudgetStop(t *testing.T) {
	const host = "windows"
	k := &dispatchContext{hosts: map[string]dispatchHost{host: {ID: host}}}
	d := dispatchSpec{Last: ptr(host), LastAccount: ptr("home-account"), Harness: "antigravity"}
	routes := func() (home, stopped *candidate, cs []*candidate) {
		home = &candidate{Host: host, Subscription: &candidateSubscription{ID: "home-account"}, Cause: antigravitySandboxWriteCause(host), Skipped: "no proof"}
		stopped = &candidate{Host: "pds18-native", Skipped: "budget reached", Cause: "budget:b1:reached", Stop: true}
		return home, stopped, []*candidate{stopped, home}
	}
	home, stopped, cs := routes()
	cs = (&App{}).placeContinuation(cs, k, d, nil, &dispatchExecution{}, 0, false)
	if best, wait, held := dispatchChoice(cs); best != nil || wait != stopped || held != home || !probeWaits(cs) {
		t.Fatalf("budget stop beside a pending probe: best=%+v wait=%+v held=%+v timed=%v", best, wait, held, probeWaits(cs))
	}
	// A failed probe is not a timed wait.
	k.sandboxRefused = map[string]bool{host: true}
	_, _, cs = routes()
	if cs = (&App{}).placeContinuation(cs, k, d, nil, &dispatchExecution{}, 0, false); probeWaits(cs) {
		t.Fatal("a failed probe must not keep the hold start")
	}
}

func TestDispatchPausedHomeRoute(t *testing.T) {
	const host = "owner-mac"
	const cause = "host:" + host + ":paused"
	k := &dispatchContext{hosts: map[string]dispatchHost{host: {ID: host, Intake: ptr("paused")}}}
	d := dispatchSpec{Last: ptr(host)}
	for _, tc := range []struct {
		name string
		move bool
	}{
		{name: "safe alternate", move: true},
		{name: "protected home"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := &candidate{Host: host, Cause: cause, Skipped: host + " is Paused"}
			alternate := &candidate{Host: "windows"}
			routes := (&App{}).placeContinuation([]*candidate{alternate, home}, k, d, nil, &dispatchExecution{}, 0, tc.move)
			best, wait, held := dispatchChoice(routes)
			if tc.move {
				if best != alternate || alternate.move == nil || alternate.move.Cause != cause {
					t.Fatalf("alternate didn't receive the paused-home move: %+v", alternate.move)
				}
			} else if best != nil || wait != home || held != home {
				t.Fatalf("dispatch didn't wait for the paused home: best=%+v wait=%+v held=%+v", best, wait, held)
			}
			if route := string(jsonBytes(home)); strings.Contains(route, "\"holdsHome\"") || !strings.Contains(route, home.Skipped) {
				t.Fatalf("unexpected paused home route: %s", route)
			}
		})
	}
}

func TestAntigravitySandboxWriteCapabilityCheck(t *testing.T) {
	if !antigravityNeedsSandboxWrite(json.RawMessage(`{"settings":{"mode":"accept-edits","sandbox":true}}`)) {
		t.Fatal("expected accept-edits + sandbox=true to require AntigravitySandboxWrite")
	}
	if antigravityNeedsSandboxWrite(json.RawMessage(`{"settings":{"mode":"plan","sandbox":true}}`)) {
		t.Fatal("plan mode must not require AntigravitySandboxWrite")
	}
	if !contract.HasCapability([]string{string(contract.CapabilityAntigravitySandboxWriteV1)}, string(contract.CapabilityAntigravitySandboxWriteV1)) {
		t.Fatal("expected CapabilityAntigravitySandboxWriteV1 to match")
	}
	mc, missing := contract.MissingCapability([]string{string(contract.CapabilityStartAccessV1)}, contract.StartNeeds{AntigravitySandboxWrite: true})
	if !missing || mc != contract.CapabilityAntigravitySandboxWriteV1 {
		t.Fatalf("MissingCapability = (%q, %v), want (%q, true)", mc, missing, contract.CapabilityAntigravitySandboxWriteV1)
	}
	_, missing = contract.MissingCapability([]string{string(contract.CapabilityStartAccessV1), string(contract.CapabilityAntigravitySandboxWriteV1)}, contract.StartNeeds{AntigravitySandboxWrite: true})
	if missing {
		t.Fatal("host with CapabilityAntigravitySandboxWriteV1 should not be missing capability")
	}
}

// T-FLT-1115: a hard refusal at the native home must not mask an eligible alternate.
func TestDispatchHardHomeRefusal(t *testing.T) {
	const homeID = "owner-mac"
	k := &dispatchContext{hosts: map[string]dispatchHost{homeID: {ID: homeID}}}
	for _, tc := range []struct {
		code  RefusalCode
		cause string
	}{
		{RefusalHostPathMissing, "path-missing"},
		{RefusalHostTool, "tool:example"},
		{RefusalHostCapabilityVersion, "attachments-version"},
		{RefusalHostStartAccess, "start-access"},
		{RefusalHostWorktreeReadOnly, "worktree-readonly"},
	} {
		t.Run(string(tc.code), func(t *testing.T) {
			home := &candidate{Host: homeID}
			skipCandidate(home, tc.code, "host:"+homeID+":"+tc.cause, "home cannot run this work")
			alternate := &candidate{Host: "linux-worker"}
			d := dispatchSpec{Last: ptr(homeID), Branch: ptr(true)}
			routes := (&App{}).placeContinuation([]*candidate{alternate, home}, k, d, nil, &dispatchExecution{TaskID: ptr("fixture-task")}, 0, false)
			best, wait, held := dispatchChoice(routes)
			if best != alternate || wait != nil || held != nil || best.move == nil || best.move.Cause != home.Cause || best.move.Note == "" {
				t.Fatalf("hard refusal did not move the continuation: best=%+v wait=%+v held=%+v", best, wait, held)
			}
		})
	}
}
