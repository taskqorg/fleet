package main

import (
	"encoding/json"
	"strings"
	"testing"

	"fleet/contract"
)

// T-FLT-1132: a run no host has started reads the project as it is now (start_project.go). Every test changes the
// project through project_update, the operation people and agents use, and then lets the run reach a host.

// changeProject saves a new revision of the project with change applied to its current settings; it returns the new
// revision.
func changeProject(t *testing.T, e *testCoordEnv, id, request string, change func(settings map[string]any)) int64 {
	t.Helper()
	var head definitionRow
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		heads, err := definitionsOf(q.ctx(), q.db(), definitionFilter{kind: "project", id: id, current: true})
		if err == nil && len(heads) > 0 {
			head = heads[0]
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var content map[string]any
	if err := json.Unmarshal(head.Content, &content); err != nil {
		t.Fatal(err)
	}
	settings, _ := content["settings"].(map[string]any)
	change(settings)
	var out projectWriteResult
	e.opInto(t, "project_update", doc{"projectId": id, "requestId": request, "baseRevision": head.Head, "content": content},
		e.ownerHeaders(), &out)
	return head.Head + 1
}

// startRunRecord reads the fields of a run this file checks.
type startRunRecord struct {
	Host, Revision, ProjectRef, Profile, Harness, Skills, Workspace string
}

func readRun(t *testing.T, e *testCoordEnv, run string) startRunRecord {
	t.Helper()
	var r startRunRecord
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,''), coalesce(data#>>'{projectSnapshot,revision}',''),
	 coalesce((SELECT d->>'revision' FROM jsonb_array_elements(coalesce(data->'definitions','[]')) d WHERE d->>'kind'='project'),''),
	 coalesce(data#>>'{agentConfig,id}',''), coalesce(data#>>'{dispatch,harness}',''),
	 coalesce(data#>>'{dispatch,payload,skills}',''), coalesce(data#>>'{workspaceSnapshot,revision}','')
	 FROM execution WHERE id=$1`, run).Scan(&r.Host, &r.Revision, &r.ProjectRef, &r.Profile, &r.Harness, &r.Skills, &r.Workspace); err != nil {
		t.Fatal(err)
	}
	return r
}

// placedRun starts a run, places it on the fixture's host and checks its start is pending, never handed out.
func placedRun(t *testing.T, f *hostFaultFixture, request string) string {
	t.Helper()
	run := f.run(request)
	f.dispatch()
	if f.hostOf(run) == "" {
		t.Fatalf("run %s is not placed", run)
	}
	var pending int
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start' AND status='pending' AND handed_out=false`, run).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending unhanded starts %d (%v)", pending, err)
	}
	return run
}

func bumpBudget(text string) func(map[string]any) {
	return func(s map[string]any) { s["taskRunBudget"] = float64(len(text) + 3) }
}

// replaced reports the start-replaced audit rows of the run that name a changed project.
func replaced(t *testing.T, e *testCoordEnv, run string) int {
	t.Helper()
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target='execution:'||$1::text AND field='start-replaced'
	 AND payload->>'reason' LIKE '%project definition changed%'`, run).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// pollStarts polls as the host's command loop and returns the start commands it hands out for run.
func pollStarts(t *testing.T, f *hostFaultFixture, host, query, run string) int {
	t.Helper()
	code, body := f.e.callJSON(t, "POST", contract.RoutePoll.Path+query, contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
		Load: &contract.HostLoad{Cpus: ptr(int64(8)), Load1: ptr(0.0)},
	}, f.headers[host])
	if code != 200 {
		t.Fatalf("poll: %d %v", code, body)
	}
	n := 0
	commands, _ := body["commands"].([]any)
	for _, c := range commands {
		cmd, _ := c.(map[string]any)
		if cmd["kind"] == "start" && cmd["executionId"] == run {
			n++
		}
	}
	return n
}

// Requirement (item 3): a harness no host the project's placement allows can run waits with the subscription cause
// (and its stall Problem), whether an excluded host was seen or not, for a fixed harness as for a drawn kind.
func TestEligibilityWaitNamesHarnessNoAllowedHostOffers(t *testing.T) {
	excluded := &candidate{Harness: "claude", Host: "owner-mac", Cause: "placement:only:host", Skipped: "Project placement excludes owner-mac"}
	noSub := &candidate{Harness: "claude", Host: "pds18-native", Cause: "host:pds18-native:subscription:claude", Skipped: "no claude subscription is bound to pds18-native"}
	reason, _, cause := eligibilityWait([]*candidate{excluded, noSub}, "d", "tight")
	if cause != "director:d:tight:claude" || reason != "No Claude subscription is allowed for d in project tight" {
		t.Fatalf("wait = %q %q", reason, cause)
	}
	if r, fix, c := eligibilityWait([]*candidate{excluded}, "d", "tight"); c != "director:d:tight:claude" ||
		!strings.Contains(r, "No host the project's placement allows offers a Claude subscription") || !strings.Contains(fix, "placement allows") {
		t.Fatalf("only excluded hosts must name the harness mismatch with a fix: %q %q %q", r, fix, c)
	}
	// A run pinned to an excluded host says nothing about the allowed hosts: no project-wide shortage.
	if r, _, c := eligibilityWaitFor([]*candidate{excluded}, "d", "tight", true); r != "" || c != "" {
		t.Fatalf("a host pin must not raise the project-wide mismatch: %q %q", r, c)
	}
	// Every host allowed, the project's subscription list allows only another kind: a fixed Claude run.
	listed := &candidate{Harness: "claude", Host: "pds18-native", Cause: "placement:only:subscription", Skipped: "Project placement excludes this subscription"}
	if _, fix, c := eligibilityWait([]*candidate{listed}, "d", "tight"); c != "director:d:tight:claude" || !strings.Contains(fix, "tight's placement allows") {
		t.Fatalf("fixed run refused by the subscription list: %q %q", c, fix)
	}
	// The allowed host's candidate refused by the list, the subscription bound only to an excluded host.
	if _, _, c := eligibilityWait([]*candidate{excluded, listed}, "d", "tight"); c != "director:d:tight:claude" {
		t.Fatalf("allowed host refused by the list beside an excluded host: %q", c)
	}
}

// inTx runs fn in a coordinator write transaction.
func inTx(t *testing.T, e *testCoordEnv, fn func(q *Request) error) {
	t.Helper()
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
		t.Fatal(err)
	}
}

// retryRunAfterRemap: a retry run whose session is changed by prepare, then the worker role remapped and dispatch run;
// it returns the run's profile before and after.
func retryRunAfterRemap(t *testing.T, request string, prepare func(e *testCoordEnv, run, session string)) (before, after string) {
	t.Helper()
	e := retryFixture(t)
	task, _ := seedFailedRetryTask(t, e)
	var got contract.TaskDetail
	e.opInto(t, "task_retry", doc{"taskId": task, "reason": "role remap", "requestId": request}, e.ownerHeaders(), &got)
	var run, session string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, session_id FROM execution WHERE task_id=$1 AND state='preparing'`, task).Scan(&run, &session); err != nil {
		t.Fatal(err)
	}
	before = readRun(t, e, run).Profile
	prepare(e, run, session)
	remap := "claude-worker"
	if before == remap {
		remap = "coding-worker"
	}
	changeProject(t, e, "desiign", request+"-roles", func(s map[string]any) {
		roles, _ := s["roles"].(map[string]any)
		if roles == nil {
			roles = map[string]any{}
		}
		roles["worker"] = remap
		s["roles"] = roles
	})
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	return before, readRun(t, e, run).Profile
}
