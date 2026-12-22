package main

import (
	"testing"
)

// Requirement (work-allocation.md, Zero share override): when every kind with a share is unusable, a ready route of
// a zero-share kind takes the start and the decision records it; a saturated kind keeps the wait; a paused route is
// never taken. Risk: a task left without a route by a share that was meant to be temporary.
func TestZeroShareOverrideRows(t *testing.T) {
	claudeOnly := []int64{0, 0, 10}
	ready := func() []*candidate { return []*candidate{{Harness: "codex"}, {Harness: "antigravity"}} }
	with := func(claude ...*candidate) []*candidate { return append(claude, ready()...) }
	cases := []struct {
		name     string
		routes   []*candidate
		override bool
		winner   string // empty: the start keeps waiting
	}{
		{"claude ready: no override", with(&candidate{Harness: "claude"}), false, "claude"},
		{"claude subscription paused", with(&candidate{Harness: "claude", Skipped: "Paused", Cause: "subscription:s:paused"}), true, "codex"},
		{"claude out of quota", with(&candidate{Harness: "claude", Skipped: "Limit", Cause: "subscription:s:limit"}), true, "codex"},
		{"claude host offline", with(&candidate{Harness: "claude", Skipped: "Offline", Cause: "host:h:offline"}), true, "codex"},
		{"claude host updating", with(&candidate{Harness: "claude", Skipped: "Updating", Cause: "host:h:updating"}), true, "codex"},
		{"no subscription applies", with(&candidate{Harness: "claude", Skipped: "None", Cause: "director:alex:fleet:claude"}), true, "codex"},
		{"claude subscription lacks the model", with(&candidate{Harness: "claude", Skipped: "No model", Cause: "subscription:s:model:sonnet"}), true, "codex"},
		{"claude has no route at all", ready(), true, "codex"},
		{"claude model placeholder: no compatible host and subscription", with(&candidate{Harness: "claude", Skipped: "No compatible host and subscription", Cause: "placement:model-class:coding:claude", noRoute: true}), true, "codex"},
		{"claude saturated by concurrency keeps the wait", with(&candidate{Harness: "claude", Skipped: "Full", Cause: "host:h:concurrency"}), false, ""},
		{"claude saturated by load keeps the wait", with(&candidate{Harness: "claude", Skipped: "Busy", Cause: "host:h:overloaded"}), false, ""},
		{"one claude route saturated, one paused: keeps the wait", with(
			&candidate{Harness: "claude", Skipped: "Full", Cause: "host:h:concurrency"},
			&candidate{Harness: "claude", Skipped: "Paused", Cause: "subscription:s2:paused"}), false, ""},
		{"zero-share kind paused too: a pause is not bypassed", []*candidate{
			{Harness: "claude", Skipped: "Paused", Cause: "subscription:s:paused"},
			{Harness: "codex", Skipped: "Paused", Cause: "subscription:c:paused"}}, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := orderBalanceDraw("conversation-1", claudeOnly, c.routes)
			winner, _, _ := dispatchChoice(got)
			if (winner != nil && winner.Harness != c.winner) || (winner == nil && c.winner != "") {
				t.Fatalf("winner %+v, want %q", winner, c.winner)
			}
			if winner == nil {
				return
			}
			draw := describeBalanceDraw(got, winner)
			if winner.shareOverride != c.override || draw == nil || draw.Override != c.override {
				t.Fatalf("override %v, draw %+v, want %v", winner.shareOverride, draw, c.override)
			}
			if c.override && draw.Kind != "claude" {
				t.Fatalf("the draw must keep the drawn kind: %+v", draw)
			}
		})
	}
}
