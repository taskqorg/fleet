package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

// retryRoutes places a run on two ready hosts with the given spec and reports each host's refusal cause.
func retryRoutes(t *testing.T, e *testCoordEnv, spec dispatchSpec) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		k, err := loadDispatchContext(q, q.ctx())
		if err != nil {
			return err
		}
		now := nowMs()
		for _, h := range []string{"retry-a", "retry-b"} {
			k.persistedSeen[h] = float64(now)
			e.app.enterHostPoll(h)
			defer e.app.exitHostPoll(h)
		}
		spec.Harness = "claude"
		run := dispatchExecution{Model: "sonnet[1m]", DirectedBy: ptr(testOwnerEmail), Dispatch: &spec}
		routes, err := e.app.executionCandidates(q, &run, k)
		if err != nil {
			return err
		}
		for _, r := range routes {
			if _, seen := got[r.Host]; !seen || r.Skipped == "" {
				got[r.Host] = r.Cause
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func retryFixture(t *testing.T) *testCoordEnv {
	e := openTestCoordinator(t, false)
	for _, host := range []string{"retry-a", "retry-b"} {
		e.registerHost(t, host)
		lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload)
		 VALUES ($1,now(),jsonb_set('{"harnessVersions":[{"harness":"claude","expected":"2.1.321","observed":"2.1.321"}]}', '{load}', $2))
		 ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at,payload=excluded.payload`, host,
			jsonBytes(hostLoadFromContract(testPlacementLoad(), nowMs())))
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		 VALUES ($1,$1,'claude',$2,'all',$3)`, "acct-"+host, testOwnerEmail, jsonBytes(doc{"bindings": []doc{{
			"hostId": host, "binding": "test-login", "readiness": "ready",
		}}}))
	}
	return e
}

// T-FLT-1057: avoidHost skips that host for the run; the other host is unaffected.
func TestTaskRetryAvoidHostPlacement(t *testing.T) {
	e := retryFixture(t)
	got := retryRoutes(t, e, dispatchSpec{AvoidHost: ptr("retry-a")})
	if got["retry-a"] != "host:retry-a:avoided" {
		t.Fatalf("avoided host cause = %q: %v", got["retry-a"], got)
	}
	if strings.Contains(got["retry-b"], "avoided") || got["retry-b"] != "" {
		t.Fatalf("other host was refused: %v", got)
	}
	if code, _ := ClassifyCauseString("host:retry-a:avoided"); code != RefusalHostAvoided || !isPassing(code) {
		t.Fatalf("host_avoided is not a registered passing refusal: %v", code)
	}
	// A project pin is never overridden: pinned to the avoided host the run waits, it does not move.
	pinned := retryRoutes(t, e, dispatchSpec{Host: ptr("retry-a"), AvoidHost: ptr("retry-a")})
	if pinned["retry-a"] != "host:retry-a:avoided" || pinned["retry-b"] != "" && !strings.Contains(pinned["retry-b"], "requested") {
		t.Fatalf("pinned run: %v", pinned)
	}
	if free := retryRoutes(t, e, dispatchSpec{Host: ptr("retry-a")}); free["retry-a"] != "" {
		t.Fatalf("a pin without avoidance must place: %v", free)
	}
}

func isPassing(c RefusalCode) bool {
	d, ok := LookupRefusalCause(c)
	return ok && d.Class == ClassPassing
}

