package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

// A database invariant raised after placement writes must roll back only the
// affected run. A healthy run on another host still gets a start in that pass.
func TestDispatchPassIsolatesExecutionInvariant(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	for _, host := range []string{"poison-host", "healthy-host"} {
		headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
		code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(),
			Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
		}, headers)
		if code != 200 {
			t.Fatalf("poll %s: %d %v", host, code, reply)
		}
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
			VALUES ($1,$1,'codex',$2,'all',$3)`, "account-"+host, testOwnerEmail,
			jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": host + "-login", "readiness": "ready"}}}))
	}
	queue := func(host string) string {
		t.Helper()
		var session contract.SessionStartReply
		e.opInto(t, "session_start", doc{"hostId": host, "profileId": "codex-researcher",
			"requestId": host, "text": "Run the invented dispatch fixture."}, e.ownerHeaders(), &session)
		id, _ := jsonText(session.ExecutionId)
		if id == "" {
			t.Fatal("no execution returned")
		}
		return id
	}
	poison := queue("poison-host")
	healthy := queue("healthy-host")
	lifecycleSQL(t, e, `CREATE FUNCTION reject_test_dispatch() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.host_id='poison-host' THEN RAISE EXCEPTION 'invented dispatch invariant'; END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER reject_test_dispatch BEFORE INSERT ON command
		FOR EACH ROW EXECUTE FUNCTION reject_test_dispatch()`)

	if err := e.app.dispatchPass(e.ctx, true); err != nil {
		t.Fatalf("dispatch pass: %v", err)
	}
	const reason = "ERROR: invented dispatch invariant (SQLSTATE P0001)"
	var state, failure string
	var assigned bool
	var commands int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, problem, host_id IS NOT NULL,
		(SELECT count(*) FROM command WHERE execution_id=$1) FROM execution WHERE id=$1`, poison).
		Scan(&state, &failure, &assigned, &commands); err != nil || state != "failed" || failure != reason || assigned || commands != 0 {
		t.Fatalf("poison execution: state=%q reason=%q assigned=%t commands=%d err=%v", state, failure, assigned, commands, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command
		WHERE execution_id=$1 AND host_id='healthy-host' AND kind='start' AND status='pending'`, healthy).
		Scan(&commands); err != nil || commands != 1 {
		t.Fatalf("healthy start commands=%d err=%v", commands, err)
	}
	if err := e.app.dispatchPass(e.ctx, true); err != nil {
		t.Fatalf("second dispatch pass: %v", err)
	}
	var problems int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem
		WHERE cause=$1 AND state='open' AND text=$2`, "dispatch-failure:"+poison, reason).
		Scan(&problems); err != nil || problems != 1 {
		t.Fatalf("dispatch Problems=%d err=%v", problems, err)
	}
}

// A queued bot run with unavailable authority stays parked without a start command.
func TestDispatchBotPermissionWait(t *testing.T) {
	e := openTestCoordinator(t, false)
	var session contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": "desiign", "profileId": "codex-researcher",
		"requestId": "bot-permission-wait", "text": "Invented queued bot work"}, e.ownerHeaders(), &session)
	id, _ := jsonText(session.ExecutionId)
	lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"botContext":{"botId":"unavailable-bot"}}' WHERE id=$1`, id)
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var state, reason string
	var commands int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, coalesce(wait_reason,''),
		(SELECT count(*) FROM command WHERE execution_id=$1) FROM execution WHERE id=$1`, id).
		Scan(&state, &reason, &commands); err != nil {
		t.Fatal(err)
	}
	if state != "preparing" || reason != "permission" || commands != 0 {
		t.Fatalf("bot state %q, wait %q, commands %d", state, reason, commands)
	}
}

func TestDispatchTaskWaitsForWriteGrant(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	const member, project, host = "member@trial.test", "desiign", "permission-host"
	var registered contract.HostWriteReply
	e.opInto(t, "hosts_register", doc{"id": host, "holder": member}, e.ownerHeaders(), &registered)
	headers := map[string]string{"Authorization": "Bearer " + deref(registered.Secret)}
	poll := func() {
		t.Helper()
		if code, _ := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), ProjectRoots: []string{project},
			Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
		}, headers); code != 200 {
			t.Fatalf("poll: %d", code)
		}
	}
	poll()
	asMember := e.ownerHeaders()
	asMember["X-Fleet-Person"] = member
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Dispatch grant fixture", "projectId": project}, asMember, &task)
	var started contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": project, "taskId": task.Id, "hostId": host,
		"profileId": "codex-researcher", "requestId": "dispatch-permission", "text": "Fixture work"}, asMember, &started)
	id, _ := jsonText(started.ExecutionId)
	lifecycleSQL(t, e, "UPDATE person SET roles=ARRAY['viewer'] WHERE email=$1", member)
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	count := func(want int, waiting bool) {
		t.Helper()
		var reason string
		var commands int
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(wait_reason,''),
			(SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start') FROM execution WHERE id=$1`, id).
			Scan(&reason, &commands)
		if err != nil || commands != want || (reason == "permission") != waiting {
			t.Fatalf("wait=%q start commands=%d error=%v", reason, commands, err)
		}
	}
	count(0, true)
	lifecycleSQL(t, e, "UPDATE person SET roles=ARRAY['operator'] WHERE email=$1", member)
	poll()
	count(1, false)
	poll()
	count(1, false)
}

