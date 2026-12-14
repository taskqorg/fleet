package main

import (
	"strings"
	"testing"
)

// The Live balance line names why an account cannot be placed on (T-FLT-1039 item 5): none, stale or past-reset readings.
func TestBalanceReadingGap(t *testing.T) {
	now := int64(10_000_000_000)
	future, past := float64(now+3_600_000), float64(now-60_000)
	for _, c := range []struct {
		name     string
		readings []Reading
		want     string
	}{
		{"none", nil, "no quota reading yet"},
		{"fresh", []Reading{{At: now - 60_000, ResetsAt: &future}}, ""},
		{"stale", []Reading{{At: now - 20*60_000}}, "quota reading 20 min old"},
		{"past reset", []Reading{{At: now - 60_000, ResetsAt: &past}}, "from before its reset"},
		{"one usable of two", []Reading{{At: now - 20*60_000}, {At: now - 60_000}}, ""},
	} {
		got := balanceReadingGap(c.readings, now)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