func seedFailedRetryTask(t *testing.T, e *testCoordEnv) (task, sid string) {
	task, sid = newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO task(id, project_id, title, expected_outcome, state, directed_by)
		VALUES ($1, 'desiign', 'Retry me', 'x', 'in_progress', $2)`, task, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session(id, project_id, task_id, directed_by, payload)
		VALUES ($1, 'desiign', $2, $3, '{"access":"write","branch":true,"role":"worker","agentConfig":{"id":"coding-worker"}}'::jsonb)`, sid, task, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, task_id, session_id, directed_by, problem)
		VALUES ($1, 'agent_run', 'failed', 'confirmed', 'desiign', $2, $3, $4, 'step:boom')`, newID(), task, sid, testOwnerEmail)
	e.opInto(t, "task_update", doc{"taskId": task, "action": "fail"}, e.ownerHeaders(), &contract.TaskDetail{})
	return task, sid
}

func TestTaskRetryOperation(t *testing.T) {
	e := retryFixture(t)
	h := e.ownerHeaders()
	task, sid := seedFailedRetryTask(t, e)

	// A non-failed task is refused with 409 and nothing changes.
	other := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id, project_id, title, state, directed_by) VALUES ($1,'desiign','Live','in_progress',$2)`, other, testOwnerEmail)
	if code, _ := e.callJSON(t, "POST", "/api/ops/task_retry", doc{"taskId": other, "reason": "again"}, h); code != 409 {
		t.Fatalf("non-failed retry = HTTP %d, want 409", code)
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/task_retry", doc{"taskId": task, "reason": " "}, h); code != 400 {
		t.Fatalf("empty reason = HTTP %d, want 400", code)
	}
	for _, bad := range []any{"nowhere", "", "  ", nil} {
		if code, _ := e.callJSON(t, "POST", "/api/ops/task_retry", doc{"taskId": task, "reason": "x", "avoidHost": bad}, h); code != 400 {
			t.Fatalf("avoidHost %q = HTTP %d, want 400", bad, code)
		}
	}

	var got contract.TaskDetail
	e.opInto(t, "task_retry", doc{"taskId": task, "reason": "flaky host", "avoidHost": "retry-a", "requestId": "r1"}, h, &got)
	if got.State != contract.TaskStateQueued && got.State != contract.TaskStateInProgress {
		t.Fatalf("state after retry = %s", got.State)
	}
	var runs, avoided, audits int
	for q, dst := range map[string]*int{
		`SELECT count(*) FROM execution WHERE task_id='` + task + `' AND state NOT IN ('failed')`:                               &runs,
		`SELECT count(*) FROM execution WHERE task_id='` + task + `' AND data->'dispatch'->>'avoidHost'='retry-a'`:              &avoided,
		`SELECT count(*) FROM audit_log WHERE target='task:` + task + `' AND field='retry' AND payload->>'reason'='flaky host'`: &audits,
	} {
		if err := e.ownerStore.pool.QueryRow(e.ctx, q).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	if runs != 1 || avoided != 1 || audits != 1 {
		t.Fatalf("new runs=%d avoiding runs=%d audit rows=%d", runs, avoided, audits)
	}
	// The run starts a NEW session: the failed run's session is neither reused nor unarchived.
	var onOld, sessions int
	_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE task_id=$1 AND session_id=$2`, task, sid).Scan(&onOld)
	_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM session WHERE task_id=$1`, task).Scan(&sessions)
	if onOld != 1 || sessions != 2 {
		t.Fatalf("runs on the old session=%d (want 1), task sessions=%d (want 2)", onOld, sessions)
	}
	// Replay with the same requestId returns the first result; a fresh call while the run is open is refused.
	e.opInto(t, "task_retry", doc{"taskId": task, "reason": "flaky host", "avoidHost": "retry-a", "requestId": "r1"}, h, &got)
	if code, _ := e.callJSON(t, "POST", "/api/ops/task_retry", doc{"taskId": task, "reason": "again", "requestId": "r2"}, h); code != 409 {
		t.Fatalf("second retry while open = HTTP %d, want 409", code)
	}
}

// The wait cause of a run whose only eligible host is avoided names that host.
func TestTaskRetryWaitNamesAvoidedHost(t *testing.T) {
	other := &candidate{Host: "b", Skipped: "x", Cause: "placement:only:host"}
	avoided := &candidate{Host: "a", Skipped: "y", Cause: "host:a:avoided"}
	if _, wait, _ := dispatchChoice([]*candidate{other, avoided}); wait != avoided {
		t.Fatalf("wait = %+v", wait)
	}
}

// A non-PM agent is refused before any write.
func TestTaskRetryNonPMAgentRefused(t *testing.T) {
	e := retryFixture(t)
	task, _ := seedFailedRetryTask(t, e)
	var run string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM execution WHERE task_id=$1`, task).Scan(&run); err != nil {
		t.Fatal(err)
	}
	q := &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail), agent: "execution:" + run}
	err := e.appStore.Write(e.ctx, q, nil, func(q *Request) error {
		_, err := taskRetry(q, &contract.TaskRetryRequest{TaskId: task, Reason: "again"})
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "may retry") {
		t.Fatalf("worker agent retry = %v, want refusal", err)
	}
	var state string
	_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM task WHERE id=$1`, task).Scan(&state)
	if state != "failed" {
		t.Fatalf("state = %s", state)
	}
}