// Dispatch records a defect wait only when every candidate was refused for a
// defect-class cause: a host without start-access-v1 for a read-only start
// needs an update. A passing cause on another candidate (offline) is not a
// defect wait, and a placed run carries no flag.
func TestDispatchRecordsDefectPlacementWait(t *testing.T) {
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	setup := func(t *testing.T, hosts ...string) (*testCoordEnv, func(host string, caps ...string)) {
		t.Helper()
		e := openTestCoordinator(t, false)
		secrets := map[string]string{}
		for _, host := range hosts {
			secrets[host] = e.registerHost(t, host)
			lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
				VALUES ($1,$1,'codex',$2,'all',$3)`, "account-"+host, testOwnerEmail,
				jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": host + "-login", "readiness": "ready"}}}))
		}
		poll := func(host string, caps ...string) {
			t.Helper()
			if code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
				HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), Capabilities: caps,
			}, map[string]string{"Authorization": "Bearer " + secrets[host]}); code != 200 {
				t.Fatalf("poll %s: %d %v", host, code, reply)
			}
		}
		return e, poll
	}
	start := func(t *testing.T, e *testCoordEnv, pin string) string {
		t.Helper()
		req := doc{"profileId": "codex-researcher", "requestId": newID(), "access": "read", "text": "Run the invented dispatch fixture."}
		if pin != "" {
			req["hostId"] = pin
		}
		var session contract.SessionStartReply
		e.opInto(t, "session_start", req, e.ownerHeaders(), &session)
		id, _ := jsonText(session.ExecutionId)
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
		return id
	}
	read := func(t *testing.T, e *testCoordEnv, id string) (state, wait string, defect bool) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, coalesce(wait_reason,''),
			coalesce((data->>'placementDefect')::boolean,false) FROM execution WHERE id=$1`, id).Scan(&state, &wait, &defect); err != nil {
			t.Fatal(err)
		}
		return
	}
	commands := func(t *testing.T, e *testCoordEnv, id string) int {
		t.Helper()
		var n int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start'`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	t.Run("one-host", func(t *testing.T) {
		const host = "defect-host"
		e, poll := setup(t, host)
		poll(host, "codex") // no start-access-v1: a defect-class refusal
		id := start(t, e, host)
		if _, wait, defect := read(t, e, id); wait == "" || !defect {
			t.Fatalf("defect wait %q flag %v, want a flagged wait", wait, defect)
		}
		// The host is updated: the run is claimed and carries no flag.
		poll(host, string(contract.CapabilityStartAccessV1), "codex")
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
		if _, wait, defect := read(t, e, id); wait != "" || defect || commands(t, e, id) != 1 {
			t.Fatalf("placed wait %q flag %v starts %d, want a start without flag", wait, defect, commands(t, e, id))
		}
	})

	t.Run("second-host-offline", func(t *testing.T) {
		const host, other = "defect-host", "offline-host"
		e, poll := setup(t, host, other)
		poll(host, "codex")
		poll(other, string(contract.CapabilityStartAccessV1), "codex")
		// The other host stops polling: offline, a passing cause.
		lifecycleSQL(t, e, `UPDATE host_observation SET last_seen_at=now()-interval '1 day' WHERE id=$1`, other)
		e.app.pollMu.Lock()
		delete(e.app.heartbeats, other)
		e.app.pollMu.Unlock()
		id := start(t, e, "")
		var cands string
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((SELECT candidates::text FROM route_decision WHERE execution_id=$1 ORDER BY id DESC LIMIT 1),'')`, id).Scan(&cands)
		if _, wait, defect := read(t, e, id); wait == "" || defect {
			t.Fatalf("wait %q flag %v with an offline second candidate, want an unflagged wait; candidates %s", wait, defect, cands)
		}
	})
}

// A continuation's home holds the run: dispatch rebuilds the home from the
// earlier turn of the conversation (loadDispatchHomes), and only that route
// counts. A home refused for a defect is a defect wait even though another
// host could take the run.
func TestDispatchHeldHomeDefectWait(t *testing.T) {
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	e := openTestCoordinator(t, false)
	const home, other = "home-host", "good-host"
	secrets := map[string]string{}
	for _, host := range []string{home, other} {
		secrets[host] = e.registerHost(t, host)
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
			VALUES ($1,$1,'codex',$2,'all',$3)`, "account-"+host, testOwnerEmail,
			jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": host + "-login", "readiness": "ready"}}}))
	}
	poll := func(host string, caps ...string) {
		t.Helper()
		if code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), Capabilities: caps,
		}, map[string]string{"Authorization": "Bearer " + secrets[host]}); code != 200 {
			t.Fatalf("poll %s: %d %v", host, code, reply)
		}
	}
	poll(home, "codex") // no start-access-v1 for a read-only start: a defect-class refusal
	var session contract.SessionStartReply
	e.opInto(t, "session_start", doc{"profileId": "codex-researcher", "requestId": newID(), "access": "read",
		"text": "Run the invented dispatch fixture."}, e.ownerHeaders(), &session)
	id, _ := jsonText(session.ExecutionId)
	// An earlier turn of this conversation ran on the home host with its login.
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,host_id,harness,directed_by,started_at,ended_at,seq,data)
		SELECT $1,'agent_run','succeeded','confirmed',session_id,$3,'codex',directed_by,now()-interval '1 hour',now()-interval '50 minutes',seq-1,
		jsonb_build_object('effectiveAccount',jsonb_build_object('accountId','account-'||$3,'binding',$3||'-login'),'dispatch',jsonb_build_object('harness','codex'))
		FROM execution WHERE id=$2`, newID(), id, home)
	lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_set(jsonb_set(jsonb_set(data,'{dispatch,last}',to_jsonb($2::text)),
		'{dispatch,lastAccount}',to_jsonb('account-'||$2)),'{dispatch,lastBinding}',to_jsonb($2||'-login')) WHERE id=$1`, id, home)
	poll(other, string(contract.CapabilityStartAccessV1), "codex")
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var wait string
	var defect bool
	var starts int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(wait_reason,''), coalesce((data->>'placementDefect')::boolean,false),
		(SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start') FROM execution WHERE id=$1`, id).Scan(&wait, &defect, &starts); err != nil {
		t.Fatal(err)
	}
	if wait == "" || starts != 0 || !defect {
		t.Fatalf("held home: wait %q starts %d flag %v, want a flagged wait without a start", wait, starts, defect)
	}
}

