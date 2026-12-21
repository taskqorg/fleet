package main

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
	"fleet/projectpublisher"
)

// A count keeps its existing unit and cleanup verdict. Only the counted
// personal entries receive links, each with matching workspace run evidence.
func TestInventoryPersonalOutputAttribution(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, project, public = "personal-output-fixture", "personal-fixture", "public-fixture"
	for id, class := range map[string]string{project: "personal", public: "public"} {
		var created doc
		e.opInto(t, "project_create", doc{"requestId": id, "id": id, "content": doc{
			"settings":     doc{"id": id, "name": id, "data": class, "contextFiles": []string{}},
			"contextFiles": []doc{},
		}}, e.ownerHeaders(), &created)
	}
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	if code, _ := e.callJSON(t, "POST", "/api/hosts/poll?wait=1ms", doc{"hostId": host, "platform": "linux", "capabilities": []string{string(contract.CapabilityWorkspaceReleaseV1)}}, headers); code != 200 {
		t.Fatalf("fixture poll returned %d", code)
	}
	task, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "running")
	publicSID := newID()
	lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
	lifecycleSQL(t, e, "INSERT INTO session(id,project_id,directed_by) VALUES($1,$2,$3)", publicSID, public, testOwnerEmail)
	workspace := contract.WorkspaceDirectory("fixture transition")
	lifecycleSQL(t, e, "UPDATE execution SET host_id=$2, project_id=$3, data=$4 WHERE id=$1", run, host, project,
		jsonBytes(doc{"dispatch": doc{"workspaceKey": "fixture transition"}}))

	var scans []*obs.Span
	var mu sync.Mutex
	obs.SetSink(func(s *obs.Span) {
		if s.Name == "personal-output.inventory" {
			mu.Lock()
			defer mu.Unlock()
			scans = append(scans, s)
		}
	})
	t.Cleanup(func() { obs.SetSink(nil) })
	activeKey, unknownKey := strings.Repeat("a", 32), strings.Repeat("b", 32)
	report := contract.HostInventoryRequest{
		Sessions: []contract.HostInventorySession{
			{Id: sid, Output: ptr(true), Workspaces: []string{workspace, ""}},
			{Id: publicSID, Output: ptr(true), Workspaces: []string{""}},
		},
		PersonalOutputKeys: jsonBytes(doc{
			sid:       doc{workspace: activeKey, "": unknownKey, "unlisted": strings.Repeat("c", 32)},
			publicSID: doc{"": strings.Repeat("d", 32)},
		}),
		RetentionTeardown: ptr(true),
	}
	inventory := func(want []string) {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/hosts/inventory", report, headers)
		if code != 200 || reply["keep"] != float64(1) {
			t.Fatalf("active run verdict changed: %d %v", code, reply)
		}
		findings, err := cleanupStateRules(e.ctx, e.app)
		if err != nil {
			t.Fatal(err)
		}
		var count int
		for _, f := range findings {
			if f.Rule != "personal-output" {
				continue
			}
			count++
			if f.Subject != project || f.Value != 1 || !slices.Equal(f.Exemplars, want) {
				t.Fatalf("wrong scope, count or exemplars: %+v", f)
			}
		}
		if count != 1 {
			t.Fatalf("got %d personal-output findings", count)
		}
	}
	inventory([]string{activeKey, unknownKey})
	report.PersonalOutputKeys = nil // old executor
	inventory(nil)
	report.PersonalOutputKeys = json.RawMessage(`["malformed optional metadata"]`)
	inventory(nil)
	mu.Lock()
	defer mu.Unlock()
	if len(scans) != 2 || scans[0].TraceID != activeKey || scans[0].Attrs["fleet.run.state"] != "running" ||
		deref(scans[0].ExecutionID) != run || scans[1].TraceID != unknownKey || scans[1].Attrs["fleet.run.state"] != "unknown" ||
		scans[1].ExecutionID != nil || deref(scans[0].ProjectID) != project || deref(scans[1].ProjectID) != project {
		t.Fatalf("inventory trace did not preserve workspace, project and state: %+v", scans)
	}
}