// An avoided host never displaces a reached stop budget as the dispatch decision.
func TestTaskRetryAvoidanceKeepsStopBudget(t *testing.T) {
	stop := &candidate{Host: "b", Skipped: "budget", Cause: "budget:stop", Stop: true}
	avoided := &candidate{Host: "a", Skipped: "y", Cause: "host:a:avoided"}
	if _, wait, _ := dispatchChoice([]*candidate{stop, avoided}); wait != stop {
		t.Fatalf("avoided host displaced the stop budget: %+v", wait)
	}
}

// Only the owner or the PM bot retries: a non-owner writer is refused, and an open blocking dependency does not stop a retry.
func TestTaskRetryAuthorityAndDependency(t *testing.T) {
	e := retryFixture(t)
	task, _ := seedFailedRetryTask(t, e)
	member := e.ownerHeaders()
	member["X-Fleet-Person"] = "member@trial.test"
	if code, _ := e.callJSON(t, "POST", "/api/ops/task_retry", doc{"taskId": task, "reason": "x"}, member); code != 403 {
		t.Fatalf("non-owner retry = HTTP %d, want 403", code)
	}
	dep := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id, project_id, title, state, directed_by) VALUES ($1,'desiign','Blocker','in_progress',$2)`, dep, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO task_dependency(task_id, depends_on_task_id, kind) VALUES ($1,$2,'blocks')`, task, dep)
	var got contract.TaskDetail
	e.opInto(t, "task_retry", doc{"taskId": task, "reason": "dep"}, e.ownerHeaders(), &got)
	if got.State == contract.TaskStateFailed {
		t.Fatalf("retry with an open dependency left the task failed")
	}
}

