package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// Requirement: a run on another host than the session's last run starts a fresh native session.
// Risk: the executor refuses to resume a native session that lives on another host, on every run.
func TestNativeForOtherHost(t *testing.T) {
	native, mac := ptr("01a20ebe"), ptr("owner-mac")
	if got := nativeFor(native, mac, "owner-mac"); got != native {
		t.Fatalf("same host: %v", got)
	}
	if got := nativeFor(native, mac, "pds18-native"); got != nil {
		t.Fatalf("other host: got native session ID %q, want it omitted", *got)
	}
	if got := nativeFor(native, nil, "pds18-native"); got != native {
		t.Fatalf("no last host: %v", got)
	}
	if got := nativeFor(ptr(""), mac, "owner-mac"); got != nil {
		t.Fatalf("empty ID: got %q, want it omitted", *got)
	}
}

// Requirement: a run under another subscription than the one its native session lives under starts a fresh one.
// Risk: the executor refuses the resume ("native account/session binding mismatch") on every run: 42 failed launches
// in 48 hours.
func TestAccountMovedDropsNative(t *testing.T) {
	a, b := &resolvedAccount{AccountID: "a"}, &resolvedAccount{AccountID: "b"}
	if accountMoved("a", a) || accountMoved("", b) || accountMoved("a", nil) {
		t.Fatal("the same, an unknown last or an unbound account must keep the native session")
	}
	if !accountMoved("a", b) {
		t.Fatal("another account kept the native session")
	}
}

// Requirement: docs/designs/fleet-conversations.md#rules: a continuation keeps its host and its account; it changes
// account only when its last one cannot serve.
// Risk: a bot's conversation rotates accounts on every wake and loses its native session each time (C-FLT-592: 45
// handoffs, all account changes).
func TestParkRankKeepsHostAndAccount(t *testing.T) {
	sub := func(id string) *candidateSubscription { return &candidateSubscription{ID: id} }
	out := []*candidate{{Host: "pds18", Subscription: sub("a")}, {Host: "mac", Subscription: sub("a")}, {Host: "mac", Subscription: sub("b")}}
	k := &dispatchContext{hosts: map[string]dispatchHost{"mac": {ID: "mac", Intake: ptr("spare")}}}
	got := (&App{}).placeContinuation(out, k, dispatchSpec{Last: ptr("mac"), LastAccount: ptr("b")}, nil, &dispatchExecution{}, 0, false)
	if got[0].Host != "mac" || got[0].Subscription.ID != "b" || !got[0].isHome {
		t.Fatalf("first route = %+v, want the previous mac/b login", got[0])
	}
	if got := effectiveAccountID([]byte(`{"accountId":"b","binding":"x"}`)); got != "b" {
		t.Fatalf("effectiveAccountID = %q", got)
	}
	if got := effectiveAccountID([]byte(`{"binding":"x","legacy":true}`)); got != "" {
		t.Fatalf("legacy effectiveAccountID = %q", got)
	}
}

// Requirement: a host_move handoff stays within its budget however long the conversation is.
// Risk: a PM session moved between hosts again and again starts each run with its whole history.
func TestHostMoveHandoffIsBounded(t *testing.T) {
	turns := make([]agentTurn, 40)
	for i := range turns {
		turns[i] = agentTurn{harness: "codex", state: "succeeded", user: strings.Repeat("x", 3000), assistant: []string{"ok"}}
	}
	out := renderHandoff(turns, "host_move", "session s on owner-mac")
	if n := len([]rune(out)); n > hostMoveRunes || !strings.Contains(out, "local commits are not here") || !strings.Contains(out, "Only the last 12 of 40 turns") {
		t.Fatalf("host_move handoff: %d runes", n)
	}
	uncertain := agentTurn{harness: "codex", state: "unconfirmed", user: strings.Repeat("中", hostMoveRunes) + "end of history"}
	out = renderHandoff(append(turns, uncertain), "native_reset", "session s")
	if n := len([]rune(out)); n > hostMoveRunes || !strings.Contains(out, "[codex, unconfirmed]\nExcerpt: …") ||
		!strings.HasSuffix(out, "end of history") {
		t.Fatalf("native_reset lost the shortened turn or its outcome (%d runes)", n)
	}
}