// Requirement: docs/designs/fleet-host-cleanup.md#11-inventory-reconcile: an inventory tears down only settled
// sessions of the kinds that end (pipeline steps, archived or delivered sessions), never one with work in flight, and
// answers unknown for a session with no live row. Risk: a running chat loses its worktree, or a leftover is kept.
func TestClassifyInventory(t *testing.T) {
	for _, c := range []struct {
		name string
		row  db.InventorySessionsRow
		want inventoryVerdict
	}{
		{"no row", db.InventorySessionsRow{}, inventoryUnknown},
		{"unused chat", db.InventorySessionsRow{Known: true, Taskless: true}, inventoryRetained},
		{"settled chat", db.InventorySessionsRow{Known: true, Taskless: true, AllTerminal: true}, inventoryTeardown},
		{"open task", db.InventorySessionsRow{Known: true, AllTerminal: true}, inventoryRetained},
		{"task review ended", db.InventorySessionsRow{Known: true, Review: true, AllTerminal: true}, inventoryTeardown},
		{"pipeline step ended", db.InventorySessionsRow{Known: true, Pipeline: true, AllTerminal: true}, inventoryTeardown},
		{"pipeline step uploading", db.InventorySessionsRow{Known: true, Pipeline: true, Uploading: true}, inventoryDeferred},
		{"archived, live run", db.InventorySessionsRow{Known: true, Archived: true, Live: true}, inventoryKeep},
		{"delivered, question open", db.InventorySessionsRow{Known: true, Accepted: true, Asking: true}, inventoryDeferred},
		{"delivered, command pending", db.InventorySessionsRow{Known: true, Accepted: true, Busy: true}, inventoryDeferred},
		{"delivered", db.InventorySessionsRow{Known: true, Accepted: true}, inventoryTeardown},
		{"terminal task", db.InventorySessionsRow{Known: true, TaskTerminal: true}, inventoryTeardown},
		{"merged, task open", db.InventorySessionsRow{Known: true, Merges: []byte(`{"fleet/example":{"head":"head"}}`)}, inventoryRetained},
		{"settled bot", db.InventorySessionsRow{Known: true, Bot: true}, inventoryTeardown},
	} {
		if got := classifyInventory(c.row); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// The optional Windows projection must survive ordinary polls and rotate once per accepted
// inventory, even when a reply is lost. Legacy, invalid and non-Windows reports must not rotate it.
func TestWindowsInventoryDiagnosticRetention(t *testing.T) {
	e := openTestCoordinator(t, false)
	const windows, linux = "inventory-windows", "inventory-linux"
	headers := make(map[string]map[string]string)
	for _, host := range []string{windows, linux} {
		headers[host] = map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	}
	poll := func(host, platform string, snapshot any) any {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/hosts/poll?wait=1ms", doc{
			"hostId": host, "platform": platform, "inventoryDiagnostic": snapshot,
		}, headers[host])
		if code != 200 {
			t.Fatalf("poll = %d %v", code, reply)
		}
		return reply["inventoryDiagnosticAck"]
	}
	inventory := func(host string, wantDiagnostic bool) int64 {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/hosts/inventory", contract.HostInventoryRequest{
			Sessions: []contract.HostInventorySession{},
		}, headers[host])
		at, ok := reply["inventoryAt"].(float64)
		if code != 200 || !ok || (reply["retainDiagnostic"] == true) != wantDiagnostic {
			t.Fatalf("ordinary inventory = %d %v", code, reply)
		}
		return int64(at)
	}
	key := strings.Repeat("a", 64)
	snapshot := func(at, size int64, key string) contract.InventoryDiagnostic {
		return contract.InventoryDiagnostic{
			InventoryAt: at,
			Directories: []contract.InventoryDirectory{{Key: key, Root: contract.InventoryRootEffective, Bytes: size}},
			Sweep:       []contract.InventorySweepReceipt{{Key: key, Outcome: contract.InventorySweepOutcomeRecent}},
			Reconciled:  []contract.InventoryReconcileReceipt{},
		}
	}
	pair := func(host string) []contract.InventoryDiagnostic {
		t.Helper()
		var row struct {
			Pair []contract.InventoryDiagnostic `json:"inventoryDiagnostics"`
		}
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			r, err := q.db().HostObservationOf(q.ctx(), host)
			if err != nil {
				return err
			}
			return json.Unmarshal(r.Payload, &row)
		}); err != nil {
			t.Fatal(err)
		}
		return row.Pair
	}

	poll(windows, "win32", nil)
	poll(linux, "linux", nil)
	at := inventory(linux, false)
	if ack := poll(linux, "linux", snapshot(at, 10, key)); ack != nil || len(pair(linux)) != 0 {
		t.Fatal("non-Windows poll stored a diagnostic")
	}

	var times []int64
	for i := int64(1); i <= 3; i++ {
		at := inventory(windows, true)
		times = append(times, at)
		if ack := poll(windows, "win32", snapshot(at, i, key)); ack != float64(at) {
			t.Fatalf("acknowledged %v, want %v", ack, at)
		}
		// Resending after a lost reply must preserve the first committed sample.
		if ack := poll(windows, "win32", snapshot(at, 99, key)); ack != float64(at) {
			t.Fatalf("replay acknowledgment = %v", ack)
		}
	}
	poll(windows, "win32", snapshot(times[0], 100, key)) // a delayed copy of an evicted sample
	at = inventory(windows, true)
	if ack := poll(windows, "win32", snapshot(at, 42, "fixture/private/path")); ack != nil {
		t.Fatalf("invalid key acknowledged: %v", ack)
	}
	if ack := poll(windows, "win32", snapshot(at, -1, key)); ack != nil {
		t.Fatalf("invalid byte count acknowledged: %v", ack)
	}
	poll(windows, "win32", nil) // a legacy host still updates ordinary observations
	got := pair(windows)
	var retained []int64
	for _, sample := range got {
		retained = append(retained, sample.InventoryAt)
	}
	if !slices.Equal(retained, []int64{times[2], times[1]}) ||
		got[0].Directories[0].Bytes != 3 || got[1].Directories[0].Bytes != 2 ||
		got[0].Directories[0].Key != got[1].Directories[0].Key {
		t.Fatalf("retained comparison = %+v", got)
	}
}

