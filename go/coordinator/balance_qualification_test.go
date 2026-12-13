package main

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// T-FLT-979: balance_summary counts task work (running and queued, a script step awaiting its executor included)
// and reports qualification trials as their own group, each waiting group with its own cause and end time.
// Risk: trials stand for the project queue, running reads 0, or one reason (quota) stands for a paused pin.
func TestBalanceSummarySeparatesQualification(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.registerHost(t, "windows")
	resume := time.Now().UTC().Truncate(time.Second).Add(30 * time.Hour)
	reset := time.Now().UTC().Truncate(time.Second).Add(10 * time.Hour)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ('primary','fleet-primary','codex',$1,'paused','{}')`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,value,actor,at,payload,seq)
	 VALUES ('pause-change','account:primary','intake','"paused"','owner',now(),jsonb_build_object('until',$1::bigint),1)`, resume.UnixMilli())
	run := func(id, kind, state, host, experiment, data string) {
		t.Helper()
		var h, x *string
		if host != "" {
			h = &host
		}
		if experiment != "" {
			x = &experiment
		}
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,host_id,experiment_id,data) VALUES ($1,$2,$3,$4,$5,$6::jsonb)`, id, kind, state, h, x, data)
	}
	run("task-running", "agent_run", "running", "windows", "", `{}`)
	run("task-script", "host_job", "preparing", "windows", "", `{}`)
	run("task-quota", "agent_run", "preparing", "", "", `{"dispatch":{},"waitDetail":"switch point 95 %","dispatchQuotaWait":{"harness":"antigravity","resetAt":`+
		strconv.FormatInt(reset.UnixMilli(), 10)+`,"detail":"switch point 95 %"}}`)
	// A secondary quota reading beside the primary pause does not hide the pause.
	paused := `{"experimentId":"exp","dispatch":{},"waitDetail":"Subscription fleet-primary is Paused","dispatchPlacementWait":{"code":"subscription_paused",` +
		`"detail":"Subscription fleet-primary is Paused","subscription":"primary"},"dispatchQuotaWait":{"harness":"antigravity","resetAt":` +
		strconv.FormatInt(reset.UnixMilli(), 10) + `,"detail":"Subscription fleet-primary is Paused"}}`
	run("qual-paused-1", "agent_run", "preparing", "", "exp", paused)
	run("qual-paused-2", "agent_run", "preparing", "", "exp", paused)
	run("qual-quota", "agent_run", "preparing", "", "exp", `{"experimentId":"exp","dispatch":{},"waitDetail":"weekly 100 %","dispatchQuotaWait":{"harness":"antigravity","resetAt":`+
		strconv.FormatInt(reset.UnixMilli(), 10)+`,"detail":"weekly 100 %"}}`)
	run("qual-running", "agent_run", "running", "windows", "exp", `{}`)

	var out contract.BalanceSummaryReply
	e.opInto(t, "balance_summary", doc{}, e.ownerHeaders(), &out)
	if out.Running != 1 || out.Queued != 2 {
		t.Errorf("task work running %d queued %d, want 1 and 2 (agent step, script step)", out.Running, out.Queued)
	}
	if len(out.Waits) != 2 || out.Waits[0].Kind != "placement" || out.Waits[1].Kind != "quota" || valueOr(out.Waits[1].Until) != reset.UnixMilli() {
		t.Errorf("task waits = %+v", out.Waits)
	}
	q := out.Qualification
	if q.Running != 1 || q.Queued != 3 || len(q.Waits) != 2 {
		t.Fatalf("qualification = %+v", q)
	}
	w := q.Waits[0]
	if w.Kind != "paused" || w.Count != 2 || valueOr(w.Until) != resume.UnixMilli() || !strings.Contains(w.Reason, "fleet-primary is paused, resumes "+resume.Format("Jan 2, 15:04 UTC")) {
		t.Errorf("paused group = %+v", w)
	}
	if w := q.Waits[1]; w.Kind != "quota" || w.Count != 1 || valueOr(w.Until) != reset.UnixMilli() {
		t.Errorf("quota group = %+v", w)
	}
	if strings.Contains(out.Line.Now, "Antigravity") && out.Queued == 0 {
		t.Errorf("line %q names a qualification wait for the project queue", out.Line.Now)
	}
}

// A trial pinned to a paused subscription is deferred before any run exists; a subscription that is not paused,
// and a trial without a pin, launch.
func TestLabTrialDeferredForPausedPin(t *testing.T) {
	e := openTestCoordinator(t, false)
	resume := time.Now().UTC().Add(5 * time.Hour)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES
	 ('primary','fleet-primary','codex',$1,'paused','{}'),('open','fleet-open','codex',$1,'all','{}')`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,value,actor,at,payload,seq)
	 VALUES ('pause-change','account:primary','intake','"paused"','owner',now(),jsonb_build_object('until',$1::bigint),1)`, resume.UnixMilli())
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		k, err := loadDispatchContext(q, e.ctx)
		if err != nil {
			return err
		}
		for ref, wantDefer := range map[string]bool{"fleet-primary": true, "primary": true, "fleet-open": false, "": false} {
			at, err := labTrialDeferred(q, k, &labVariant{Overrides: map[string]any{"account": ref}})
			if err != nil {
				return err
			}
			if (at != nil) != wantDefer {
				t.Errorf("pin %q deferred = %v, want %v", ref, at != nil, wantDefer)
			}
			if at != nil && at.UnixMilli() != resume.UnixMilli() {
				t.Errorf("pin %q resumes %v, want %v", ref, at, resume)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
