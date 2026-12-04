package main

import (
	"os"
	"path/filepath"
	"testing"

	"fleet/contract"
)

// Requirement: host_diagnose asks the host through its poll and answers the report the next poll carries, with the
// last poll and the queued runs; risk: diagnosing a host needed the owner's Mac and a blind restart (2026-11-26).
func TestHostDiagnoseThroughPoll(t *testing.T) {
	originalStateFile := pds18StateFile
	pds18StateFile = filepath.Join(t.TempDir(), "pds18-state.json")
	t.Cleanup(func() { pds18StateFile = originalStateFile })
	e := openTestCoordinator(t, false)
	secret := e.registerHost(t, "h-diag")
	host := map[string]string{"Authorization": "Bearer " + secret}
	poll := func(extra doc) map[string]any {
		body := doc{"hostId": "h-diag", "platform": "linux", "capabilities": []string{}, "stores": []any{}, "problems": []any{}, "projectRoots": []string{},
			"gitConnections": []string{}, "activeExecutions": []string{}}
		for k, v := range extra {
			body[k] = v
		}
		code, reply := e.callJSON(t, "POST", "/api/hosts/poll", body, host)
		if code != 200 {
			t.Fatalf("poll %d %v", code, reply)
		}
		return reply
	}
	poll(nil)
	var out map[string]any
	e.opInto(t, "host_diagnose", doc{"host": "h-diag", "wait": 1}, e.ownerHeaders(), &out)
	if out["fresh"] != false || out["online"] != true {
		t.Fatalf("before a report: %v", out)
	}
	if r := poll(nil); r["diagnose"] != true {
		t.Fatalf("poll did not ask for a report: %v", r)
	}
	const session = "00000000-0000-4000-8000-000000000001" // invented session ID
	code, inventory := e.callJSON(t, "POST", "/api/hosts/inventory", contract.HostInventoryRequest{
		Sessions: []contract.HostInventorySession{{Id: session, Bytes: 1, ChangedAt: 1}},
	}, host)
	at, ok := inventory["inventoryAt"].(float64)
	if code != 200 || !ok || at <= 0 {
		t.Fatalf("inventory response: %d %v", code, inventory)
	}
	var savedAt int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (payload #>> '{inventory,at}')::bigint FROM host_observation WHERE id='h-diag'`).Scan(&savedAt); err != nil || at != float64(savedAt) {
		t.Fatalf("inventory response timestamp %v and saved timestamp %v: %v", at, savedAt, err)
	}
	report := doc{"at": 1, "logTail": []string{"2026-11-26T07:39:00.000Z executor started"}, "outbox": doc{"rows": 0, "routes": []any{}},
		"outboxFailed": []any{doc{"route": "/api/hosts/artifacts/failed", "status": 404, "reason": "Unknown artifact", "at": 1}}, "transfersFailed": []any{}, "commands": []any{}}
	report["inventory"] = doc{"startedAt": 1, "inventoryAt": inventory["inventoryAt"], "response": "received",
		"candidates": []doc{{"sessionId": session, "root": "effective", "layout": "direct", "outcome": "uncommitted"}}}
	if r := poll(doc{"diagnosis": report}); r["diagnose"] == true {
		t.Fatalf("still asking after the report: %v", r)
	}
	var legacy contract.HostDiagnosisReply
	e.opInto(t, "host_diagnosis", doc{"host": "h-diag"}, e.ownerHeaders(), &legacy)
	if legacy.Report == nil || legacy.Report.FirstExecutorProbe != nil {
		t.Fatalf("legacy report should leave the probe unknown: %+v", legacy.Report)
	}
	const attempt int64 = 1796057875324000
	// Executor-supplied coordinator evidence is ignored even when its shape is valid.
	report["firstCoordinatorFailure"] = doc{"release": "1.261204.11", "attemptAt": 1796057900000, "at": 1796057930000,
		"stage": "origin-guard", "outcome": "unavailable"}
	const send = `2026-11-30T16:57:55.342Z first command poll send: host="h-diag" release="1.261130.32" executorStartedAt=1796057875324000`
	report["logTail"] = []string{send}
	report["firstExecutorProbe"] = doc{"release": "1.261130.32", "attemptAt": 1796057875000, "at": 1796057875400, "outcome": "poll-ok",
		"observedRelease": "1.261130.32", "executorStartedAt": attempt}
	if r := poll(doc{"diagnosis": report}); r["diagnose"] == true {
		t.Fatalf("still asking after the report: %v", r)
	}
	e.opInto(t, "host_diagnose", doc{"host": "h-diag", "wait": 0}, e.ownerHeaders(), &out)
	rep, _ := out["report"].(map[string]any)
	if rep == nil || len(rep["logTail"].([]any)) != 1 || len(rep["outboxFailed"].([]any)) != 1 || out["reportedAt"] == nil {
		t.Fatalf("report %v", out)
	}
	var cached map[string]any
	e.opInto(t, "host_diagnosis", doc{"host": "h-diag"}, e.ownerHeaders(), &cached)
	if cached["report"] == nil || cached["fresh"] != false {
		t.Fatalf("host_diagnosis %v", cached)
	}
	diagnosis := cached["report"].(map[string]any)["inventory"].(map[string]any)
	candidate := diagnosis["candidates"].([]any)[0].(map[string]any)
	if diagnosis["inventoryAt"] != inventory["inventoryAt"] || candidate["sessionId"] != session || candidate["outcome"] != "uncommitted" {
		t.Fatalf("uncorrelated cleanup diagnosis: %v", diagnosis)
	}
	var retained contract.HostDiagnosisReply
	e.opInto(t, "host_diagnosis", doc{"host": "h-diag"}, e.ownerHeaders(), &retained)
	if retained.Host != "h-diag" || retained.Report == nil || len(retained.Report.LogTail) != 1 || retained.Report.LogTail[0] != send {
		t.Fatalf("retained report: %+v", retained)
	}
	probe := retained.Report.FirstExecutorProbe
	if retained.Report.FirstCoordinatorFailure != nil || probe == nil || probe.Release != "1.261130.32" || probe.Outcome != "poll-ok" || probe.ExecutorStartedAt == nil || *probe.ExecutorStartedAt != attempt {
		t.Fatalf("uncorrelated remote probe: %+v", probe)
	}
	// The PDS18 report takes its probe from the executor part of the local updater state.
	state := `{"hostId":"h-diag","coordinator":{"firstCoordinatorFailure":{"release":"1.261204.12","attemptAt":1796057900000,"at":1796057930000,"stage":"gateway-health","outcome":"http-status","status":502,"raw":"invented-secret"}},"executor":{"firstExecutorProbe":{"release":"1.261130.33","attemptAt":1796057900000,"at":1796057930000,"outcome":"signal-version-mismatch","observedRelease":"1.261130.32"}}}`
	if err := os.WriteFile(pds18StateFile, []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	delete(report, "firstExecutorProbe")
	poll(doc{"diagnosis": report})
	var pds18 contract.HostDiagnosisReply
	e.opInto(t, "host_diagnosis", doc{"host": "h-diag"}, e.ownerHeaders(), &pds18)
	if pds18.Report == nil {
		t.Fatalf("PDS18 diagnosis missing: %+v", pds18)
	}
	probe = pds18.Report.FirstExecutorProbe
	if probe == nil || probe.Release != "1.261130.33" || deref(probe.ObservedRelease) != "1.261130.32" ||
		probe.Outcome != "signal-version-mismatch" || probe.ExecutorStartedAt != nil {
		t.Fatalf("PDS18 should retain the unavailable attempt separately from the observed release: %+v", probe)
	}
	failure := pds18.Report.FirstCoordinatorFailure
	if failure == nil || failure.Release != "1.261204.12" || failure.AttemptAt != 1796057900000 ||
		failure.Stage != "gateway-health" || failure.Outcome != "http-status" || failure.Status == nil || *failure.Status != 502 {
		t.Fatalf("coordinator failure must come from matching local state: %+v", failure)
	}
	var changes int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM change WHERE kind='host' AND id='h-diag' AND host_id='h-diag'`).Scan(&changes); err != nil || changes == 0 {
		t.Fatalf("a stored report emits no host change (%d, %v)", changes, err)
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/host_diagnose", doc{"host": "nope", "wait": 0}, e.ownerHeaders()); code != 404 {
		t.Fatalf("unknown host %d", code)
	}
}
