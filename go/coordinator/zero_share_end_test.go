package main

import (
	"fmt"
	"strings"
	"testing"

	"fleet/contract"
)

// T-FLT-1018: a zero share needs an end time, at most 7 days ahead, and expires like a harness preference.
func TestZeroShareNeedsEndAndExpires(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	item := doc{"kind": "installation", "id": "balancing"}
	set := func(value []int, extra doc) (int, map[string]any) {
		body := doc{"item": item, "field": "weights", "value": value}
		for k, v := range extra {
			body[k] = v
		}
		return e.callJSON(t, "POST", "/api/ops/balance_set", body, h)
	}
	if code, got := set([]int{0, 0, 10}, nil); code != 400 || !strings.Contains(strings.ToLower(fmt.Sprint(got)), "until") {
		t.Fatalf("zero share without until = %d %v, want 400 naming until", code, got)
	}
	if code, got := set([]int{0, 0, 10}, doc{"until": nowMs() + 8*24*hourMs}); code != 400 {
		t.Fatalf("zero share 8 days ahead = %d %v, want 400", code, got)
	}
	if code, got := set([]int{4, 3, 3}, nil); code != 200 {
		t.Fatalf("shares without a zero need no end: %d %v", code, got)
	}
	until := nowMs() + 2*60*1000
	var reply contract.BalanceSetReply
	e.opInto(t, "balance_set", doc{"item": item, "field": "weights", "value": []int{0, 0, 10}, "until": until}, h, &reply)
	var view contract.BalanceViewReply
	e.opInto(t, "balance_view", doc{}, h, &view)
	c := view.StageOne.WeightsChange
	if c == nil || c.Until == nil || *c.Until != until || c.SetBy == nil || view.StageOne.WeightsRestore == nil || (*view.StageOne.WeightsRestore)[0] != 4 {
		t.Fatalf("balance_view shows %+v restore %v, want the end time, the setter and the earlier shares", c, view.StageOne.WeightsRestore)
	}
	if err := expireBalanceSettings(e.ctx, e.app, until+1); err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "balance_view", doc{}, h, &view)
	if w := view.StageOne.Weights; w == nil || (*w)[0] != 4 || (*w)[1] != 3 || (*w)[2] != 3 {
		t.Fatalf("shares after the end time = %v, want the earlier 4/3/3", w)
	}
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='weights' AND payload->>'reason'='Balance setting expired'`, installationBalanceTarget).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("expiry audit records = %d, want 1", n)
	}
}

// T-FLT-1018 placement table: a zero-share kind that can start takes a task whose shared kinds are all unusable;
// a paused subscription never does.
func TestZeroShareOverrideRows(t *testing.T) {
	weights := []int64{0, 0, 10}
	routes := func(claude, codex string) []*candidate {
		return []*candidate{{Harness: "codex", Skipped: codex}, {Harness: "antigravity", Skipped: "Antigravity is out"}, {Harness: "claude", Skipped: claude}}
	}
	t.Run("no route with a share: the ready zero kind takes the task", func(t *testing.T) {
		cs := orderBalanceDraw("conversation-1", weights, routes("No subscription applies", ""))
		best, _, _ := dispatchChoice(cs)
		if best == nil || best.Harness != "codex" {
			t.Fatalf("best = %+v, want codex", best)
		}
		draw := describeBalanceDraw(cs, best)
		if !draw.Override || !strings.Contains(draw.Reason, "No subscription applies") {
			t.Fatalf("draw = %+v, want the override and why", draw)
		}
	})
	t.Run("a paused zero-share subscription still waits", func(t *testing.T) {
		cs := orderBalanceDraw("conversation-1", weights, routes("No subscription applies", "Subscription is paused"))
		if best, wait, _ := dispatchChoice(cs); best != nil || wait == nil {
			t.Fatalf("best = %+v wait = %+v, want a wait", best, wait)
		}
	})
	t.Run("a saturated kind with a share keeps the wait", func(t *testing.T) {
		cs := orderBalanceDraw("conversation-1", weights, routes("Host is busy", ""))
		for _, c := range cs {
			if c.Harness == "claude" {
				c.Cause = "host:h:concurrency"
			}
		}
		if best, _, _ := dispatchChoice(cs); best != nil && best.Harness == "codex" {
			t.Fatalf("a saturated kind with a share was overridden: %+v", best)
		}
	})
	t.Run("a kind with a share that is updating does not hold the task", func(t *testing.T) {
		cs := orderBalanceDraw("conversation-1", weights, routes("Host is updating", ""))
		for _, c := range cs {
			if c.Harness == "claude" {
				c.Cause = "host:h:updating"
			}
		}
		if best, _, _ := dispatchChoice(cs); best == nil || best.Harness != "codex" {
			t.Fatalf("best = %+v, want codex", best)
		}
	})
	t.Run("a kind with a share that can start wins", func(t *testing.T) {
		cs := orderBalanceDraw("conversation-1", weights, routes("", ""))
		if best, _, _ := dispatchChoice(cs); best == nil || best.Harness != "claude" {
			t.Fatalf("best = %+v, want claude", best)
		}
	})
}
