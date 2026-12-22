package main

import (
	"testing"
	"time"
)

// Status-only provider events and expired windows must not be confused with a current numeric observation.
func TestReviewQuotaSignals(t *testing.T) {
	const now = 3_600_000
	future, past := float64(now+int(time.Hour.Milliseconds())), float64(now-1000)
	fresh := Reading{Period: "weekly", At: now - 20, ResetsAt: &future, State: "known", Status: ptr("allowed")}
	ignored := Reading{Period: "weekly-fable", Pct: ptr(100.0), At: now - 10, ResetsAt: &future, State: "known"}
	stale := Reading{Period: "unknown", At: now - 12_000_000, State: "unknown"}
	expired := Reading{Period: "weekly", At: now - 2000, ResetsAt: &past, State: "unknown", Pct: ptr(100.0)}
	for _, tc := range []struct {
		name      string
		reading   []Reading
		threshold *float64
		wait      bool
	}{
		{"status is current at the provider threshold", []Reading{fresh, ignored, stale}, nil, false},
		{"status cannot prove a lower numeric threshold", []Reading{fresh}, ptr(90.0), true},
		{"elapsed reset alone is not evidence", []Reading{expired}, nil, true},
		{"a current observation after reset restores eligibility", []Reading{expired, fresh}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, _, probe := reviewQuota(tc.threshold, tc.reading, now, time.Minute, "sonnet")
			if (reason != "") != tc.wait || probe.IsZero() == tc.wait {
				t.Fatalf("wait %q, probe %v, want wait %v", reason, probe, tc.wait)
			}
		})
	}
}

// Both the pinned legacy step and the role-based replacement retain Fleet's Auto placement.
func TestFleetReviewPipelineRole(t *testing.T) {
	run := &runRecord{FleetReview: true, ProjectID: new(fleetReviewProject)}
	for _, step := range []pipelineDefStep{
		{ID: "review", Kind: "agent", Profile: claudeReviewProfile, Output: jsonBytes(pipelineReviewReply)},
		{ID: "review", Kind: "agent", Role: "reviewer", Profile: codexReviewProfile, Output: jsonBytes(pipelineReviewReply)},
	} {
		if pipelineReviewerChoice(run, &step) != reviewAuto {
			t.Fatalf("Fleet review step with fallback %s lost Auto placement", step.Profile)
		}
	}
}

func TestReviewStartBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		body doc
		want bool
	}{
		{"reviewer auto", doc{"reviewer": "auto"}, true},
		{"reviewer claude", doc{"reviewer": "claude"}, true},
		{"reviewer codex", doc{"reviewer": "codex"}, true},
		{"role reviewer", doc{"role": "reviewer"}, true},
		{"preset review", doc{"preset": "review"}, true},
		{"profileId claude-reviewer", doc{"profileId": claudeReviewProfile}, true},
		{"profileId codex-reviewer", doc{"profileId": codexReviewProfile}, true},
		{"role coder", doc{"role": "coder"}, false},
		{"preset implement", doc{"preset": "implement"}, false},
		{"profileId claude-coder", doc{"profileId": "claude-coder"}, false},
		{"empty", doc{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := reviewStartBody(jsonBytes(tc.body)); got != tc.want {
				t.Fatalf("reviewStartBody(%s) = %t, want %t", tc.name, got, tc.want)
			}
		})
	}
}
