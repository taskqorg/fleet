package main

import (
	"testing"

	"fleet/contract"
)

// Requirement: T-FLT-979. balance_summary counts task runs as the project queue and lists qualification runs
// as their own group, each wait with its own cause; a pause with its resume time is not hidden by a quota reading.
// Risk: running 0 beside a running task run, or a paused qualification read as the project's stalled queue.
func TestBalanceSummarySeparatesQualification(t *testing.T) {
	e := openTestCoordinator(t, false)
	const projectID = "hello-world"
	quota := `{"harness":"antigravity","resetAt":4102444800000,"detail":"Gemini quota"}`
	pause := `"Subscription fleet-primary is Paused until Dec 15, 15:10 UTC"`
	rows := []struct{ id, state, host, experiment, data string }{
		{"t-running", "running", "windows", "", `{}`},
		{"t-queued", "preparing", "", "", `{"dispatch":{},"waitDetail":"Gemini quota","dispatchQuotaWait":` + quota + `}`},
		{"q-quota", "preparing", "", "exp", `{"dispatch":{},"waitDetail":"Gemini quota","dispatchQuotaWait":` + quota + `}`},
		{"q-paused", "preparing", "", "exp", `{"dispatch":{},"waitDetail":` + pause + `,"dispatchQuotaWait":` + quota + `,"dispatchPlacementWait":{"code":"subscription_paused","detail":` + pause + `}}`},
	}
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id) VALUES ('task-1','t',$1)`, projectID)
	for _, r := range rows {
		var host, experiment, task any
		if r.host != "" {
			host = r.host
		}
		if r.experiment != "" {
			experiment = r.experiment
		} else {
			task = "task-1"
		}
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,host_id,experiment_id,task_id,data) VALUES ($1,'agent_run',$2,$3,$4,$5,$6,$7::jsonb)`,
			r.id, r.state, projectID, host, experiment, task, r.data)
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
}

// Requirement: T-FLT-979. A project with no task runs shows zero and the qualification group apart.
func TestBalanceSummaryNoTaskRuns(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,experiment_id,data) VALUES ('q','agent_run','preparing','hello-world','exp','{"dispatch":{},"waitDetail":"Gemini quota"}'::jsonb)`)
	var out contract.BalanceSummaryReply
	e.opInto(t, "balance_summary", doc{}, e.ownerHeaders(), &out)
	if out.Running != 0 || out.Queued != 0 || out.Groups[1].Queued != 1 {
		t.Errorf("summary: %+v", out)
	}
}

func TestPausedWhyResumeText(t *testing.T) {
	if got := pausedWhy("x", 1797174600000); got != "Subscription x is Paused until Dec 13, 15:10 UTC" {
		t.Errorf("resume text %q", got)
	}
}

// Requirement: T-FLT-979. A pause detail without its time gets the resume time from the subscription's pause setting;
// a pause whose detail no longer matches the run's wait does not override it.
func TestBalanceWaitReasonPause(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES ('pin-a','fleet-primary','codex',$1,'paused','{}')`, testOwnerEmail)
	detail := "Subscription fleet-primary is Paused"
	run := &dispatchExecution{}
	run.WaitDetail = &detail
	run.PlacementWait = &placementWait{Code: RefusalSubscriptionPaused, Detail: detail}
	var got, stale, scopedPause string
	var paused, stalePaused bool
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		got, paused = balanceWaitReason(q, run, nowMs())
		other := "Waiting for a host"
		run.WaitDetail = &other
		stale, stalePaused = balanceWaitReason(q, run, nowMs())
		run.WaitDetail = &detail
		owner := q.person
		q.person = &Person{Email: "scoped@example.com", ProjectScope: []string{"hello-world"}}
		scopedPause, _ = balanceWaitReason(q, run, nowMs())
		q.person = owner
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if scopedPause != "Subscription paused" { // the fixture records no resume time
		t.Errorf("scoped reader: %q", scopedPause)
	}
	if !paused || got != detail {
		t.Errorf("pause: %q %v", got, paused)
	}
	if stalePaused || stale != "Waiting for a host" {
		t.Errorf("stale pause overrode the wait: %q %v", stale, stalePaused)
	}
}
