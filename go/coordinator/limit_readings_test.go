package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: subscription_limits, access_status and dispatch read the latest limit reading per subscription and
// period at any age (a 30-day window, a reading without a reset time), the newest event winning, delta events never,
// and row-level security leaving a person the latest reading of what they see; risk (2026-11-26): latestReadings read
// and sorted every reading ever written (1.2-7 s on prod), and a cut by age dropped 30-day windows from dispatch.
func TestLatestReadingsAnyAge(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	for _, x := range [][2]string{{"lr-x1", "desiign"}, {"lr-x2", "hello-world"}} {
		exec(`INSERT INTO execution (id, kind, state, project_id, account_id, host_id, started_at, data, observation, config_ref)
		 VALUES ($1, 'agent_run', 'succeeded', $2, 'acct-1', 'h1', now(), '{}', 'confirmed', '{}')`, x[0], x[1])
	}
	ev := func(id, execution, project string, delta bool, readings string, ago string) {
		exec(`INSERT INTO event (id, execution_id, project_id, event_seq, type, at, payload, delta, updated_at)
		 VALUES ($1, $2, $3, 0, 'limit_reading', now(), jsonb_build_object('data', jsonb_build_object('readings', $4::jsonb)), $5, now() - $6::interval)`,
			id, execution, project, readings, delta, ago)
	}
	ev("lr-e1", "lr-x1", "desiign", false, `[{"period":"monthly","pct":40,"resetsAt":9999999999999},{"period":"weekly","pct":10}]`, "40 days")
	ev("lr-e2", "lr-x1", "desiign", false, `[{"period":"weekly","pct":60}]`, "1 day")
	ev("lr-e3", "lr-x1", "desiign", true, `[{"period":"weekly","pct":99}]`, "0 days") // a delta: never a reading
	ev("lr-e4", "lr-x2", "hello-world", false, `[{"period":"weekly","pct":75}]`, "0 days")
	// Two readings of one period in one statement: the later event wins, and the statement does not fail.
	exec(`INSERT INTO event (id, execution_id, project_id, event_seq, type, at, payload, delta) VALUES
	 ('lr-e5', 'lr-x1', 'desiign', 1, 'limit_reading', now(), '{"data":{"readings":[{"period":"5h","pct":20}]}}', false),
	 ('lr-e6', 'lr-x1', 'desiign', 2, 'limit_reading', now(), '{"data":{"readings":[{"period":"5h","pct":30}]}}', false)`)

	// The native probe sees both groups. A newer observation from another scope
	// cannot supersede an active rejection for the Gemini group.
	ev("lr-ag-run", "lr-x1", "desiign", false, `[{"period":"5h-gemini-models","status":"rejected","resetsAt":9999999999999}]`, "0 days")
	ev("lr-ag-shorter", "lr-x1", "desiign", false, `[{"period":"5h-gemini-models","status":"rejected","resetsAt":9999999000000}]`, "0 days")
	ev("lr-ag-c-short", "lr-x2", "hello-world", false, `[{"period":"5h-claude-and-gpt-models","status":"rejected","resetsAt":9999999000000}]`, "0 days")
	ev("lr-ag-c-long", "lr-x2", "hello-world", false, `[{"period":"5h-claude-and-gpt-models","status":"rejected","resetsAt":9999999999999}]`, "0 days")
	ev("lr-ag-c-other-scope", "lr-x1", "desiign", false, `[{"period":"5h-claude-and-gpt-models","status":"rejected","resetsAt":9999999000000}]`, "0 days")
	ev("lr-ag-expired", "lr-x1", "desiign", false, `[{"period":"5h-gemini-models","status":"rejected","resetsAt":1000}]`, "0 days")
	ev("lr-ag-no-reset", "lr-x1", "desiign", false, `[{"period":"5h-gemini-models","status":"rejected"}]`, "0 days")
	ev("lr-ag-probe", "lr-x2", "hello-world", false, `[{"period":"5h-gemini-models","pct":91},{"period":"5h-claude-and-gpt-models","pct":0}]`, "0 days")

	pct := func(rs map[string][]Reading, period string) float64 {
		for _, r := range rs["acct-1"] {
			if r.Period == period && r.Pct != nil {
				return *r.Pct
			}
		}
		return -1
	}
	all, _, err := latestReadings(e.ctx, e.app, quotaLinks{})
	if err != nil {
		t.Fatal(err)
	}
	if got := pct(all, "monthly"); got != 40 {
		t.Errorf("monthly (40 days old) = %v, want 40", got)
	}
	if got := pct(all, "weekly"); got != 75 {
		t.Errorf("weekly = %v, want 75 (the newest event, hello-world)", got)
	}
	if got := pct(all, "5h"); got != 30 {
		t.Errorf("5h = %v, want 30 (the later event of one statement)", got)
	}
	if pct(all, "5h-gemini-models") != 91 || pct(all, "5h-claude-and-gpt-models") != 0 {
		t.Fatal("the native probe must show both model groups even while one group is rejected")
	}
	for _, r := range all["acct-1"] {
		if !r.antigravityGrouped() {
			continue
		}
		now := time.Now().UnixMilli()
		reason, stop, probe := placementLimit(nil, []Reading{r}, now, time.Minute)
		if !strings.Contains(reason, "quota reached") || stop == nil || stop.ResetsAt == nil || *stop.ResetsAt != 9999999999999 || !probe.IsZero() {
			t.Fatalf("timed rejection and fresh usage were not retained: reason=%q stop=%+v probe=%v", reason, stop, probe)
		}
		if reason, _, _ := placementLimit(nil, []Reading{r}, int64(*stop.ResetsAt), time.Minute); reason != "" {
			t.Fatalf("timed rejection blocked placement after reset: %q", reason)
		}
	}

	exec(`UPDATE event SET at=now()-interval '7 minutes' WHERE id='lr-ag-probe'`)
	timed, _, err := latestReadings(e.ctx, e.app, quotaLinks{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range timed["acct-1"] {
		if r.Period == "5h-claude-and-gpt-models" && !limitReadingStale(r.At, time.Now().UnixMilli()) {
			t.Fatalf("late usage report appeared fresh: %+v", r)
		}
	}

	// A delta that turns final counts, in its own scope, ordered by its event's sequence as before.
	exec(`UPDATE event SET delta = false WHERE id = 'lr-e3'`)
	var final float64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (payload->>'pct')::float FROM limit_reading_latest WHERE account_id = 'acct-1' AND period = 'weekly' AND scope = 'desiign'`).Scan(&final); err != nil {
		t.Fatal(err)
	}
	if final != 99 {
		t.Errorf("desiign weekly after the delta turned final = %v, want 99", final)
	}

	// A person who sees only hello-world gets its reading, not desiign's newer one.
	tx, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	if _, err := tx.Exec(e.ctx, `SELECT set_config('fleet.project_ids', 'hello-world', true), set_config('fleet.person', 'member@trial.test', true)`); err != nil {
		t.Fatal(err)
	}
	var weekly float64
	if err := tx.QueryRow(e.ctx, `SELECT (payload->>'pct')::float FROM limit_reading_latest WHERE account_id = 'acct-1' AND period = 'weekly' ORDER BY event_seq DESC LIMIT 1`).Scan(&weekly); err != nil {
		t.Fatal(err)
	}
	if weekly != 75 {
		t.Errorf("hello-world member sees weekly %v, want 75", weekly)
	}
}

// Requirement: the account has one Problem after three consecutive failed
// refresh receipts. A successful refresh resets the count and clears the Problem.
func TestAntigravityLimitRefreshProblem(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, account = "quota-refresh-host", "quota-refresh-account"
	const cause = "account-limit-refresh:" + account
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	for i, step := range []struct {
		status   contract.ReceiptStatus
		wantOpen int
	}{
		{"failed", 0}, {"failed", 0}, {"completed", 0},
		{"failed", 0}, {"failed", 0}, {"failed", 1}, {"failed", 1}, {"completed", 0},
	} {
		var xid string
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			var err error
			xid, err = accountInspectionJob(q, host, contract.AccountInspectPayload{AccountId: account, Harness: "antigravity", Mode: ptr("limits")}, "placement")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		var cid string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM command WHERE execution_id=$1`, xid).Scan(&cid); err != nil {
			t.Fatal(err)
		}
		code, body := e.callJSON(t, "POST", contract.RouteReceipts.Path, contract.Receipt{HostId: host, ExecutionId: xid, CommandId: cid, Status: step.status}, headers)
		if code != 200 {
			t.Fatalf("step %d, receipt %d: %v", i, code, body)
		}
		// An empty dispatch pass clears placement stall Problems only.
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			return dispatchStallsSet(q, &dispatchStalls{})
		}); err != nil {
			t.Fatal(err)
		}
		var open int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, cause).Scan(&open); err != nil || open != step.wantOpen {
			t.Fatalf("step %d, open problems = %d, want %d: %v", i, open, step.wantOpen, err)
		}
	}
}

