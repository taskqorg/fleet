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

// Only accounts that could take the queued work are named: a paused account, another kind's account and a kind that
// never reports quota stay silent (T-FLT-1039 item 5, review of #2207).
func TestBalanceReadingGapsOnlyAccountsThatCanTake(t *testing.T) {
	now := int64(10_000_000_000)
	acct := func(id, harness, intake string, project *string) dispatchAccountRec {
		a := dispatchAccountRec{ID: id, Name: ptr(id), Harness: ptr(harness), ProjectID: project}
		if intake != "" {
			a.Intake = ptr(intake)
		}
		return a
	}
	k := &dispatchContext{
		accounts: []dispatchAccountRec{
			acct("claude-fresh", "claude", "", nil),
			acct("claude-silent", "claude", "", nil),
			acct("claude-other-project", "claude", "", ptr("cs")),
			acct("ag-paused", "antigravity", "paused", nil),
			acct("ag-live", "antigravity", "", nil),
			acct("codex-never", "codex", "", nil),
		},
		readings: map[string][]Reading{
			"claude-fresh": {{At: now - 60_000}},
			"ag-live":      {{At: now - 60_000}},
		},
		quotaAliases: map[string]string{},
	}
	got := balanceReadingGaps(k, "", []balanceNeed{{harness: "claude", project: "fleet"}, {harness: "antigravity", project: "fleet"}, {harness: "codex", project: "fleet"}}, now)
	if len(got) != 1 || !strings.HasPrefix(got[0], "claude-silent: no quota reading") {
		t.Fatalf("named %q, want only claude-silent", got)
	}
	if got := balanceReadingGaps(k, "", nil, now); len(got) != 0 {
		t.Fatalf("nothing queued named %q", got)
	}
}