func TestDispatchSettlesPreparingRunsWithoutAnOwner(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,pipeline_run_id) VALUES
		('orphan-session','specq','ended-pipeline'),
		('queued-session','specq','working-pipeline'),
		('chat-session','specq',NULL);
		INSERT INTO execution(id,kind,state,project_id,session_id,data) VALUES
		('ended-pipeline','pipeline_run','failed','specq',NULL,'{}'),
		('working-pipeline','pipeline_run','running','specq',NULL,'{}'),
		('orphan-preparing','agent_run','preparing','specq','orphan-session','{"pipelineRunId":"ended-pipeline"}'),
		('queued-preparing','agent_run','preparing','specq','queued-session','{"pipelineRunId":"working-pipeline"}'),
		('chat-preparing','agent_run','preparing','specq','chat-session','{}')`)
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		"orphan-preparing": "failed",
		"queued-preparing": "preparing",
		"chat-preparing":   "preparing",
	} {
		var state string
		err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state::text FROM execution WHERE id=$1", id).Scan(&state)
		if err != nil || state != want {
			t.Fatalf("%s state=%q, want %q (err=%v)", id, state, want, err)
		}
	}
}

func TestDispatchBoundsStaticPathRefusals(t *testing.T) {
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	e := openTestCoordinator(t, false)
	const host = "static-host"
	secret := e.registerHost(t, host)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES ('static-account','static-account','codex',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": "static-login", "readiness": "ready"}}}))
	if code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"}}, map[string]string{"Authorization": "Bearer " + secret}); code != 200 {
		t.Fatalf("poll=%d %v", code, reply)
	}
	var session contract.SessionStartReply
	e.opInto(t, "session_start", doc{"profileId": "codex-researcher", "requestId": newID(), "access": "read", "text": "Read /Users/nonexistent-fleet-fixture/data"}, e.ownerHeaders(), &session)
	id, _ := jsonText(session.ExecutionId)
	lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_set(data,'{createdAt}',to_jsonb((extract(epoch from now()-interval '31 minutes')*1000)::bigint)) WHERE id=$1`, id)
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var state, detail string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,coalesce(problem,'') FROM execution WHERE id=$1`, id).Scan(&state, &detail); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || !strings.Contains(detail, "/Users/nonexistent-fleet-fixture/data") {
		t.Fatalf("state=%q problem=%q", state, detail)
	}
}