// A start key that already belongs to a session is refused before the first write: the task stays failed.
func TestTaskRetryStartKeyConflictWritesNothing(t *testing.T) {
	e := retryFixture(t)
	task, _ := seedFailedRetryTask(t, e)
	lifecycleSQL(t, e, `INSERT INTO session(id, project_id, task_id, directed_by, payload)
		VALUES ($1, 'desiign', $2, $3, jsonb_build_object('startRequest', 'desiign:task-retry:'||$2||':dup','role','worker'))`, newID(), task, testOwnerEmail)
	if code, _ := e.callJSON(t, "POST", "/api/ops/task_retry", doc{"taskId": task, "reason": "x", "requestId": "dup"}, e.ownerHeaders()); code != 409 {
		t.Fatalf("start-key conflict = HTTP %d, want 409", code)
	}
	var state string
	_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM task WHERE id=$1`, task).Scan(&state)
	if state != "failed" {
		t.Fatalf("state = %s", state)
	}
}

// The retry answers the open failure-triage card: none stays open, and a later failure opens exactly one new card.
func TestTaskRetryWithdrawsFailureTriage(t *testing.T) {
	e := retryFixture(t)
	h := e.ownerHeaders()
	task, _ := seedFailedRetryTask(t, e)
	triage := func(state string) int {
		t.Helper()
		var n int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND state=$2 AND data ? 'taskFailureTriage'`, task, state).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := triage("open"); n != 1 {
		t.Fatalf("open triage before retry = %d, want 1", n)
	}
	var got contract.TaskDetail
	e.opInto(t, "task_retry", doc{"taskId": task, "reason": "flaky host"}, h, &got)
	if n := triage("open"); n != 0 {
		t.Fatalf("open triage after retry = %d, want 0", n)
	}
	var reason, actor string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->'withdrawal'->>'reason',''), coalesce(data->'withdrawal'->>'actor','')
		FROM question WHERE task_id=$1 AND state='withdrawn' AND data ? 'taskFailureTriage'`, task).Scan(&reason, &actor); err != nil {
		t.Fatal(err)
	}
	if reason != "Task retried: flaky host" || actor == "" {
		t.Fatalf("withdrawal reason=%q actor=%q", reason, actor)
	}
	// The retried run fails as well: the task fails again with exactly one new open triage card.
	lifecycleSQL(t, e, `UPDATE execution SET state='failed', observation='confirmed', problem='step:boom' WHERE task_id=$1 AND state<>'failed'`, task)
	e.opInto(t, "task_update", doc{"taskId": task, "action": "fail"}, h, &got)
	if got.State != contract.TaskStateFailed {
		t.Fatalf("state after second failure = %s", got.State)
	}
	if open, withdrawn := triage("open"), triage("withdrawn"); open != 1 || withdrawn != 1 {
		t.Fatalf("after second failure open=%d withdrawn=%d, want 1 and 1", open, withdrawn)
	}
}

// T-FLT-1074: the owner, the PM bot, a duty bot and operator agents (site-agents) retry; a project worker and an
// agent of another project are refused with 403, and nothing changes.
func TestTaskRetryOperatorAuthority(t *testing.T) {
	e := retryFixture(t)
	const dutyJSON = `{"problems":{"projects":["desiign"]}}`
	lifecycleSQL(t, e, `INSERT INTO bot(id,project_id,director,revision) VALUES('retry-duty','fleet',$1,1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
		VALUES('retry-duty',1,'Duty','Recovery','pm','','','','UTC',false,$1)`, dutyJSON)
	agentRun := func(label, project, bot string, profile ...string) string {
		profile = append(profile, "pm")
		sid, run := "s-"+label, "run-"+label
		var b any
		if bot != "" {
			b = bot
		}
		lifecycleSQL(t, e, `INSERT INTO session(id, project_id, bot_id, payload) VALUES ($1,$2,$3,jsonb_build_object('agentConfig', jsonb_build_object('id', $4::text)))`, sid, project, b, profile[0])
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, session_id, project_id, bot_id, data, config_ref)
			VALUES ($1,'agent_run','running',$2,$3,$4,'{}','{}')`, run, sid, project, b)
		return "execution:" + run
	}
	lifecycleSQL(t, e, `INSERT INTO task(id, project_id, title, state) VALUES ('bound-task','desiign','Bound','in_progress')`)
	agentRun("sworker", "desiign", "", "coding-worker")
	lifecycleSQL(t, e, `UPDATE session SET task_id='bound-task' WHERE id='s-sworker'`)
	lifecycleSQL(t, e, `INSERT INTO bot(id,project_id,director,revision) VALUES('retry-sys','fleet',$1,1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
		VALUES('retry-sys',1,'Sys','Recovery','pm','','','','UTC',false,'{"problems":{"system":true}}')`)
	siteAgents := &Person{Email: "site-agents", Grants: []personGrant{{Kind: "*"}}}
	owner := e.app.peopleSnapshot().person(testOwnerEmail)
	for _, tc := range []struct {
		name   string
		person *Person
		agent  string
		want   bool
	}{
		{"coordinator service token", siteAgents, "", true},
		{"coordinator session", siteAgents, agentRun("coord", "desiign", ""), true},
		{"duty bot", owner, agentRun("duty", "fleet", "retry-duty"), true},
		{"worker agent of the project", owner, agentRun("worker", "desiign", ""), false},
		{"site-agents worker profile without task or role", siteAgents, agentRun("rworker", "desiign", "", "coding-worker"), false},
		{"site-agents worker with a task", siteAgents, "execution:run-sworker", false},
		{"system duty bot of a project with its own duty bot", owner, agentRun("sys", "fleet", "retry-sys"), false},
		{"agent of another project", siteAgents, agentRun("other", "specq", ""), false},
	} {
		_, _ = seedFailedRetryTask(t, e)
		q := &Request{app: e.app, person: tc.person, agent: tc.agent}
		err := e.appStore.Write(e.ctx, q, nil, func(q *Request) error { return taskRetryAuthority(q, "desiign") })
		if tc.want && err != nil {
			t.Errorf("%s: refused: %v", tc.name, err)
		}
		if !tc.want && (err == nil || !strings.Contains(err.Error(), "may retry")) {
			t.Errorf("%s: err = %v, want 403 refusal", tc.name, err)
		}
	}
}
