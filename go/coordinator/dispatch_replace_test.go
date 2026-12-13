package main

import (
	"testing"
	"time"

	"fleet/contract"
)

// A start placed on a subscription that is then paused, and not yet handed out, is placed again on the same execution
// on another subscription of the harness; a handed-out start keeps its binding (T-FLT-993, cases 1 and 3).
func TestDispatchReplacesUnhandedStartOfPausedSubscription(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	h := e.ownerHeaders()
	e.app.hostID = "windows"
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "replace-project", "id": fleetReviewProject, "content": doc{
		"settings": doc{"id": fleetReviewProject, "name": "Fleet", "roles": doc{"worker": "coding-worker"},
			"contextFiles": []string{"rules.md"}, "subscriptions": []string{"codex-a", "codex-b"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented replacement fixture."}},
	}}, h, &project)
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, "windows")}
	if code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
		HostId: "windows", Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
		Load: &contract.HostLoad{Cpus: ptr(int64(8)), Load1: ptr(0.0)},
	}, headers); code != 200 {
		t.Fatalf("poll: %d %v", code, body)
	}
	for _, name := range []string{"codex-a", "codex-b"} {
		binding := doc{"hostId": "windows", "binding": name + "-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		 VALUES ($1,$1,'codex',$2,'all',$3)`, name, testOwnerEmail, jsonBytes(doc{"bindings": []doc{binding}}))
	}
	start := func(request string) string {
		t.Helper()
		var session contract.SessionStartReply
		e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "requestId": request, "profileId": "codex-researcher", "text": "Invented replacement run."}, h, &session)
		id, _ := jsonText(session.ExecutionId)
		if id == "" {
			t.Fatal("no execution returned")
		}
		return id
	}
	dispatch := func() {
		t.Helper()
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	account := func(id string) string {
		t.Helper()
		var a string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->'effectiveAccount'->>'accountId','') FROM execution WHERE id=$1`, id).Scan(&a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	commands := func(id string) (pending, stopped int) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FILTER (WHERE status='pending'), count(*) FILTER (WHERE status='stopped')
		 FROM command WHERE execution_id=$1 AND kind='start'`, id).Scan(&pending, &stopped); err != nil {
			t.Fatal(err)
		}
		return
	}

	unhanded, handed := start("replace-unhanded"), start("replace-handed")
	dispatch()
	first := account(unhanded)
	if first == "" || account(handed) == "" {
		t.Fatalf("both runs should be placed: %q %q", first, account(handed))
	}
	lifecycleSQL(t, e, `UPDATE command SET handed_out=true WHERE execution_id=$1 AND kind='start'`, handed)
	handedBefore := account(handed)

	// Pause the subscription both runs were placed on; the second pass is the time to start after the pause.
	lifecycleSQL(t, e, `UPDATE managed_account SET intake='paused' WHERE id=$1`, first)
	began := time.Now()
	dispatch()
	elapsed := time.Since(began)
	if got := account(unhanded); got == "" || got == first {
		t.Fatalf("the unhanded start stayed on the paused subscription %s: now %q", first, got)
	}
	if pending, stopped := commands(unhanded); pending != 1 || stopped != 1 {
		t.Fatalf("one pending replacement and the stopped original expected, got pending=%d stopped=%d", pending, stopped)
	}
	var winner string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(winner->'subscription'->>'id','') FROM route_decision
	 WHERE execution_id=$1 ORDER BY at DESC, id DESC LIMIT 1`, unhanded).Scan(&winner); err != nil || winner != account(unhanded) {
		t.Fatalf("route_decision winner = %q, %v; run is on %q", winner, err, account(unhanded))
	}
	if got := account(handed); got != handedBefore {
		t.Fatalf("a handed-out start moved from %s to %s", handedBefore, got)
	}
	if pending, stopped := commands(handed); pending != 1 || stopped != 0 {
		t.Fatalf("handed-out start changed: pending=%d stopped=%d", pending, stopped)
	}
	t.Logf("time from pause to replacement start: %s", elapsed)

	// No eligible subscription is left: the run waits with the named cause and no start command stays pending.
	lifecycleSQL(t, e, `UPDATE managed_account SET intake='paused' WHERE id=$1`, account(unhanded))
	dispatch()
	if got := account(unhanded); got != "" {
		t.Fatalf("with every subscription paused the run must be queued again, still on %q", got)
	}
	if pending, _ := commands(unhanded); pending != 0 {
		t.Fatalf("pending start commands = %d", pending)
	}
	var reason, detail string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(wait_reason,''), coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, unhanded).Scan(&reason, &detail); err != nil || reason == "" || detail == "" {
		t.Fatalf("named wait missing: %q %q %v", reason, detail, err)
	}
	t.Logf("wait: %s: %s", reason, detail)

	// Lifting the pause places it again without a person.
	lifecycleSQL(t, e, `UPDATE managed_account SET intake='all'`)
	dispatch()
	if account(unhanded) == "" {
		t.Fatal("the run was not placed again after the pause was lifted")
	}

	// A subscription that reads 100 % is as unusable as a paused one, with a known reset (case 2).
	full := account(unhanded)
	run := newID()
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,data) VALUES ($1,'agent_run','succeeded',$2,'windows','{}')`, run, full)
	lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload)
	 VALUES ($1,$2,false,'limit_reading',1,now(), jsonb_build_object('data',jsonb_build_object('readings',jsonb_build_array(
	 jsonb_build_object('period','weekly','pct',100,'resetsAt',$3::bigint)))))`, newID(), run, nowMs()+time.Hour.Milliseconds())
	dispatch()
	if got := account(unhanded); got == full {
		t.Fatalf("the unhanded start stayed on %s at 100 %%", full)
	}
}
