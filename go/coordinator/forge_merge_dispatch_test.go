package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// A role denial can arrive from project_readiness before the first task turn.
// The dispatcher retains the queued turn, and a fresh positive observation
// removes the hold without creating another attempt.
func TestDispatchWaitsForForgeMergeReadiness(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, host, remote = "forge-readiness-fixture", "forge-fixture-host", "https://gitlab.example.test/group/repo"
	h := e.ownerHeaders()
	e.app.hostID = host
	token := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	poll := func() {
		t.Helper()
		status, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), Capabilities: []string{
				string(contract.CapabilityStartAccessV1),
				contract.PublishingHostCapability("gitlab", "gitlab.example.test", "group/repo"),
			},
		}, token)
		if status != 200 {
			t.Fatalf("host poll: %d %s", status, body)
		}
	}
	poll()
	var created projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "forge-readiness-project", "id": project, "content": doc{
		"settings": doc{"id": project, "name": "Merge readiness fixture", "contextFiles": []string{"rules.md"},
			"repos":        []doc{{"id": "main", "remote": remote, "forge": "gitlab", "defaultBranch": "main"}},
			"environments": []doc{{"hostId": host, "checkoutPath": "/tmp/invented"}},
			"execution":    doc{"forge": true}, "integration": doc{"mode": "pr", "autoMerge": true},
			"roles": doc{"worker": "coding-worker"}, "subscriptions": []string{"codex-fixture"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented readiness fixture."}},
	}}, h, &created)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ('codex-fixture','codex-fixture','codex',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{"bindings": []doc{{
		"hostId": host, "binding": "codex-fixture-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"},
	}}}))
	observe := func(state contract.CheckStatus, reason string) {
		t.Helper()
		var r contract.ProjectReadinessReply
		e.opInto(t, "project_readiness", doc{"projectId": project}, h, &r)
		if len(r.Hosts) != 1 || deref(r.Hosts[0].ExecutionId) == "" {
			t.Fatalf("expected a host readiness job: %+v", r)
		}
		id := deref(r.Hosts[0].ExecutionId)
		poll()
		// Use the same authenticated readiness event the executor sends.
		var command string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM command WHERE execution_id=$1 AND kind='readiness'`, id).Scan(&command); err != nil {
			t.Fatal(err)
		}
		data := contract.Readiness{HostId: host, Ok: state == contract.CheckStatusOk, Checks: []contract.ReadinessCheck{{
			Check: "forge-merge", Target: contract.ForgeMergeTarget(remote, "main"), Status: state, Reason: &reason,
		}}}
		status, body := e.callJSON(t, "POST", contract.RouteEvents.Path, contract.HostEvents{HostId: host, ExecutionId: id,
			Events: []contract.HostEvent{{Id: command + "-0", Type: string(contract.FleetEventTypeReadiness), Timestamp: nowMs(), Data: jsonBytes(data)}},
		}, token)
		if status != 200 {
			t.Fatalf("readiness event: %d %s", status, body)
		}
		terminal := contract.ReceiptStatusFailed
		if data.Ok {
			terminal = contract.ReceiptStatusCompleted
		}
		status, body = e.callJSON(t, "POST", contract.RouteReceipts.Path, contract.Receipt{
			HostId: host, ExecutionId: id, CommandId: command, Status: terminal,
		}, token)
		if status != 200 {
			t.Fatalf("readiness receipt: %d %s", status, body)
		}
	}
	var session contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": project, "requestId": "forge-readiness-start", "text": "Invented work.",
		"profileId": "coding-worker", "hostId": host}, h, &session)
	id, _ := jsonText(session.ExecutionId)
	check := func(want int, detail string) {
		t.Helper()
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
		var count int
		var wait string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start'),
			coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, id).Scan(&count, &wait); err != nil {
			t.Fatal(err)
		}
		if count != want || !strings.Contains(wait, detail) {
			t.Fatalf("got %d start commands and wait %q, want %d and %q", count, wait, want, detail)
		}
	}
	// A stale defect flag from an earlier wait does not survive the merge-probe wait.
	lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"placementDefect":true}' WHERE id=$1`, id)
	check(0, "Waiting for forge merge permission check")
	var stale bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((data->>'placementDefect')::boolean,false) FROM execution WHERE id=$1`, id).Scan(&stale); err != nil || stale {
		t.Fatalf("merge-probe wait kept the defect flag: %v %v", stale, err)
	}
	var probes int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command WHERE project_id=$1 AND kind='readiness'`, project).Scan(&probes); err != nil || probes != 1 {
		t.Fatalf("expected one initial readiness probe, got %d: %v", probes, err)
	}
	observe(contract.CheckStatusFailed, contract.ForgePermissionDenied+": actor has Developer (30), requires Maintainer (40)")
	check(0, contract.ForgePermissionDenied)
	observe(contract.CheckStatusUnknown, "unknown: credential permissions unavailable")
	check(0, contract.ForgePermissionDenied)
	observe(contract.CheckStatusOk, "allowed: actor has Maintainer (40)")

	// An open forge defect Problem whose resource now passes. balance_view ranks
	// the same candidates inside a read-only transaction: it must answer without
	// closing the Problem and keep the observation for the write-side pass.
	producer := NewPlacementDefectProducer(time.Minute)
	e.app.defectProducer = producer
	seen := time.Now().UTC()
	producer.Observe(seen, "forge", RefusalForgePermissionDenied, "Forge merge permission denied", project)
	defect := producer.Observe(seen.Add(time.Minute), "forge", RefusalForgePermissionDenied, "Forge merge permission denied", project)
	if defect == nil {
		t.Fatal("expected the forge defect to open")
	}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return problemRaise(q, "placement-defect", *defect)
	}); err != nil {
		t.Fatal(err)
	}
	producer.MarkOpened(defect.Cause, defect.ProjectID)
	problemOpen := func() bool {
		t.Helper()
		var open bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS(SELECT 1 FROM problem WHERE cause=$1 AND state='open')`, defect.Cause).Scan(&open); err != nil {
			t.Fatal(err)
		}
		return open
	}
	if !problemOpen() {
		t.Fatal("forge defect Problem was not raised")
	}
	var balance contract.BalanceViewReply
	e.opInto(t, "balance_view", doc{}, h, &balance)
	if !problemOpen() || !slices.Equal(producer.OpenedCauses("forge"), []string{defect.Cause}) {
		t.Fatalf("balance_view changed the defect: open %v, observed %v", problemOpen(), producer.OpenedCauses("forge"))
	}
	check(1, "")
	if problemOpen() || len(producer.OpenedCauses("forge")) != 0 {
		t.Fatalf("the write-side pass left the defect: open %v, observed %v", problemOpen(), producer.OpenedCauses("forge"))
	}
}
