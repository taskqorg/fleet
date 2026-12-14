package main

import (
	"strings"
	"testing"
)

func TestReviewIndependenceReasons(t *testing.T) {
	win := &candidate{Reviewer: reviewCodex, reviewWriter: reviewCodex}
	cases := []struct {
		name  string
		other *candidate
		want  string
	}{
		{"none", nil, "No other agent kind is permitted"},
		{"standby", &candidate{Reviewer: reviewClaude, reviewRank: 1}, "standby"},
		{"account", &candidate{Reviewer: reviewClaude, reviewRank: 0}, "requested account ordering"},
		{"skipped", &candidate{Reviewer: reviewClaude, Skipped: "Waiting for Auto. Agent kind has no share for new conversations", Cause: balanceSharesCause}, "no share"},
	}
	for _, c := range cases {
		cs := []*candidate{win}
		if c.other != nil {
			cs = append(cs, c.other)
		}
		got := describeReviewIndependence(cs, win)
		if got == nil || !got.SameHarness || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
}

func TestZeroShareBackpressureAndBudget(t *testing.T) {
	if !shareExcludable(&candidate{}) || !shareExcludable(&candidate{Skipped: "busy", Cause: "host:x:concurrency"}) {
		t.Error("ready and saturated routes wait on the share")
	}
	if shareExcludable(&candidate{Skipped: "budget", Cause: "budget:reached"}) {
		t.Error("a reached stop budget keeps its reason")
	}
	if !reviewWaitsOnShares([]*candidate{{Cause: balanceSharesCause}}) || reviewWaitsOnShares([]*candidate{{Cause: "host:x:concurrency"}}) {
		t.Error("share wait detection")
	}
}
