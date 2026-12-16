package main

import (
	"strings"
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

// Requirement: a path under a ready files grant of the task's project lives on the project's server, not on an executor
// host, so it never refuses placement; a path no grant covers still does (T-FLT-1146). The grant rows are shaped as
// production stores project dam's: scope.paths holds the server's folder.
func TestPlacementIgnoresPathUnderFilesGrant(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	const director, project, host = "agents@trial.test", "desiign", "grant-path-host"
	token := e.registerHost(t, host)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ('fleet-secondary','fleet-secondary','codex',$1,'all',$2)`, testOwnerEmail,
		jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": "invented-" + host, "readiness": "ready"}}}))
	lifecycleSQL(t, e, `INSERT INTO access_server (id, address) VALUES ('pds9', '10.0.0.9')`)
	lifecycleSQL(t, e, `INSERT INTO access_grant (id, project_id, server_id, kind, level, state, request_id, asked_by, payload) VALUES
	 ('grant:uploads', 'desiign', 'pds9', 'files', 'read', 'ready', 'grant:uploads', 'agent:worker',
	  '{"error": "", "scope": {"paths": ["/home/revilio/revilio.com/web/uploads"]}, "reason": "r", "connection": "desiign-files"}'),
	 ('grant:logs', 'desiign', 'pds9', 'files', 'read', 'ready', 'grant:logs', 'agent:worker',
	  '{"error": "", "scope": {"paths": ["/home/revilio/revilio.com/runtime/logs"]}, "reason": "r", "connection": "desiign-pds9-files"}')`)
	if code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), ProjectRoots: []string{project},
		HostPaths:    []string{"/home/fleet-agent"},
		Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
	}, map[string]string{"Authorization": "Bearer " + token}); code != 200 {
		t.Fatalf("poll: %d %v", code, reply)
	}
	asDirector := e.ownerHeaders()
	asDirector["X-Fleet-Person"] = director
	start := func(id, text string) string {
		t.Helper()
		var started contract.SessionStartReply
		e.opInto(t, "session_start", doc{"projectId": project, "profileId": "codex-researcher", "requestId": id, "text": text}, asDirector, &started)
		run, _ := jsonText(started.ExecutionId)
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
		return run
	}
	refused := start("ungranted-path", "Read /home/revilio/revilio.com/config/main.php.")
	var placed, detail string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,''), coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, refused).Scan(&placed, &detail); err != nil ||
		placed != "" || !strings.Contains(detail, "The task names /home/revilio/revilio.com/config/main.php") {
		t.Fatalf("ungranted path: placed on %q, wait %q (%v); want refused with the host-path reason", placed, detail, err)
	}
	granted := start("granted-path", "Count GET /api/message in /home/revilio/revilio.com/runtime/logs/jobs.log.3 and open /home/revilio/revilio.com/web/uploads/100/Screenshot_9.jpg.")
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,'') FROM execution WHERE id=$1`, granted).Scan(&placed); err != nil || placed != host {
		t.Fatalf("granted paths: run placed on %q (%v), want %q", placed, err, host)
	}
}