// Match the task delivery and inventory paths through real PostgreSQL, including
// a historical uncommitted keep whose bytes now have a verified stored copy.
func TestInventoryAndDeliveredTeardownRetention(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "cleanup-fixture"
	h := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	// The coordinator can deploy before the executor. Closing work must
	// archive it without placing a command that the older host cannot run.
	task, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET state='completed' WHERE id=$1", task)
	lifecycleSQL(t, e, "UPDATE execution SET host_id=$2 WHERE id=$1", run, host)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return deliveredTeardown(q, task) }); err != nil {
		t.Fatal(err)
	}
	var archived, pending bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT archived_at IS NOT NULL,
		EXISTS (SELECT 1 FROM command WHERE session_id=$1 AND kind='teardown') FROM session WHERE id=$1`, sid).Scan(&archived, &pending); err != nil || !archived || pending {
		t.Fatalf("old executor: archived=%v, teardown=%v, err=%v", archived, pending, err)
	}

	reviewer := newID()
	lifecycleSQL(t, e, `INSERT INTO session(id,created_by_execution_id,payload)
		VALUES($1,$2,'{"role":"reviewer"}'::jsonb)`, reviewer, run)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return deliveredTeardown(q, task) }); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT archived_at IS NOT NULL FROM session WHERE id=$1", reviewer).Scan(&archived); err != nil || !archived {
		t.Fatalf("task-created review did not archive: %v, %v", archived, err)
	}

	if code, _ := e.callJSON(t, "POST", "/api/hosts/poll?wait=1ms", doc{"hostId": host, "platform": "linux",
		"capabilities": []string{string(contract.CapabilityWorkspaceReleaseV1)}}, h); code != 200 {
		t.Fatalf("fixture poll returned %d", code)
	}
	t.Run("artifact settlement retains workspace release fence", func(t *testing.T) {
		task, sid, run := newID(), newID(), newID()
		lifecycleTask(t, e, task, sid, run, "waiting")
		lifecycleSQL(t, e, "UPDATE task SET state='completed' WHERE id=$1", task)
		lifecycleSQL(t, e, `UPDATE execution SET host_id=$2, data='{"waitReason":"artifacts","declaredArtifacts":["result.txt"]}'
			WHERE id=$1`, run, host)
		lifecycleSQL(t, e, `INSERT INTO artifact(id,execution_id,task_id,scope,content_hash,size,name,media_type,role,state)
			VALUES ($1,$2,$3,'prod',$4,5,'result.txt','text/plain','original','stored')`,
			newID(), run, task, sha256hex([]byte("bytes")))
		if err := settleWaiting(e.ctx, e.app, run); err != nil {
			t.Fatal(err)
		}
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			pending, err := q.db().SessionReleasePending(q.ctx(), &sid)
			if err == nil && !pending {
				t.Error("settled session has no workspace release fence for promotion")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
	const store = "cleanup-store"
	lifecycleSQL(t, e, "INSERT INTO store (id,host_id,bucket,endpoint,state) VALUES ($1,$2,'fleet','http://127.0.0.1','reachable')", store, host)
	for _, tc := range []struct {
		name, state, runState  string
		busy, accepted, stored bool
	}{
		{name: "accepted", state: "completed", runState: "failed", accepted: true, stored: true},
		{name: "failed", state: "failed", runState: "failed", stored: true},
		{name: "cancelled", state: "cancelled", runState: "cancelled"},
		{name: "done", state: "completed", runState: "succeeded"},
		{name: "live-unconfirmed", state: "failed", runState: "running"},
		{name: "terminal-command-pending", state: "failed", runState: "failed", busy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, sid, run, tc.runState)
			lifecycleSQL(t, e, "UPDATE task SET state=$2::task_state,accepted_at=CASE WHEN $3 THEN now() END WHERE id=$1", task, tc.state, tc.accepted)
			lifecycleSQL(t, e, "UPDATE execution SET host_id=$2,observation='unconfirmed' WHERE id=$1", run, host)
			if tc.busy {
				lifecycleSQL(t, e, "INSERT INTO command(id,execution_id,session_id,host_id,kind,status) VALUES($1,$2,$3,$4,'stop','pending')", newID(), run, sid, host)
			}
			if tc.stored {
				art := newID()
				lifecycleSQL(t, e, "INSERT INTO artifact(id,scope,content_hash,size,media_type,name,execution_id,task_id,state) VALUES($1,'prod',$2,5,'text/plain','result.txt',$3,$4,'stored')", art, sha256hex([]byte("bytes")), run, task)
				lifecycleSQL(t, e, "INSERT INTO artifact_copy(artifact_id,store_id,state,verified_at) VALUES($1,$2,'verified',now())", art, store)
				lifecycleSQL(t, e, "INSERT INTO event(id,execution_id,session_id,type,event_seq,payload) VALUES($1,$2,$3,'teardown',99,jsonb_build_object('data',jsonb_build_object('reason','uncommitted')))", newID(), run, sid)
			}
			if tc.accepted {
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return deliveredTeardown(q, task) }); err != nil {
					t.Fatal(err)
				}
			} else {
				code, reply := e.callJSON(t, "POST", "/api/hosts/inventory", contract.HostInventoryRequest{
					RetentionTeardown: ptr(true),
					Sessions:          []contract.HostInventorySession{{Id: sid, Workspaces: []string{""}, OutputOnly: ptr(tc.stored)}},
					Disk:              &contract.HostDisk{SessionGoCacheCount: ptr(int64(0))},
				}, h)
				if code != 200 {
					t.Fatalf("inventory = %d %v", code, reply)
				}
				if tc.busy && (reply["deferred"] != float64(1) || reply["keep"] != float64(0)) {
					t.Fatalf("pending command was not deferred: %v", reply)
				}
				var physical int
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (payload->'inventory'->'closedTaskWorktrees'->>$2)::int
					FROM host_observation WHERE id=$1`, host, sid).Scan(&physical)
				if err != nil || physical != 1 {
					t.Fatalf("closed task worktree census = %d, %v", physical, err)
				}
			}
			var archived bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT archived_at IS NOT NULL FROM session WHERE id=$1", sid).Scan(&archived); err != nil {
				t.Fatal(err)
			}
			if archived != (tc.runState != "running" && !tc.busy) {
				t.Fatalf("archived = %v, run state %s, busy %v", archived, tc.runState, tc.busy)
			}
			var count int
			var payload []byte
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*), coalesce(jsonb_agg(payload->'payload'),'[]'::jsonb) FROM command WHERE session_id=$1 AND kind='teardown'", sid).Scan(&count, &payload); err != nil {
				t.Fatal(err)
			}
			if tc.runState == "running" || tc.busy {
				if count != 0 {
					t.Fatalf("queued teardown for active work: %s", payload)
				}
				return
			}
			var cmds []contract.ProjectPayload
			if err := json.Unmarshal(payload, &cmds); err != nil || count != 1 || len(cmds) != 1 {
				t.Fatalf("queued=%d payload=%s err=%v", count, payload, err)
			}
			p := cmds[0]
			if (p.OutputsStored != nil && *p.OutputsStored) != tc.stored || tc.stored && (len(p.OutputProof) != 1 || p.OutputProof[0].Sha256 != sha256hex([]byte("bytes"))) {
				t.Fatalf("retention proof = %s", payload)
			}
			if isTrue(p.DeleteBranch) != tc.accepted || !isTrue(p.RetentionTeardown) || !isTrue(p.ReleaseWorkspace) ||
				isTrue(p.DiscardSource) != (tc.state == "cancelled") || isTrue(p.KeepBranch) != (tc.state == "failed") {
				t.Fatalf("unsafe branch/grant flag = %s", payload)
			}
		})
	}
}

