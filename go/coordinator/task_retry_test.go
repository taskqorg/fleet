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
		VALUES ($1, 'hello-world', 'Retry me', 'x', 'in_progress', $2)`, task, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session(id, project_id, task_id, directed_by, payload)
		VALUES ($1, 'hello-world', $2, $3, '{"access":"write","branch":true,"role":"worker","agentConfig":{"id":"coding-worker"}}'::jsonb)`, sid, task, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, task_id, session_id, directed_by, problem)
		VALUES ($1, 'agent_run', 'failed', 'confirmed', 'hello-world', $2, $3, $4, 'step:boom')`, newID(), task, sid, testOwnerEmail)
	e.opInto(t, "task_update", doc{"taskId": task, "action": "fail"}, e.ownerHeaders(), &contract.TaskDetail{})
	return task, sid
}

func TestTaskRetryOperation(t *testing.T) {
	e := retryFixture(t)
	h := e.ownerHeaders()
	task, sid := seedFailedRetryTask(t, e)

	// A non-failed task is refused with 409 and nothing changes.
	other := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id, project_id, title, state, directed_by) VALUES ($1,'hello-world','Live','in_progress',$2)`, other, testOwnerEmail)
	if code, _ := e.callJSON(t, "POST", "/api/ops/task_retry", doc{"taskId": other, "reason": "again"}, h); code != 409 {
		t.Fatalf("non-failed retry = HTTP %d, want 409", code)
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/task_retry", doc{"taskId": task, "reason": " "}, h); code != 400 {
		t.Fatalf("empty reason = HTTP %d, want 400", code)
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/task_retry", doc{"taskId": task, "reason": "x", "avoidHost": "nowhere"}, h); code != 400 {
		t.Fatalf("unknown host = HTTP %d, want 400", code)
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
		t.Fatalf("new runs=%d avoiding runs=%d audit rows=%d, session %s", runs, avoided, audits, sid)
	}
	// Replay with the same requestId returns the first result; a fresh call while the run is open is refused.
	e.opInto(t, "task_retry", doc{"taskId": task, "reason": "flaky host", "avoidHost": "retry-a", "requestId": "r1"}, h, &got)
	if code, _ := e.callJSON(t, "POST", "/api/ops/task_retry", doc{"taskId": task, "reason": "again", "requestId": "r2"}, h); code != 409 {
		t.Fatalf("second retry while open = HTTP %d, want 409", code)
	}
}