// Requirement: docs/designs/fleet-host-cleanup.md#6-host-saturation: swap use above ruleSwapUsedShare of swap total
// overloads a host whatever its free memory; the reason names swap, free memory and the top three consumers, from a
// poll's load and from a heartbeat span's fleet.* attributes alike.
// Risk: a host with full swap keeps taking work, or waits it with a reason that does not say what holds its memory.
func TestHostOverloadReasonSwapAndTopConsumers(t *testing.T) {
	const gib = 1 << 30
	poll := hostLoadFromContract(&contract.HostLoad{Load1: ptr(2.0), Cpus: ptr(int64(8)), MemFree: ptr(0.03 * 32 * gib), MemTotal: ptr(32.0 * gib),
		SwapUsed: ptr(37.0 * gib), SwapTotal: ptr(38.0 * gib), Top: []contract.HostConsumer{
			{Pid: 1, Command: "com.apple.Virtualization.VirtualMachine", MemBytes: 20 * gib},
			{Pid: 2, Command: "postgres", MemBytes: 2 * gib, Fleet: ptr(true)},
			{Pid: 3, Command: "node", MemBytes: 1 * gib},
			{Pid: 4, Command: "go", MemBytes: 0.5 * gib},
		}}, 1000)
	// Low free memory refuses placement; swap above 80% and the top consumers are named.
	want := "owner-mac is overloaded (free memory 3% below 5%, swap 37/38 GB); top: com.apple.Virtualization.VirtualMachine 20 GB, postgres 2 GB (fleet), node 1 GB"
	if got := hostOverloadReason("owner-mac", poll, 1000); got != want {
		t.Fatalf("poll reason = %q, want %q", got, want)
	}
	span := spanHostLoad(&obs.Span{Start: time.UnixMilli(1000).UTC().Format(obs.TimeFormat), Load1: ptr(2.0), MemFree: ptr(0.03 * 32 * gib), Attrs: map[string]string{
		"fleet.cpus": "8", "fleet.mem_total": "34359738368", "fleet.swap_used": "39728447488", "fleet.swap_total": "40802189312",
		"fleet.top": "com.apple.Virtualization.VirtualMachine:20480,postgres:2048*,node:1024,go:512"}}, 1000)
	if got := hostOverloadReason("owner-mac", span, 1000); got != want {
		t.Fatalf("span reason = %q, want %q", got, want)
	}
	// Swap alone never refuses placement: macOS keeps swap after pressure passes.
	poll.MemFree = ptr(0.25 * 32 * gib)
	if got := hostOverloadReason("owner-mac", poll, 1000); got != "" {
		t.Fatalf("swap with free memory: reason = %q", got)
	}
	// Swap at 80% is not named.
	poll.MemFree, poll.SwapUsed = ptr(0.03*32*gib), ptr(0.8*38*gib)
	if got := hostOverloadReason("owner-mac", poll, 1000); !strings.HasPrefix(got, "owner-mac is overloaded (free memory 3% below 5%); top: ") {
		t.Fatalf("memory reason = %q", got)
	}
}

// Requirement: paceUpdate keeps the changedIn skip (no unnecessary restarts on UI/docs commits) while offering
// changed releases immediately without time-window or idle deferral.
func TestPaceUpdateKeepsChangedInSkipAndOffersImmediately(t *testing.T) {
	target := "1.261127.12"
	var rel releaseInfo
	rel.Executor.ChangedIn = "1.261127.10"
	rel.Executor.UrgentIn = "1.261127.8"

	unchangedHost := "1.261127.10"
	p := paceUpdate(&target, rel, &unchangedHost)
	if p.target != nil || p.view == nil || p.view.State != contract.UpdatePacingStateCurrent {
		t.Fatalf("unchanged host should skip update: %+v", p)
	}

	olderNormal := "1.261127.9"
	p = paceUpdate(&target, rel, &olderNormal)
	if p.target == nil || *p.target != target || p.view == nil || p.view.State != contract.UpdatePacingStateOffered || p.view.Class != contract.UpdatePacingClassNormal {
		t.Fatalf("changed host should be offered immediately: %+v", p)
	}

	olderUrgent := "1.261127.7"
	p = paceUpdate(&target, rel, &olderUrgent)
	if p.target == nil || *p.target != target || p.view == nil || p.view.State != contract.UpdatePacingStateOffered || p.view.Class != contract.UpdatePacingClassImmediate {
		t.Fatalf("urgent host should be offered immediately: %+v", p)
	}
}

// Both thresholds are checked. Missing and stale disk observations cannot
// assert pressure, and a known zero is full.
func TestHostOverloadAfterDiskSweep(t *testing.T) {
	for _, tc := range []struct {
		free, total *float64
		want        bool
	}{
		{ptr(29e9), ptr(100e9), true},
		{ptr(35e9), ptr(1000e9), true},
		{ptr(0.0), ptr(100e9), true},
		{ptr(30e9), ptr(600e9), false},
		{nil, ptr(100e9), false},
	} {
		load := hostLoadFromContract(&contract.HostLoad{DiskFree: tc.free, DiskTotal: tc.total}, 1000)
		if got := strings.Contains(hostOverloadReason("fixture", load, 1000), "free disk"); got != tc.want {
			t.Fatalf("post-sweep reason=%v, want %v", got, tc.want)
		}
		if got := hostOverloadReason("fixture", load, 1000+hostLoadStaleMs); got != "" {
			t.Fatalf("stale disk reading prevented placement: %q", got)
		}
	}
}

// A host whose install waits for its runs to end keeps taking work; only the executor's own fence closes it.
func TestPendingInstallKeepsHostOpen(t *testing.T) {
	var pending, fenced, done hostSeen
	for raw, o := range map[string]*hostSeen{
		`{"version":"1.261208.15","update":{"state":"pending","version":"1.261208.16","at":"2026-12-08T12:06:00Z"}}`:                                    &pending,
		`{"version":"1.261208.15","drain":{"fenced":true,"target":"1.261208.16","since":"2026-12-08T12:06:00Z","waitsFor":[]}}`:                         &fenced,
		`{"version":"1.261208.16","drain":{"fenced":true,"target":"1.261208.16","since":"2026-12-08T12:06:00Z","waitsFor":[]},"update":{"state":"ok"}}`: &done,
	} {
		if err := lenientDecode([]byte(raw), o); err != nil {
			t.Fatal(err)
		}
	}
	if got := pending.fencedFor(); got != "" {
		t.Fatalf("pending install closed the host for %q", got)
	}
	if got := fenced.fencedFor(); got != "1.261208.16" {
		t.Fatalf("executor fence = %q", got)
	}
	if got := done.fencedFor(); got != "" {
		t.Fatalf("installed host still closed for %q", got)
	}
}
