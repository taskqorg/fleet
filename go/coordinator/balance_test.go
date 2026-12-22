package main

import (
	"fmt"
	"testing"
)

// T-FLT-928: preview and placement must draw the same distribution, and
// unavailable kinds hand off their drawn share to the next eligible weight.
func TestBalanceWeightedStarts(t *testing.T) {
	weights := []int64{4, 4, 2}
	counts := map[string]int{}
	for i := range 1000 {
		id := fmt.Sprintf("conversation-%d", i)
		routes := func(blocked bool) []*candidate {
			claude := &candidate{Harness: "claude"}
			if blocked {
				claude.Skipped = "Mac is out"
			}
			return []*candidate{{Harness: "codex"}, {Harness: "antigravity"}, claude}
		}
		all := orderBalanceDraw(id, weights, routes(false))
		winner, _, _ := dispatchChoice(all)
		counts[winner.Harness]++

		limited := orderBalanceDraw(id, weights, routes(true))
		next, _, _ := dispatchChoice(limited)
		draw := describeBalanceDraw(limited, next)
		if draw.Kind != winner.Harness {
			t.Fatalf("draw changed with availability for %s: %+v, previous %s", id, draw, winner.Harness)
		}
		if winner.Harness == "claude" {
			if next.Harness != "codex" || draw.Reason != "Mac is out" {
				t.Fatalf("blocked Claude did not go to the next weight: winner %s, draw %+v", next.Harness, draw)
			}
		} else if next.Harness != winner.Harness {
			t.Fatalf("available draw was displaced for %s: %+v", id, draw)
		}
	}
	for i, kind := range balanceWeightKinds {
		want := int(weights[i] * 100)
		// 45 is about three standard deviations for a 40% share of 1,000 draws.
		if got := counts[kind]; got < want-45 || got > want+45 {
			t.Errorf("%s: got %d starts, want %d within sampling error", kind, got, want)
		}
	}
	t.Logf("1,000 starts: Codex %d, Antigravity %d, Claude %d", counts["codex"], counts["antigravity"], counts["claude"])
}
