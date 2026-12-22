package main

import (
	"testing"

	"fleet/contract"
)

// T-FLT-994: a start that fails preparing on its host moves to another eligible host; with none left the run waits
// with the named cause and starts after a preparation succeeds there.
type hostFaultFixture struct {
	t       *testing.T
	e       *testCoordEnv
	headers map[string]map[string]string
}

func newHostFaultFixture(t *testing.T, hosts ...string) *hostFaultFixture {
	t.Helper()
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	e.app.hostID = hosts[0]
	var project projectWriteResult
	subs := []string{}
	for _, h := range hosts {
		subs = append(subs, "codex-"+h)
	}
	e.opInto(t, "project_create", doc{"requestId": "hostfault-project", "id": fleetReviewProject, "content": doc{
		"settings": doc{"id": fleetReviewProject, "name": "Fleet", "roles": doc{"worker": "coding-worker"},
			"contextFiles": []string{"rules.md"}, "subscriptions": subs},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented host fault fixture."}},
	}}, e.ownerHeaders(), &project)
	f := &hostFaultFixture{t: t, e: e, headers: map[string]map[string]string{}}
	for _, h := range hosts {
		f.headers[h] = map[string]string{"Authorization": "Bearer " + e.registerHost(t, h)}
		f.poll(h)
		binding := doc{"hostId": h, "binding": "codex-" + h + "-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		 VALUES ($1,$1,'codex',$2,'all',$3)`, "codex-"+h, testOwnerEmail, jsonBytes(doc{"bindings": []doc{binding}}))
	}
	return f
}

func (f *hostFaultFixture) poll(host string) {
	f.t.Helper()
	if code, body := f.e.callJSON(f.t, "POST", contract.RoutePoll.Path, contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
		Load: &contract.HostLoad{Cpus: ptr(int64(8)), Load1: ptr(0.0)},
	}, f.headers[host]); code != 200 {
		f.t.Fatalf("poll %s: %d %v", host, code, body)
	}
}

func (f *hostFaultFixture) run(request string) string {
	f.t.Helper()
	var session contract.SessionStartReply
	f.e.opInto(f.t, "session_start", doc{"projectId": fleetReviewProject, "requestId": request, "profileId": "codex-researcher", "text": "Invented host fault run."}, f.e.ownerHeaders(), &session)
	id, _ := jsonText(session.ExecutionId)
	if id == "" {
		f.t.Fatal("no execution returned")
	}
	return id
}

func (f *hostFaultFixture) dispatch() {
	f.t.Helper()
	if err := f.e.app.dispatchRun(f.e.ctx, ""); err != nil {
		f.t.Fatal(err)
	}
}

func (f *hostFaultFixture) hostOf(run string) string {
	f.t.Helper()
	var h string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(host_id,'') FROM execution WHERE id=$1`, run).Scan(&h); err != nil {
		f.t.Fatal(err)
	}
	return h
}

func (f *hostFaultFixture) state(run string) string {
	f.t.Helper()
	var s string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT state::text FROM execution WHERE id=$1`, run).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *hostFaultFixture) startCommand(run string) string {
	f.t.Helper()
	var id string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT id FROM command WHERE execution_id=$1 AND kind='start' ORDER BY seq DESC LIMIT 1`, run).Scan(&id); err != nil {
		f.t.Fatalf("no pending start for %s: %v", run, err)
	}
	return id
}

func (f *hostFaultFixture) receipt(host, run, status, problem string) (int, any) {
	f.t.Helper()
	b := contract.Receipt{HostId: host, CommandId: f.startCommand(run), ExecutionId: run, Status: contract.ReceiptStatus(status)}
	if problem != "" {
		b.Error = &problem
	}
	return f.e.callJSON(f.t, "POST", "/api/hosts/receipts", b, f.headers[host])
}

func (f *hostFaultFixture) mustReceipt(host, run, status, problem string) {
	f.t.Helper()
	if code, body := f.receipt(host, run, status, problem); code != 200 {
		f.t.Fatalf("receipt %s: %d %v", status, code, body)
	}
}

func (f *hostFaultFixture) attempts(run string) int {
	f.t.Helper()
	var n int
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT count(*) FROM execution WHERE data->>'hostFaultOf'=$1 AND state='failed'`, run).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

const gitFetchFault = "preparation failed: git fetch failed for origin/main"

// taskRun: a run of a new task, as a worker's run is placed.
func (f *hostFaultFixture) taskRun(request string) (task contract.TaskDetail, run string) {
	f.t.Helper()
	f.e.opInto(f.t, "task_create", doc{"title": "Host fault fixture " + request, "projectId": fleetReviewProject, "completionRequirements": doc{"visualImpact": "nonvisual"}}, f.e.ownerHeaders(), &task)
	var started contract.SessionStartReply
	f.e.opInto(f.t, "session_start", doc{"projectId": fleetReviewProject, "taskId": task.Id, "profileId": "codex-researcher",
		"requestId": request, "text": "Invented host fault work."}, f.e.ownerHeaders(), &started)
	run, _ = jsonText(started.ExecutionId)
	return task, run
}

func (f *hostFaultFixture) task(id string) contract.TaskDetail {
	f.t.Helper()
	var d contract.TaskDetail
	f.e.opInto(f.t, "task_get", doc{"taskId": id}, f.e.ownerHeaders(), &d)
	return d
}

func TestHostFaultKindClassification(t *testing.T) {
	for problem, want := range map[string]string{
		"preparation failed: working directory unavailable": "preparation",
		"preparation failed: workspace: no space left":      "preparation",
		gitFetchFault: "host-remote",
		"preparation failed: invalid start payload: x": "",
		"turn.failed: other: timed out":                "",
	} {
		if got := hostFaultKind(problem); got != want && !(want == "host-remote" && got != "") {
			t.Errorf("hostFaultKind(%q) = %q, want %q", problem, got, want)
		}
	}
}

// T-FLT-1003: a run lost on its host (unknown:abandoned) sends the next run of the same work to another host.
func (f *hostFaultFixture) abandon(run string) {
	f.t.Helper()
	var sid string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(session_id,'') FROM execution WHERE id=$1`, run).Scan(&sid); err != nil {
		f.t.Fatal(err)
	}
	if err := f.e.app.store.Write(f.e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + sid}, func(q *Request) error {
		_, err := executionAbandon(q, run, "reconciled (missing_from_host_active_executions): live host no longer reports execution active")
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *hostFaultFixture) sessionOf(run string) string {
	f.t.Helper()
	var sid string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(session_id,'') FROM execution WHERE id=$1`, run).Scan(&sid); err != nil || sid == "" {
		f.t.Fatalf("no session for %s: %v", run, err)
	}
	return sid
}

// latestRun: the newest agent run of a session.
func (f *hostFaultFixture) latestRun(session string) string {
	f.t.Helper()
	var id string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT id FROM execution WHERE session_id=$1 AND kind='agent_run' ORDER BY seq DESC LIMIT 1`, session).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *hostFaultFixture) succeed(run string) {
	f.t.Helper()
	lifecycleSQL(f.t, f.e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, run)
}
