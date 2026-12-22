package main

import (
	"testing"
)

// Requirement: the limit column names the window closest to exhaustion: the highest percent used, of equal ones the one
// that resets first; readings that reset, are unknown or are older than the window never count. Risk (2026-11-26): the
// lowest percent was shown, so a fresh 5-hour window hid a nearly full weekly one.
func TestBindingPeriod(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	from := int64(1000)
	got := bindingPeriod([]Reading{
		{Period: "5h", Pct: f(3), ResetsAt: f(5e12), At: 2000, State: "known"},
		{Period: "week", Pct: f(94), ResetsAt: f(9e12), At: 2000, State: "known"},
		{Period: "month", Pct: f(99), At: 2000, State: "unknown"}, // reset: not shown
		{Period: "day", Pct: f(98), At: 500, State: "known"},      // older than the window
	}, from)
	if got.Period != "week" || *got.Pct != 94 {
		t.Fatalf("binding %+v, want week 94", got)
	}
	got = bindingPeriod([]Reading{
		{Period: "week", Pct: f(80), ResetsAt: f(9e12), At: 2000, State: "known"},
		{Period: "5h", Pct: f(80), ResetsAt: f(5e12), At: 2000, State: "known"},
	}, from)
	if got.Period != "5h" {
		t.Fatalf("equal percent: %+v, want 5h (resets first)", got)
	}
	if got = bindingPeriod(nil, from); got.Pct != nil {
		t.Fatalf("no readings: %+v", got)
	}
}
