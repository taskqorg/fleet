package main

import (
	"testing"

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
		{"probe", "host_job", "running", "windows", "", `{}`}, // no task: a readiness probe is neither group
		{"q-step", "pipeline_step", "preparing", "", "exp", `{"placementWait":` + pause + `}`},
		{"t-running", "agent_run", "running", "windows", "", `{}`},
		{"t-queued", "agent_run", "preparing", "", "", `{"dispatch":{},"waitDetail":"Gemini quota","dispatchQuotaWait":` + quota + `}`},
		{"t-script", "host_job", "preparing", "windows", "", `{}`},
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
		if r.experiment == "" && r.id != "probe" {
			task = "task-1"
		}
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,host_id,experiment_id,task_id,data) VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb)`,
			r.id, r.kind, r.state, projectID, host, experiment, task, r.data)
	}
	var out contract.BalanceSummaryReply
	e.opInto(t, "balance_summary", doc{}, e.ownerHeaders(), &out)
	if out.Running != 1 || out.Queued != 2 {
		t.Errorf("task counts: running %d queued %d, want 1 and 2", out.Running, out.Queued)
	}
	if len(out.Groups) != 2 || out.Groups[0].Kind != "task" || out.Groups[1].Kind != "qualification" {
		t.Fatalf("groups: %+v", out.Groups)
	}
	q := out.Groups[1]
	if q.Running != 0 || q.Queued != 3 || len(q.Waits) != 2 {
		t.Fatalf("qualification group: %+v", q)
	}
	var sawPause bool
	for _, w := range q.Waits {
		sawPause = sawPause || w.Reason == "Subscription fleet-primary is Paused until Dec 15, 15:10 UTC" && w.Count == 2
	}
	if !sawPause {
		t.Errorf("the paused qualification must name its resume time: %+v", q.Waits)
	}
	if out.Groups[0].Waits[0].Reason == "" || out.Line.Now == "" {
		t.Errorf("task waits: %+v, line %q", out.Groups[0].Waits, out.Line.Now)
	}
}

// Requirement: T-FLT-979. A qualification pinned to a paused subscription starts no run; the step waits with the resume time.
// Risk: the pause is read as a stalled "Preparing" run.
func TestPinnedPausedSubscriptionDefersQualification(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES ('pin-a','fleet-primary','codex',$1,'paused','{}')`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES ('pin-b','open-sub','codex',$1,'all','{}')`, testOwnerEmail)
	var paused, open string
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		paused, open = pinnedAccountPause(q, "fleet-primary"), pinnedAccountPause(q, "pin-b")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if paused != "Subscription fleet-primary is Paused" || open != "" {
		t.Errorf("paused %q, open %q", paused, open)
	}
	if got := pausedWhy("x", 1797174600000); got != "Subscription x is Paused until Dec 13, 15:10 UTC" {
		t.Errorf("resume text %q", got)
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

func TestBalanceScopedStepReasons(t *testing.T) {
	for detail, want := range map[string]string{
		"windows is paused":                                "Host paused",
		"Project placement excludes windows":               "Project placement excludes the host",
		"Subscription a is Paused until Dec 15, 15:10 UTC": "Subscription paused until Dec 15, 15:10 UTC",
	} {
		if got := balanceStepReason(detail, "Waiting for placement"); got != want {
			t.Errorf("%q: got %q want %q", detail, got, want)
		}
	}
}
