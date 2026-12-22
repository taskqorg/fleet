package main

import (
	"strings"
	"testing"

	"fleet/contract"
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
