package main

import (
	"testing"

	"fleet/contract"
)

// Requirement: a task naming a host-only path is placed on a host that observed the path (T-FLT-1088).
func TestPlacementChecksNamedPathOnHost(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	const director, project = "agents@trial.test", "desiign"
	hosts := []string{"path-host-a", "path-host-b"}
	tokens := map[string]string{}
	binding := []doc{}
	poll := func(host string, paths []string) {
		t.Helper()
		if code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), ProjectRoots: []string{project}, HostPaths: paths,
			Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
		}, map[string]string{"Authorization": "Bearer " + tokens[host]}); code != 200 {
			t.Fatalf("poll %s: %d %v", host, code, reply)
		}
	}
	for _, h := range hosts {
		tokens[h] = e.registerHost(t, h)
		binding = append(binding, doc{"hostId": h, "binding": "invented-" + h, "readiness": "ready"})
	}
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ('fleet-secondary','fleet-secondary','codex',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{"bindings": binding}))
	poll(hosts[0], []string{"/home/fleet-agent", "/home/fleet-agent/else"})
	poll(hosts[1], []string{"/home/fleet-agent", "/home/fleet-agent/cbz-admin-parity-reference"})
	asDirector := e.ownerHeaders()
	asDirector["X-Fleet-Person"] = director
	var started contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": project, "profileId": "codex-researcher", "requestId": "named-path",
		"text": "Compare with\n/home/fleet-agent/cbz-admin-parity-reference/report.csv."}, asDirector, &started)
	run, _ := jsonText(started.ExecutionId)
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var placed string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,'') FROM execution WHERE id=$1`, run).Scan(&placed); err != nil || placed != hosts[1] {
		t.Fatalf("run placed on %q (%v), want %q, the host that has the folder", placed, err, hosts[1])
	}
}