// A retry that avoids the continuation's home starts on another ready host, not on a wait for the home.
func TestTaskRetryAvoidsContinuationHome(t *testing.T) {
	e := retryFixture(t)
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		k, err := loadDispatchContext(q, q.ctx())
		if err != nil {
			return err
		}
		for _, h := range []string{"retry-a", "retry-b"} {
			k.persistedSeen[h] = float64(nowMs())
			e.app.enterHostPoll(h)
			defer e.app.exitHostPoll(h)
		}
		run := dispatchExecution{Model: "sonnet[1m]", DirectedBy: ptr(testOwnerEmail), CreatedAt: nowMs(),
			Dispatch: &dispatchSpec{Harness: "claude", Last: ptr("retry-a"), AvoidHost: ptr("retry-a")}}
		routes, err := e.app.executionCandidates(q, &run, k)
		if err != nil {
			return err
		}
		routes = e.app.placeContinuation(routes, k, *run.Dispatch, nil, &run, nowMs(), false)
		best, _, _ := dispatchChoice(routes)
		if best == nil || best.Host != "retry-b" {
			t.Fatalf("retry avoiding its home chose %+v", best)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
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

// An avoided host never displaces a reached stop budget as the dispatch decision.
func TestTaskRetryAvoidanceKeepsStopBudget(t *testing.T) {
	stop := &candidate{Host: "b", Skipped: "budget", Cause: "budget:stop", Stop: true}
	avoided := &candidate{Host: "a", Skipped: "y", Cause: "host:a:avoided"}
	if _, wait, _ := dispatchChoice([]*candidate{avoided, stop}); wait == avoided {
		t.Fatalf("avoided host displaced the stop budget: %+v", wait)
	}
}

// An unusable latest-run session is refused with 409 and nothing changes; no other session is tried.
func TestTaskRetryUnusableSessionRefused(t *testing.T) {
	e := retryFixture(t)
	h := e.ownerHeaders()
	task, sid := seedFailedRetryTask(t, e)
	spare := newID() // a healthy older session must not be used as a fallback
	lifecycleSQL(t, e, `INSERT INTO session(id, project_id, task_id, directed_by, payload)
		VALUES ($1, 'hello-world', $2, $3, '{"access":"write","branch":true,"role":"worker"}'::jsonb)`, spare, task, testOwnerEmail)
	lifecycleSQL(t, e, `UPDATE session SET task_id=NULL WHERE id=$1`, sid)
	count := func(q string) (n int) {
		if err := e.ownerStore.pool.QueryRow(e.ctx, q, task).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	code, _ := e.callJSON(t, "POST", "/api/ops/task_retry", doc{"taskId": task, "reason": "again"}, h)
	if code != 409 {
		t.Fatalf("unusable session retry = HTTP %d, want 409", code)
	}
	if n := count(`SELECT count(*) FROM task WHERE id=$1 AND state='failed'`); n != 1 {
		t.Fatalf("task left Failed")
	}
	if n := count(`SELECT count(*) FROM execution WHERE task_id=$1`); n != 1 {
		t.Fatalf("a run was admitted: %d runs", n)
	}
	if n := count(`SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='retry'`); n != 0 {
		t.Fatalf("retry was audited")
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
	if err == nil || !strings.Contains(err.Error(), "PM bot") {
		t.Fatalf("worker agent retry = %v, want PM-bot refusal", err)
	}
	var state string
	_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM task WHERE id=$1`, task).Scan(&state)
	if state != "failed" {
		t.Fatalf("state = %s", state)
	}
}

// Refusals before any write: a non-owner person, an open dependency and a blank avoidHost.
func TestTaskRetryRefusalsChangeNothing(t *testing.T) {
	e := retryFixture(t)
	h := e.ownerHeaders()
	task, _ := seedFailedRetryTask(t, e)
	blocker := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id, project_id, title, state, directed_by) VALUES ($1,'hello-world','Blocker','in_progress',$2)`, blocker, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO task_dependency(task_id,depends_on_task_id,kind) VALUES ($1,$2,'blocks')`, task, blocker)
	if code, _ := e.callJSON(t, "POST", "/api/ops/task_retry", doc{"taskId": task, "reason": "x"}, h); code != 409 {
		t.Fatalf("open dependency = HTTP %d, want 409", code)
	}
	lifecycleSQL(t, e, `DELETE FROM task_dependency WHERE task_id=$1`, task)
	if code, _ := e.callJSON(t, "POST", "/api/ops/task_retry", doc{"taskId": task, "reason": "x", "avoidHost": "  "}, h); code != 400 {
		t.Fatalf("blank avoidHost = HTTP %d, want 400", code)
	}
	p := *e.app.peopleSnapshot().person(testOwnerEmail)
	p.Owner = false
	err := e.appStore.Write(e.ctx, &Request{app: e.app, person: &p}, nil, func(q *Request) error {
		_, err := taskRetry(q, &contract.TaskRetryRequest{TaskId: task, Reason: "x"})
		return err
	})
	var he *HTTPError
	if !asHTTP(err, &he) || (he.Code != 403 && he.Code != 404) {
		t.Fatalf("non-owner person = %v, want a refusal", err)
	}
	var state string
	_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM task WHERE id=$1`, task).Scan(&state)
	if state != "failed" {
		t.Fatalf("state = %s", state)
	}
}