// The stored diagnostic's lifetime follows its owner. A publish pack can
// be needed to resume delivery even after the original execution has ended.
func TestClosedDiagnosticArtifacts(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "succeeded")
	taskless, unknown := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation)
		VALUES ($1,'agent_run','succeeded','confirmed'), ($2,'agent_run','failed','unconfirmed')`, taskless, unknown)
	for _, a := range []struct{ id, run, name, media, role string }{
		{"task-diagnostic", run, "mcp-lifecycle-test", "text/plain", "diagnostic"},
		{"settled-diagnostic", taskless, "mcp-lifecycle-test", "text/plain", "diagnostic"},
		{"unresolved-diagnostic", unknown, "mcp-lifecycle-test", "text/plain", "diagnostic"},
		{"delivery-pack", taskless, "publishing-invented.pack", projectpublisher.PackMediaType, "diagnostic"},
		{"task-delivery-pack", run, "publishing-invented-task.pack", projectpublisher.PackMediaType, "diagnostic"},
		{"result", taskless, "result.txt", "text/plain", "original"},
	} {
		lifecycleSQL(t, e, `INSERT INTO artifact(id,execution_id,scope,content_hash,size,name,media_type,role,state)
			VALUES($1,$2,'prod',$3,1,$4,$5,$6,'stored')`, a.id, a.run, sha256hex([]byte(a.id)), a.name, a.media, a.role)
	}
	check := func(want ...string) {
		t.Helper()
		ids, err := db.New(e.ownerStore.pool).ClosedDiagnosticArtifacts(e.ctx, projectpublisher.PackMediaType)
		slices.Sort(ids)
		if err != nil || !slices.Equal(ids, want) {
			t.Fatalf("closed diagnostics = %v, %v, want %v", ids, err, want)
		}
	}
	check("settled-diagnostic")
	lifecycleSQL(t, e, "UPDATE task SET state='completed' WHERE id=$1", task)
	check("settled-diagnostic", "task-diagnostic")
}

// Repeated inventories keep an output refusal visible without dispatching
// the same removal. A verified copy or confirmed absence permits a new attempt.
func TestInventoryRetriesOutputTeardownWithNewEvidence(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "output-retry-fixture"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	if code, _ := e.callJSON(t, "POST", "/api/hosts/poll?wait=1ms", doc{"hostId": host, "platform": "win32", "capabilities": []string{string(contract.CapabilityWorkspaceReleaseV1)}}, headers); code != 200 {
		t.Fatalf("fixture poll returned %d", code)
	}
	task, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "failed")
	lifecycleSQL(t, e, "UPDATE task SET state='failed' WHERE id=$1", task)
	lifecycleSQL(t, e, "UPDATE execution SET host_id=$2 WHERE id=$1", run, host)

	inventory := func(output, only *bool, want bool) {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/hosts/inventory", contract.HostInventoryRequest{
			RetentionTeardown: ptr(true),
			Sessions:          []contract.HostInventorySession{{Id: sid, Workspaces: []string{""}, Output: output, OutputOnly: only}},
		}, headers)
		queued, ok := reply["teardown"].([]any)
		if code != 200 || !ok || (len(queued) == 1) != want {
			t.Fatalf("inventory = %d %v, want teardown queued = %t", code, reply, want)
		}
	}
	refuse := func(seq int64) {
		t.Helper()
		var command string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id FROM command WHERE execution_id=$1 AND kind='teardown' AND status='pending'", run).Scan(&command); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, "UPDATE command SET status='failed' WHERE id=$1", command)
		lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,session_id,type,event_seq,payload)
			VALUES('event:' || $1 || ':' || $3 || '-' || $4::bigint, $1, $2, 'teardown', $4,
			'{"data":{"reason":"output-unverified","removed":false}}')`, run, sid, command, seq)
	}

	inventory(ptr(true), ptr(true), true)
	refuse(101)
	inventory(ptr(true), ptr(true), false)
	var kept int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT (payload #>> '{inventory,kept}')::int FROM host_observation WHERE id=$1", host).Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("retained worktree count = %d, err = %v", kept, err)
	}
	inventory(ptr(false), nil, false) // output absence could not be verified

	const store = "output-retry-store"
	art := newID()
	lifecycleSQL(t, e, "INSERT INTO store (id,host_id,bucket,endpoint,state) VALUES ($1,$2,'fleet','http://127.0.0.1','reachable')", store, host)
	lifecycleSQL(t, e, "INSERT INTO artifact(id,scope,content_hash,size,media_type,name,execution_id,task_id,state) VALUES($1,'prod',$2,5,'text/plain','result.txt',$3,$4,'stored')", art, sha256hex([]byte("bytes")), run, task)
	lifecycleSQL(t, e, "INSERT INTO artifact_copy(artifact_id,store_id,state,verified_at) VALUES($1,$2,'verified',now())", art, store)
	inventory(ptr(true), ptr(true), true)
	refuse(102) // the proven bytes may differ from the remaining local output
	inventory(ptr(true), ptr(true), false)
	inventory(ptr(false), ptr(false), true)
}