// A sandbox probe on a second binding sees the same active provider stop.
// A host without a binding has no authority to read the reset.
func TestAntigravitySandboxQuotaAcrossHosts(t *testing.T) {
	e := openTestCoordinator(t, false)
	const first, second, other = "quota-first", "quota-second", "quota-unbound"
	const account, binding = "quota-shared-account", "second-antigravity"
	e.registerHost(t, first)
	secondToken := e.registerHost(t, second)
	otherToken := e.registerHost(t, other)
	bindings := jsonBytes(doc{"bindings": []doc{{"hostId": first, "binding": "first-antigravity"}, {"hostId": second, "binding": binding}}})
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES($1,$1,'antigravity',$2,'all',$3)`, account, testOwnerEmail, bindings)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,account_id,host_id,observation,config_ref)
	 VALUES ('quota-shared-run','agent_run','failed','desiign',$1,$2,'confirmed','{}')`, account, first)
	reset := time.Now().Add(time.Hour).UnixMilli()
	lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,project_id,type,at,payload)
	 VALUES ('quota-shared-event','quota-shared-run','desiign','limit_reading',now(),$1)`,
		jsonBytes(doc{"data": doc{"readings": []doc{{"period": "5h-gemini-models", "status": "rejected", "resetsAt": reset}}}}))
	route := contract.RouteAccountsAntigravityQuota.Path
	call := func(host, token string) (int, doc) {
		t.Helper()
		return e.callJSON(t, "POST", route, contract.AntigravityQuotaRequest{HostId: host, Binding: binding},
			map[string]string{"Authorization": "Bearer " + token})
	}
	for _, deleted := range []bool{false, true} {
		if deleted {
			lifecycleSQL(t, e, `UPDATE definition SET deleted_at=now() WHERE kind='project' AND id='desiign'`)
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				readings, _, err := latestReadings(withTx(q), q.app, quotaLinks{})
				if err == nil {
					reason, _, _ := placementLimit(nil, readings[account], nowMs(), time.Minute)
					if !strings.Contains(reason, "quota reached") {
						t.Fatalf("project deletion removed the account's placement stop: %q", reason)
					}
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		code, body := call(second, secondToken)
		gotReset, ok := jsonNumber(jsonBytes(body["resetsAt"]))
		if code != 200 || !ok || int64(gotReset) != reset {
			t.Fatalf("shared binding quota reply (deleted=%t) = %d %v", deleted, code, body)
		}
		if code, body := call(other, otherToken); code != 404 {
			t.Fatalf("unbound host quota reply (deleted=%t) = %d %v", deleted, code, body)
		}
	}
}
