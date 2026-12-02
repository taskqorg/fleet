package main

import (
	"encoding/json"
	"testing"
	"time"

	"fleet/contract"
)

// opInto: POST /api/ops/<op> as headers say, decoded into out; any status but 200 fails the test.
func (e *testCoordEnv) opInto(t *testing.T, op string, body any, headers map[string]string, out any) {
	t.Helper()
	code, got := e.callJSON(t, "POST", "/api/ops/"+op, body, headers)
	if code != 200 {
		t.Fatalf("%s = %d %v", op, code, got)
	}
	raw, _ := json.Marshal(got)
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("%s reply: %v", op, err)
	}
}

// The chart read partitions overlapping intervals once, counts a shared release once,
// and preserves unknowns when a run or site observation crosses the evidence boundary.
func TestLiveTriad(t *testing.T) {
	e := openTestCoordinator(t, false)
	write := func(query string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	from := time.Now().UTC().Truncate(time.Hour).Add(-4 * time.Hour)
	at := func(minutes int) time.Time { return from.Add(time.Duration(minutes) * time.Minute) }
	stamp := func(minutes int) string { return at(minutes).Format(time.RFC3339) }

	write(`INSERT INTO delivery_history_state(id,project_id,backfilled,installs_from,refreshed_at)
	       VALUES('delivery-history','fleet',true,$1,$2)`, stamp(0), stamp(180))
	write(`INSERT INTO delivery_site_observation(first_seen,last_seen,covered_from,coordinator_version,ui_version,project_id)
	       VALUES($1,$2,$1,'1','1','fleet')`, at(0), at(120))
	write(`INSERT INTO delivery_release(id,tag,payload,project_id)
	       VALUES('fixture-release','fixture-release',$1,'fleet')`,
		map[string]any{"tag": "fixture-release", "target": "fixture-target", "published": stamp(38), "uiOnSite": stamp(40)})
	for i, task := range []string{"triad-first", "triad-retry"} {
		number := i + 1
		write(`INSERT INTO task(id,project_id,title,created_at) VALUES($1,'fleet',$1,$2)`, task, at(-10))
		write(`INSERT INTO session(id,project_id,task_id,directed_by) VALUES($1,'fleet',$2,$3)`, task+"-session", task, testOwnerEmail)
		write(`INSERT INTO execution(id,kind,state,observation,project_id,session_id,started_at,ended_at)
		       VALUES($1,'agent_run','succeeded','confirmed','fleet',$2,$3,$4)`, task+"-run", task+"-session", at(-5), at(15))
		write(`INSERT INTO question(id,kind,project_id,task_id,state,text,asked_at,answered_at,addressed_to)
		       VALUES($1,'operator_decision','fleet',$2,'answered','Fixture wait',$3,$4,$5)`, task+"-wait", task, at(1), at(9), testOwnerEmail)
		write(`INSERT INTO delivery_pr(id,number,payload,project_id) VALUES($1,$2,$3,'fleet')`, task+"-pr", number,
			map[string]any{"url": task, "mergeSha": "fixture-merge", "opened": stamp(12),
				"queueRuns": number, "prCiDone": stamp(21), "prCiRetried": false, "mqCiDone": stamp(30)})
		write(`INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,'fleet',$2,$1)`, task,
			map[string]any{"url": task, "number": number, "mergeSha": "fixture-merge", "delivered": true,
				"releaseCovered": true, "release": "fixture-release", "releaseTarget": "fixture-target"})
	}
	write(`INSERT INTO execution(id,kind,state,observation,project_id,started_at,ended_at)
	       VALUES('triad-spend','agent_run','failed','confirmed','fleet',$1,$2)`, at(61), at(71))
	write(`UPDATE execution_spend SET cost_currency='USD',cost_value=6.2,cost_unpriced=0,stale=false,payload=NULL
	       WHERE execution_id='triad-spend'`)
	write(`INSERT INTO execution(id,kind,state,observation,project_id,started_at)
	       VALUES('triad-accruing','agent_run','running','confirmed','fleet',$1)`, at(119))

	var got contract.AnalyticsLiveIndicesReply
	e.opInto(t, "analytics_live_indices", map[string]any{
		"triad": true, "window": map[string]string{"from": stamp(0), "to": stamp(180)},
	}, e.ownerHeaders(), &got)
	if len(got.Lead) != 1 || len(got.Waste) != 3 {
		t.Fatalf("lead and spend buckets: %+v %+v", got.Lead, got.Waste)
	}
	lead := got.Lead[0]
	min := float64(time.Minute.Milliseconds())
	wantLead := contract.LiveLeadStats{QueuedMs: 5 * min, AgentMs: 12 * min, HumanMs: 8 * min,
		DeliveryMs: 25 * min, P50Ms: 50 * min, P90Ms: 50 * min}
	wantCycle := wantLead
	wantCycle.HumanMs, wantCycle.P50Ms, wantCycle.P90Ms = 0, 42*min, 42*min
	if lead.From != stamp(0) || lead.Lead != wantLead || lead.Cycle != wantCycle || lead.FirstPass == nil || *lead.FirstPass != .5 {
		t.Fatalf("lead partitions and first-pass rate: %+v", lead)
	}
	released, burn, unknown := got.Waste[0], got.Waste[1], got.Waste[2]
	if released.Releases == nil || *released.Releases != 1 || released.DeliveredUsd != nil ||
		burn.Releases == nil || *burn.Releases != 0 || burn.FailedUsd == nil || *burn.FailedUsd != 6.2 ||
		burn.IncompleteRuns == 0 || unknown.Releases != nil || unknown.ReleaseCoverageReason == "" {
		t.Fatalf("release and spend coverage: %+v", got.Waste)
	}
}
