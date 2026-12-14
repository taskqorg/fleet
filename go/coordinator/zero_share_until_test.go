package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"fleet/contract"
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

// Requirement: a zero share needs an end time at most 7 days ahead; at the end time the earlier shares return with
// an audit row; every reader sees the end time and who set it; a pass crossing the end time reads the earlier
// shares. Risk: a temporary goal that outlives its harness preference and strands tasks.
func TestZeroShareEndsAndRestores(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner, member := e.ownerHeaders(), e.ownerHeaders()
	member["X-Fleet-Person"] = "member@trial.test"
	item := doc{"kind": "installation", "id": "balancing"}
	e.opInto(t, "balance_set", doc{"item": item, "field": "weights", "value": []int64{4, 4, 2}}, owner, &contract.BalanceSetReply{})

	now := nowMs()
	for name, request := range map[string]doc{
		"no until":       {"item": item, "field": "weights", "value": []int64{0, 0, 10}},
		"past until":     {"item": item, "field": "weights", "value": []int64{0, 0, 10}, "until": now - 1000},
		"eight days":     {"item": item, "field": "weights", "value": []int64{0, 0, 10}, "until": now + 8*24*time.Hour.Milliseconds()},
		"until reset":    {"item": item, "field": "weights", "value": []int64{0, 0, 10}, "until": "reset"},
		"dry run no end": {"item": item, "field": "weights", "value": []int64{0, 0, 10}, "dryRun": true},
	} {
		code, body := e.callJSON(t, "POST", "/api/ops/balance_set", request, owner)
		if code != 400 || !strings.Contains(strings.ToLower(fmt.Sprint(body)), "until") {
			t.Fatalf("%s: HTTP %d %v, want 400 naming until", name, code, body)
		}
	}
	var view contract.BalanceViewReply
	e.opInto(t, "balance_view", doc{}, owner, &view)
	if w := view.StageOne.Weights; w == nil || (*w)[2] != 2 {
		t.Fatalf("a refused change moved the shares: %+v", w)
	}

	until := now + 2*time.Minute.Milliseconds()
	e.opInto(t, "balance_set", doc{"item": item, "field": "weights", "value": []int64{0, 0, 10}, "until": until}, owner, &contract.BalanceSetReply{})
	for _, headers := range []map[string]string{owner, member} {
		e.opInto(t, "balance_view", doc{}, headers, &view)
		s := *view.StageOne
		if s.WeightsChange == nil || deref(s.WeightsChange.SetBy) == "" || s.WeightsChange.Until == nil || *s.WeightsChange.Until != until ||
			s.WeightsRestores == nil || (*s.WeightsRestores)[0] != 4 {
			t.Fatalf("reader %v sees no end time, setter and restored shares: %+v", headers["X-Fleet-Person"], s.WeightsChange)
		}
	}

	// A pass that crosses the end time reads the earlier shares before the sweep wrote them back.
	var k *dispatchContext
	q := &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail)}
	if err := e.app.store.Write(e.ctx, q, []string{GLOBAL}, func(q *Request) error {
		var err error
		if k, err = loadDispatchContext(q, e.ctx); err != nil {
			return err
		}
		if _, err = k.directorSettings(q, installationBalanceKey); err != nil {
			return err
		}
		before, err := k.effectiveShares(q, k.settings[installationBalanceKey], until-1)
		if err != nil || before.Weights == nil || (*before.Weights)[0] != 0 {
			t.Fatalf("shares before the end time: %+v (%v)", before.Weights, err)
		}
		if !k.shares.live {
			t.Fatalf("shares in force at read time must be marked live so a later claim re-ranks")
		}
		after, err := k.effectiveShares(q, k.settings[installationBalanceKey], until)
		if err != nil || after.Weights == nil || (*after.Weights)[0] != 4 {
			t.Fatalf("a pass crossing the end time placed with expired shares: %+v (%v)", after.Weights, err)
		}
		if k.shares.live {
			t.Fatalf("expired shares must not be marked live")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := expireBalanceSettings(e.ctx, e.app, until); err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "balance_view", doc{}, owner, &view)
	if w := view.StageOne.Weights; w == nil || (*w)[0] != 4 || (*w)[2] != 2 || view.StageOne.WeightsChange != nil && view.StageOne.WeightsChange.Until != nil {
		t.Fatalf("the earlier shares did not return: %+v %+v", w, view.StageOne.WeightsChange)
	}
	var audited int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='weights'
	 AND payload->>'reason'='Balance setting expired'`, installationBalanceTarget).Scan(&audited); err != nil || audited != 1 {
		t.Fatalf("expiry audit rows: %d (%v)", audited, err)
	}
}
