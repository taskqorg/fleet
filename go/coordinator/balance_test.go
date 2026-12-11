package main

import (
	"testing"

	"fleet/contract"
)

// FLT-56 / B4: each quota window uses the subscription_limits burn rate through its own reset.
// An unavailable reading, reset or burn measurement must never look like measured zero.
func TestBalanceExpectedUnused(t *testing.T) {
	const now = 10 * hourMs
	o := limitsDefaults(now)
	history := []limitObs{
		{at: now - 4*hourMs, pct: ptr(90.0)}, // Outside the burn window.
		{at: now - 2*hourMs, pct: ptr(90.0)},
		{at: now - hourMs, pct: ptr(10.0)}, // The reset itself consumes no quota.
		{at: now, pct: ptr(40.0)},          // 30 points in the 3h window = 10 per hour.
	}
	for _, tc := range []struct {
		name       string
		pct, reset *float64
		history    []limitObs
		want       *float64
	}{
		{"short period", ptr(40.0), ptr(float64(now + 2*hourMs)), history, ptr(40.0)},
		{"long period", ptr(40.0), ptr(float64(now + 8*hourMs)), history, ptr(-20.0)},
		{"exactly spent", ptr(40.0), ptr(float64(now + 6*hourMs)), history, ptr(0.0)},
		{"observed zero burn", ptr(10.0), ptr(float64(now + 2*hourMs)), history[1:3], ptr(90.0)},
		{"missing reading", nil, nil, nil, nil},
		{"missing reset", ptr(40.0), nil, history, nil},
		{"missing burn", ptr(40.0), ptr(float64(now + hourMs)), history[3:], nil},
		{"expired", ptr(40.0), ptr(float64(now)), history, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := balancePeriod(Reading{Period: "5h", Pct: tc.pct, ResetsAt: tc.reset, At: now, State: "known"}, tc.history, o)
			if (got.ExpectedUnused == nil) != (tc.want == nil) ||
				(tc.want != nil && *got.ExpectedUnused != *tc.want) {
				t.Fatalf("expectedUnused = %v, want %v", got.ExpectedUnused, tc.want)
			}
			if (got.UnknownReason != nil) != (tc.want == nil) {
				t.Errorf("unknownReason = %v with expectedUnused = %v", got.UnknownReason, got.ExpectedUnused)
			}
		})
	}
}

func TestBalanceHostLoad(t *testing.T) {
	const now int64 = 2 * hostLoadStaleMs
	sample := &hostLoadObservation{
		UpdatedAt: now, Cpus: ptr(int64(8)), Load1: ptr(0.0), MemTotal: ptr(32.0),
		DiskFree: ptr(15.0), DiskTotal: ptr(40.0), DiskSampleAt: now - hostLoadStaleMs,
	}
	got := balanceHostLoad(sample, now)
	if got.Cpus == nil || *got.Cpus != 8 || got.Load1 == nil || *got.Load1 != 0 || got.MemTotal == nil ||
		got.MemFree != nil || got.DiskFree != nil || got.DiskTotal != nil {
		t.Fatalf("load lost observed zero or used stale disk data: %+v", got)
	}
	sample.DiskSampleAt++
	if got := balanceHostLoad(sample, now); got.DiskFree == nil || *got.DiskFree != 15 || got.DiskSampleAt == nil {
		t.Fatalf("fresh disk sample unavailable: %+v", got)
	}
	if got := balanceHostLoad(sample, now+hostLoadStaleMs); got.At != nil || got.Cpus != nil || got.DiskFree != nil {
		t.Fatalf("stale host observation reported as current: %+v", got)
	}
}

func TestBalancePreviewScopesWaitDetails(t *testing.T) {
	k := &dispatchContext{hosts: map[string]dispatchHost{"visible": {ID: "visible"}}}
	before := []*candidate{{Host: "visible", Harness: "claude"}}
	after := []*candidate{{Host: "visible", Harness: "claude", Skipped: "Subscription is bound elsewhere on hidden-host",
		Cause: "host:visible:subscription:claude"}}
	scoped, changed := balancePlacementPreview("queued", before, after, k, true)
	if !changed || scoped.After != nil || deref(scoped.Reason) != "No eligible route" {
		t.Fatalf("scoped wait exposed routing details: %+v", scoped)
	}
	full, _ := balancePlacementPreview("queued", before, after, k, false)
	if deref(full.Reason) != after[0].Skipped {
		t.Fatalf("full access lost the wait reason: %+v", full)
	}
}

// B5: a director's temporary narrowing can expire between ranking and journal cleanup.
func TestInstallationBalancePrecedence(t *testing.T) {
	now := int64(100)
	for _, tc := range []struct {
		name              string
		install, personal contract.BalancePreferenceSetting
		want              contract.BalancePreference
		source            string
	}{
		{"inherit", contract.BalancePreferenceSetting{Value: "prefer"}, contract.BalancePreferenceSetting{}, "prefer", "inherited"},
		{"narrow", contract.BalancePreferenceSetting{Value: "prefer"}, contract.BalancePreferenceSetting{Value: "avoid"}, "avoid", "own"},
		{"promote allowed", contract.BalancePreferenceSetting{}, contract.BalancePreferenceSetting{Value: "prefer"}, "prefer", "own"},
		{"respect avoid", contract.BalancePreferenceSetting{Value: "avoid"}, contract.BalancePreferenceSetting{Value: "prefer"}, "avoid", "inherited"},
		{"expiry inherits", contract.BalancePreferenceSetting{Value: "prefer"}, contract.BalancePreferenceSetting{Value: "avoid", Until: &now}, "prefer", "inherited"},
		{"expiry restores personal", contract.BalancePreferenceSetting{Value: "prefer"}, contract.BalancePreferenceSetting{Value: "default", Until: &now, Fallback: ptr(contract.BalancePreferenceAvoid)}, "avoid", "own"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := scopedBalancePreferenceView(tc.install, tc.personal, now)
			if p.Value != tc.want || deref(p.Source) != tc.source {
				t.Fatalf("effective preference %s (%s), want %s (%s)", p.Value, deref(p.Source), tc.want, tc.source)
			}
		})
	}
}
