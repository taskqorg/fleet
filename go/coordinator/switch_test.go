package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Requirement: fleet-people-access.md §6, a subscription at 100 % with no switchPct is skipped: it cannot run anyway.
// Risk: dispatch picks a full subscription and the run fails on the host
// (below 100 % with no switchPct it stays a candidate).
func TestFullSubscriptionWithoutSwitchPointIsSkipped(t *testing.T) {
	at := float64(nowMs() + 3600_000)
	reading := func(pct float64) []Reading {
		return []Reading{{Period: "5h", Pct: &pct, ResetsAt: &at, At: nowMs(), State: "known"}}
	}
	if got, _, _ := placementLimit(nil, reading(100), nowMs(), time.Minute); !strings.HasPrefix(got, "subscription full") {
		t.Fatalf("100 %% without switchPct: %q", got)
	}
	if got, _, _ := placementLimit(nil, reading(99), nowMs(), time.Minute); got != "" {
		t.Fatalf("99 %% without switchPct: %q", got)
	}
	if got, _, _ := placementLimit(ptr(80.0), reading(85), nowMs(), time.Minute); !strings.HasPrefix(got, "switch point 80") {
		t.Fatalf("switchPct 80: %q", got)
	}
	windows := append(reading(85), Reading{Period: "weekly", Pct: ptr(82.0), ResetsAt: ptr(at + 3600_000), At: nowMs() - 1000, State: "known"})
	if _, _, _, reset := placementLimitWithReset(ptr(80.0), windows, nowMs(), time.Minute); reset != int64(at+3600_000) {
		t.Errorf("a route blocked by two windows waits for the later reset: got %d, want %.0f", reset, at+3600_000)
	}
	blocked := []*candidate{
		{Harness: "codex", Host: "quota-host", Subscription: &candidateSubscription{ID: "limited"}, Skipped: "At switch point",
			Cause: "subscription:limited:limit", quotaResetAt: int64(at)},
		{Harness: "codex", Host: "standard-host", Skipped: "At concurrency limit", Cause: "host:standard-host:concurrency", quotaPassed: true},
	}
	if wait := observedDispatchQuotaWait(blocked[:1], blocked[0].Skipped, nowMs()); wait == nil {
		t.Error("a sole quota-blocked route should report the reset")
	}
	if wait := observedDispatchQuotaWait(blocked, blocked[0].Skipped, nowMs()); wait != nil {
		t.Errorf("an unmanaged route at capacity is a competing placement wait: %+v", wait)
	}
	blocked[1] = &candidate{Harness: "codex", Host: "offline-review-host", Reviewer: "codex",
		Skipped: "Offline before account admission", Cause: "host:offline-review-host:offline"}
	if wait := observedDispatchQuotaWait(blocked, blocked[0].Skipped, nowMs()); wait == nil {
		t.Error("a host refused before account admission cannot hide a known quota reset")
	}
}

func TestPlacementLimitRefreshAtReset(t *testing.T) {
	const now = 600_000
	reading := Reading{Period: "weekly", Pct: ptr(100.0), At: now - 1000, State: "known", ResetsAt: ptr(float64(now + 500))}
	if reason, _, due := placementLimit(nil, []Reading{reading}, now, time.Minute); reason == "" || !due.IsZero() {
		t.Fatalf("fresh full reading: skip %q, due %v", reason, due)
	}
	reading.State = "unknown"
	if reason, _, due := placementLimit(nil, []Reading{reading}, now+500, time.Minute); reason != "" || due.UnixMilli() != now+500 {
		t.Fatalf("expired full reading: skip %q, due %v", reason, due)
	}
}

