package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: T-FLT-979. balance_summary counts task work as the project queue and lists qualification trials
// as their own group, each wait with its own cause; a pause with its resume time is not hidden by a quota reading.
// Risk: running 0 beside a running task, or a paused qualification read as the project's stalled queue.
func TestBalanceSummarySeparatesQualification(t *testing.T) {
	e := openTestCoordinator(t, false)
	const projectID = "hello-world"
	quota := `{"harness":"antigravity","resetAt":4102444800000,"detail":"Gemini quota"}`
	pause := `"Subscription fleet-primary is Paused until Dec 15, 15:10 UTC"`
	rows := []struct{ id, kind, state, host, experiment, data string }{
		{"probe", "host_job", "running", "windows", "", `{}`}, // not an agent run: neither group
		{"t-running", "agent_run", "running", "windows", "", `{}`},
		{"t-queued", "agent_run", "preparing", "", "", `{"dispatch":{},"waitDetail":"Gemini quota","dispatchQuotaWait":` + quota + `}`},
		{"q-quota", "agent_run", "preparing", "", "exp", `{"dispatch":{},"waitDetail":"Gemini quota","dispatchQuotaWait":` + quota + `}`},
		{"q-paused", "agent_run", "preparing", "", "exp", `{"dispatch":{},"waitDetail":` + pause + `,"dispatchQuotaWait":` + quota + `,"dispatchPlacementWait":{"code":"subscription_paused","detail":` + pause + `}}`},
	}
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id) VALUES ('task-1','t',$1)`, projectID)
	for _, r := range rows {
		var host, experiment any
		if r.host != "" {
			host = r.host
		}
		if r.experiment != "" {
			experiment = r.experiment
		}
		var task any
		if r.experiment == "" && r.kind == "agent_run" {
			task = "task-1"
		}
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,host_id,experiment_id,task_id,data) VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb)`,
			r.id, r.kind, r.state, projectID, host, experiment, task, r.data)
	}
	var out contract.BalanceSummaryReply
	e.opInto(t, "balance_summary", doc{}, e.ownerHeaders(), &out)
	if out.Running != 1 || out.Queued != 1 {
		t.Errorf("task counts: running %d queued %d, want 1 and 1", out.Running, out.Queued)
	}
	if len(out.Groups) != 2 || out.Groups[0].Kind != "task" || out.Groups[1].Kind != "qualification" {
		t.Fatalf("groups: %+v", out.Groups)
	}
	q := out.Groups[1]
	if q.Running != 0 || q.Queued != 2 || len(q.Waits) != 2 {
		t.Fatalf("qualification group: %+v", q)
	}
	var sawPause bool
	for _, w := range q.Waits {
		sawPause = sawPause || w.Reason == "Subscription fleet-primary is Paused until Dec 15, 15:10 UTC" && w.Count == 1
	}
	if !sawPause {
		t.Errorf("the paused qualification must name its resume time: %+v", q.Waits)
	}
	if out.Groups[0].Waits[0].Reason == "" || out.Line.Now == "" {
		t.Errorf("task waits: %+v, line %q", out.Groups[0].Waits, out.Line.Now)
	}
}

func TestBalancePausedWithoutName(t *testing.T) {
	if got := balancePausedWithout("Subscription fleet-primary is Paused until Dec 15, 15:10 UTC"); got != "Subscription paused until Dec 15, 15:10 UTC" {
		t.Errorf("got %q", got)
	}
	if got := balancePausedWithout("Subscription x is Paused"); got != "Subscription paused" {
		t.Errorf("got %q", got)
	}
}

