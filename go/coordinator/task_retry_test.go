package main

import (
	"testing"

	"fleet/contract"
)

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
	if _, wait, _ := dispatchChoice([]*candidate{stop, avoided}); wait != stop {
		t.Fatalf("avoided host displaced the stop budget: %+v", wait)
	}
}