func TestPlacementLimitReasonUsesTheBlockingObservation(t *testing.T) {
	readAt := time.Date(2026, 1, 2, 3, 4, 5, 678_000_000, time.UTC)
	resetAt := readAt.Add(30 * time.Minute).UnixMilli()
	blocking := Reading{Period: "5h", Pct: ptr(100.0), At: readAt.UnixMilli(), State: "known", ResetsAt: ptr(float64(resetAt))}
	later := Reading{Period: "weekly", Pct: ptr(95.0), At: readAt.Add(time.Second).UnixMilli(), State: "known", ResetsAt: ptr(float64(resetAt))}
	wantReason := "switch point 90 %; reading 100 % (5h), read 2026-01-02 03:04:05.678 UTC"
	check := func(now time.Time, want string, wantReset int64) {
		t.Helper()
		reason, _, _, reset := placementLimitWithReset(ptr(90.0), []Reading{blocking, later}, now.UnixMilli(), 5*time.Minute)
		if reason != want || reset != wantReset {
			t.Fatalf("got reason %q, reset %d; want %q, %d", reason, reset, want, wantReset)
		}
	}
	check(readAt.Add(2*time.Second), wantReason, resetAt)
	check(readAt.Add(5*time.Minute), wantReason, resetAt)
	check(readAt.Add(6*time.Minute+time.Millisecond),
		"switch point 90 %; reading 100 % (5h), stale 5h quota reading, read 2026-01-02 03:04:05.678 UTC", resetAt)

	blocking.At++
	blocking.ResetsAt = ptr(float64(resetAt + 1000))
	check(readAt.Add(5*time.Minute),
		"switch point 90 %; reading 100 % (5h), read 2026-01-02 03:04:05.679 UTC", resetAt+1000)
	check(time.UnixMilli(resetAt+1000), "", 0)

	blocking.At = 0
	check(readAt.Add(5*time.Minute), "switch point 90 %; reading 100 % (5h), reading time unknown", resetAt+1000)
}

// An unverified full reading can request a probe for the reporting account.
// A later verified reading supersedes it; expired evidence
// cannot remove an independent, current shared block.
func TestPlacementReadingsRetainLocalBlockingSignal(t *testing.T) {
	now := time.Now().UnixMilli()
	reset := float64(now + hourMs)
	expired := float64(now - 1)
	host := "windows"
	shared := Reading{Period: "weekly", Pct: ptr(20.0), At: now - hourMs, ResetsAt: &reset, State: "known", eventSeq: 10}
	local := Reading{Period: "weekly", Pct: ptr(100.0), At: now - hourMs, HostID: &host, ResetsAt: &reset, State: "known", eventSeq: 11}
	read := func(s, l Reading) (string, time.Time) {
		reason, _, due := placementLimit(nil, placementReadings([]Reading{s}, []Reading{l}, nil), now, 5*time.Minute)
		return reason, due
	}
	if blocked, due := read(shared, local); blocked == "" || due.IsZero() {
		t.Fatalf("local full reading should block and request a native probe: %q, %v", blocked, due)
	}
	shared.eventSeq = 12
	if blocked, due := read(shared, local); blocked != "" || due.IsZero() {
		t.Fatalf("the newer verified reading should allow placement and request refresh: %q, %v", blocked, due)
	}
	shared.Pct = ptr(100.0)
	local.eventSeq, local.ResetsAt, local.State = 13, &expired, "unknown"
	if blocked, _ := read(shared, local); blocked == "" {
		t.Fatal("an expired local signal removed a current verified block")
	}
}

// Requirement: stale nonblocking readings refresh, while a rejected group is blocked until reset.
func TestAntigravityPlacementQuota(t *testing.T) {
	now := int64(1_000_000)
	reading := currentLimitReading(json.RawMessage(`{"period":"5h-gemini-models","pct":9}`), nil,
		time.UnixMilli(now-6*60_000-1), 1, now)
	if periodMs(reading.Period) != 5*hourMs {
		t.Fatalf("stale five-hour reading: %+v", reading)
	}
	p := balancePeriod(reading, nil, limitOptions{now: now})
	if p.Reading.State != "stale" || deref(p.UnknownReason) != "read 6 min ago" || p.ExpectedUnused != nil {
		t.Fatalf("stale balancing period: %+v", p)
	}
	if reason, _, due := placementLimit(nil, []Reading{reading}, now, 5*time.Minute); reason != "" || due.IsZero() {
		t.Fatalf("stale 9%% reading: reason=%q due=%v", reason, due)
	}
	rejected := reading
	rejected.Pct, rejected.Status, rejected.ResetsAt = nil, ptr("rejected"), ptr(float64(now+1))
	if !rejected.appliesToModel("gemini-example") || rejected.appliesToModel("gpt-example") || !rejected.appliesToModel("") {
		t.Fatal("five-hour rejection routed to the wrong models")
	}
	const wantReason = "provider quota reached (5h-gemini-models), stale 5h-gemini-models quota reading, read 1970-01-01 00:10:39.999 UTC"
	if reason, block, _ := placementLimit(nil, []Reading{rejected}, now, 5*time.Minute); block == nil || block.State != "stale" || reason != wantReason {
		t.Fatalf("quota refusal: %q", reason)
	}
	if reason, _, _ := placementLimit(nil, []Reading{rejected}, now+1, 5*time.Minute); reason != "" {
		t.Fatalf("quota refusal continued after reset: %q", reason)
	}
}