// Requirement: T-FLT-979. A project with no task runs shows zero and the qualification group apart.
func TestBalanceSummaryQualificationOnly(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,experiment_id,data) VALUES ('q','agent_run','preparing','hello-world','exp',$1::jsonb)`,
		`{"dispatch":{},"waitDetail":"Gemini quota","dispatchQuotaWait":{"harness":"antigravity","resetAt":4102444800000,"detail":"Gemini quota"}}`)
	var out contract.BalanceSummaryReply
	e.opInto(t, "balance_summary", doc{}, e.ownerHeaders(), &out)
	if out.Running != 0 || out.Queued != 0 || len(out.Groups) != 2 || out.Groups[1].Queued != 1 {
		t.Errorf("summary: %+v", out)
	}
}

// Requirement: T-FLT-979. A quota observation never hides the pause of the subscription a run is pinned to; the
// resume time is read from the subscription, also for a scoped reader.
func TestBalanceSummaryReadsPinnedPause(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES ('pin-a','fleet-primary','codex',$1,'all','{}')`, testOwnerEmail)
	until := time.Now().Add(48 * time.Hour).UnixMilli()
	e.opInto(t, "balance_set", doc{"item": doc{"kind": "subscription", "id": "pin-a"}, "field": "intake", "value": "out", "until": until, "reason": "Invented pause fixture"}, e.ownerHeaders(), &contract.BalanceSetReply{})
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,experiment_id,data) VALUES ('q','agent_run','preparing','hello-world','exp',$1::jsonb)`,
		`{"dispatch":{"account":"pin-a"},"waitDetail":"Gemini quota","dispatchQuotaWait":{"harness":"antigravity","resetAt":4102444800000,"detail":"Gemini quota"}}`)
	var out contract.BalanceSummaryReply
	e.opInto(t, "balance_summary", doc{}, e.ownerHeaders(), &out)
	want := "Subscription fleet-primary is Paused until " + time.UnixMilli(until).UTC().Format("Jan 2, 15:04 UTC")
	if w := out.Groups[1].Waits; len(w) != 1 || w[0].Reason != want {
		t.Errorf("waits %+v, want %q", w, want)
	}
}

// Requirement: T-FLT-979. A project run pinned to a paused subscription: the line never shows the quota reset instead
// of the pause; a pinned pause wins over its quota root's; a recorded pause without a time gains the subscription's.
func TestBalanceSummaryPauseBeatsQuotaOnLine(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES ('pin-a','fleet-primary','codex',$1,'all','{}')`, testOwnerEmail)
	until := time.Now().Add(48 * time.Hour).UnixMilli()
	e.opInto(t, "balance_set", doc{"item": doc{"kind": "subscription", "id": "pin-a"}, "field": "intake", "value": "out", "until": until, "reason": "Invented pause fixture"}, e.ownerHeaders(), &contract.BalanceSetReply{})
	pause := `{"code":"subscription_paused","detail":"Subscription fleet-primary is Paused"}`
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id) VALUES ('task-1','t','hello-world')`)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,data) VALUES ('pinned','agent_run','preparing','hello-world','task-1',$1::jsonb)`,
		`{"dispatch":{"account":"pin-a"},"waitDetail":"Gemini quota","dispatchQuotaWait":{"harness":"antigravity","resetAt":4102444800000,"detail":"Gemini quota"}}`)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,data) VALUES ('recorded','agent_run','preparing','hello-world','task-1',$1::jsonb)`,
		`{"dispatch":{},"waitDetail":"Subscription fleet-primary is Paused","dispatchPlacementWait":`+pause+`}`)
	var out contract.BalanceSummaryReply
	e.opInto(t, "balance_summary", doc{}, e.ownerHeaders(), &out)
	want := "Subscription fleet-primary is Paused until " + time.UnixMilli(until).UTC().Format("Jan 2, 15:04 UTC")
	if w := out.Groups[0].Waits; len(w) != 1 || w[0].Reason != want || w[0].Count != 2 {
		t.Errorf("waits %+v, want 2 x %q", w, want)
	}
	if strings.Contains(out.Line.Now, "quota") {
		t.Errorf("line hides the pause behind quota: %q", out.Line.Now)
	}
}