// A keep for a confirmed mismatch survives repeated inventory and delivery.
// Ambiguous legacy receipts and unavailable probes can be classified again.
func TestInventoryRetriesBranchTeardownWithFreshEvidence(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "branch-retry-fixture"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	if code, _ := e.callJSON(t, "POST", "/api/hosts/poll?wait=1ms", doc{"hostId": host, "platform": "darwin", "capabilities": []string{string(contract.CapabilityWorkspaceReleaseV1)}}, headers); code != 200 {
		t.Fatalf("fixture poll returned %d", code)
	}
	for _, reason := range []string{"worktree-branch-mismatch", "worktree-ownership-unknown", "worktree-branch-probe-failed", "worktree-branch-unknown"} {
		t.Run(reason, func(t *testing.T) {
			task, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, sid, run, "failed")
			lifecycleSQL(t, e, "UPDATE task SET state='failed' WHERE id=$1", task)
			lifecycleSQL(t, e, "UPDATE execution SET host_id=$2 WHERE id=$1", run, host)
			lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,session_id,type,event_seq,at,payload)
				VALUES($1,$2,$3,'teardown',101,to_timestamp(1),jsonb_build_object('data',jsonb_build_object('reason',$4::text,'removed',false)))`,
				newID(), run, sid, reason)

			inventory := func(branches *contract.InventoryBranchScan, want bool) {
				t.Helper()
				code, reply := e.callJSON(t, "POST", "/api/hosts/inventory", doc{"retentionTeardown": true, "sessions": []doc{{
					"id": sid, "bytes": 0, "changedAt": 1, "workspaces": []string{""}, "branches": branches,
				}}}, headers)
				queued, ok := reply["teardown"].([]any)
				if code != 200 || !ok || (len(queued) == 1) != want {
					t.Fatalf("inventory = %d %v, want teardown queued = %t", code, reply, want)
				}
			}
			if reason != "worktree-branch-mismatch" && reason != "worktree-ownership-unknown" {
				inventory(nil, true)
				return
			}
			inventory(nil, false)
			wrong := &contract.InventoryBranchScan{StartedAt: 2000, Refs: []contract.InventoryBranchRef{{Sha256: sha256hex([]byte("refs/heads/follow-up"))}}}
			inventory(wrong, false)
			inventory(wrong, false)
			var kept int
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT (payload #>> '{inventory,kept}')::int FROM host_observation WHERE id=$1", host).Scan(&kept); err != nil || kept != 1 {
				t.Fatalf("retained worktree count = %d, err = %v", kept, err)
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return deliveredTeardown(q, task) }); err != nil {
				t.Fatal(err)
			}
			correct := sha256hex([]byte("refs/heads/fleet/" + sid))
			inventory(&contract.InventoryBranchScan{StartedAt: 2000, Refs: []contract.InventoryBranchRef{{Workspace: contract.WorkspaceDirectory("other"), Sha256: correct}}}, false)
			scan := &contract.InventoryBranchScan{StartedAt: 999, Refs: []contract.InventoryBranchRef{{Sha256: correct}}}
			inventory(scan, false)
			scan.StartedAt = 2000
			inventory(scan, true)
		})
	}
}

// A later snapshot, session update, or a pull request of a fork must not make
// a previously observed same-repository merge disappear or switch projects.
func TestSessionMergeRetainedAfterDeliveryWindow(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "fleet"
	const host = "cleanup-merge-fixture"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	if code, _ := e.callJSON(t, "POST", "/api/hosts/poll?wait=1ms", doc{"hostId": host, "platform": "linux",
		"capabilities": []string{string(contract.CapabilityWorkspaceReleaseV1)}}, headers); code != 200 {
		t.Fatalf("fixture poll returned %d", code)
	}
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "failed")
	lifecycleSQL(t, e, "UPDATE task SET state='completed' WHERE id=$1", id)
	lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
	lifecycleSQL(t, e, "UPDATE execution SET host_id=$2,project_id=$3,data=$4::jsonb WHERE id=$1", run, host, project, jsonBytes(doc{
		"dispatch":          doc{"projectId": project},
		"workspaceSnapshot": doc{"projectId": project, "project": doc{}, "workingDirectory": "/invented/checkout"},
	}))
	lifecycleSQL(t, e, "INSERT INTO event(id,execution_id,session_id,type,event_seq,payload) VALUES($1,$2,$3,'teardown',99,jsonb_build_object('data',jsonb_build_object('reason','unpushed')))", newID(), run, sid)
	sha := strings.Repeat("a", 40)
	pr := deliveryMergedPR{Branch: "fleet/" + sid, HeadSHA: sha, MergedAt: "2026-11-27T12:00:00Z", ownedHead: true}
	err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := deliverySave(q, deliveryState{repos: map[string]*deliveryRepo{"fleet": {projects: []string{project}, delivered: []deliveryMergedPR{pr}}}}); err != nil {
			return err
		}
		if err := deliverySave(q, deliveryState{repos: map[string]*deliveryRepo{}}); err != nil {
			return err
		}
		s, err := sessionByID(q, sid)
		if err != nil {
			return err
		}
		return sessionPut(q, &s)
	})
	if err != nil {
		t.Fatal(err)
	}
	err = e.appStore.Read(e.ctx, nil, func(q *Request) error {
		rows, err := q.db().InventorySessions(q.ctx(), []string{sid})
		if err != nil {
			return err
		}
		var proof map[string]sessionMergeEvidence
		if err := json.Unmarshal(rows[0].Merges, &proof); err != nil {
			return err
		}
		if proof[pr.Branch].Head != sha {
			t.Fatalf("observed merge lost after delivery window: %s", rows[0].Merges)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	code, reply := e.callJSON(t, "POST", "/api/hosts/inventory", contract.HostInventoryRequest{
		RetentionTeardown: ptr(true),
		Sessions:          []contract.HostInventorySession{{Id: sid, Workspaces: []string{""}, OutputOnly: ptr(false)}},
	}, headers)
	if code != 200 {
		t.Fatalf("inventory = %d %v", code, reply)
	}
	var mergedHead string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT payload#>>'{payload,mergedHead}' FROM command WHERE session_id=$1 AND kind='teardown'", sid).Scan(&mergedHead); err != nil || mergedHead != sha {
		t.Fatalf("previous unpushed keep wasn't retried with recovered merge: %q %v", mergedHead, err)
	}

}

// A historical terminal run with its exact process close can stop blocking
// inventory. A close from a different command or a live execution cannot.
func TestInventoryUnblocksStrandedStartReceipt(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, item := range []struct {
		id, state, command, closedCommand string
	}{
		{"closed", "failed", "closed-start", "closed-start"},
		{"other", "failed", "other-start", "some-other-start"},
		{"live", "running", "live-start", "live-start"},
	} {
		lifecycleSQL(t, e, "INSERT INTO session(id,directed_by) VALUES($1,$2)", item.id, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, session_id, host_id)
			VALUES($1,'agent_run',$2,'unconfirmed',$1,'fixture-host')`, item.id, item.state)
		lifecycleSQL(t, e, `INSERT INTO command(id, kind, status, session_id, execution_id, host_id)
			VALUES($1,'start','started',$2,$2,'fixture-host')`, item.command, item.id)
		lifecycleSQL(t, e, `INSERT INTO event(id, execution_id, event_seq, type, payload)
			VALUES($1,$2,1,'process.closed','{}')`, "event:"+item.id+":"+item.closedCommand+"-1", item.id)
	}
	for range 2 {
		if err := reconcileStrandedStartReceipts(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		rows, err := q.db().InventorySessions(q.ctx(), []string{"closed", "other", "live"})
		for _, row := range rows {
			if row.Busy != (row.ID != "closed") {
				t.Errorf("%s busy = %t", row.ID, row.Busy)
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// Inventory picks the last run per (host, workspace) from a slim read of the session's runs and reads only those runs
// whole (A11): the reporting host's runs only, newest first, limited to the workspaces it still holds when given.
func TestInventoryLastRuns(t *testing.T) {
	e := openTestCoordinator(t, false)
	const a, b = "last-runs-a", "last-runs-b"
	e.registerHost(t, a)
	e.registerHost(t, b)
	task, sid, first := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, first, "succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2, data='{"dispatch":{"workspaceKey":"w1"}}' WHERE id=$1`, first, a)
	run := func(host, data string) string {
		id := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,host_id,directed_by,data)
			VALUES($1,'agent_run','succeeded','confirmed',$2,$3,NULLIF($4,''),$5,$6::jsonb)`, id, task, sid, host, testOwnerEmail, data)
		return id
	}
	w1a := run(a, `{"dispatch":{"workspaceKey":"w1"}}`)
	w2a := run(a, `{"dispatch":{"workspaceKey":"w2"}}`)
	noKeyA := run(a, `{"dispatch":{"workspaceKey":7}}`)
	run("", `{"dispatch":{"workspaceKey":"w1"}}`)
	w1b := run(b, `{"dispatch":{"workspaceKey":"w1"}}`)
	dir := contract.WorkspaceDirectory
	for _, tc := range []struct {
		name, host string
		dirs       []string
		want       []string
	}{
		{"reporting host, every workspace", a, nil, []string{noKeyA, w2a, w1a}},
		{"reporting host, held workspaces", a, []string{dir("w1")}, []string{w1a}},
		{"other host", b, nil, []string{w1b}},
		{"no host reads every host", "", []string{dir("w1")}, []string{w1b, w1a}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				runs, ids, err := inventoryLastRuns(q, sid, tc.host, tc.dirs)
				if err != nil {
					return err
				}
				if !slices.Equal(ids, tc.want) || len(runs) != len(ids) {
					t.Fatalf("last runs = %v (%d whole), want %v", ids, len(runs), tc.want)
				}
				for i, r := range runs {
					if r.ID != ids[i] || r.SessionID != sid || deref(r.HostID) == "" {
						t.Fatalf("whole run %d = %+v, want %s", i, r, ids[i])
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
