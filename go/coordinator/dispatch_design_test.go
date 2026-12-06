package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

// T-FLT-576: retain one writer turn without presenting an active preparation or reserving
// a slot before the current design evidence and host placement are both available.
func TestDispatchRetainsDesignWaitUntilSelectionAndPlacement(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const project, host = "fleet", "design-writer-host"
	var p projectWriteResult
	e.opInto(t, "project_create", doc{"id": project, "requestId": "dispatch-design-project", "content": doc{
		"settings": doc{"id": project, "name": "Fleet", "repos": []doc{{"id": "main", "remote": "https://" + fleetDesignRepository + ".git"}},
			"contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented dispatch design fixture."}},
	}}, h, &p)
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Design-gated writer",
		"completionRequirements": doc{"visualImpact": "visual"}}, h, &task)
	body := doc{"requestId": "design-writer", "projectId": project, "taskId": task.Id, "profileId": "coding-worker", "text": "Implement the selected design."}
	var start contract.SessionStartReply
	e.opInto(t, "session_start", body, h, &start)
	dispatch := func() {
		t.Helper()
		if err := e.app.dispatchPass(e.ctx, true); err != nil {
			t.Fatal(err)
		}
	}
	read := func(wantState, wantDetail, wantHost string, wantCommands, wantSlots int) string {
		t.Helper()
		var id, state, detail, assigned string
		var turns, starts, slots, messages int
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id,state,coalesce(data->>'waitDetail',''),coalesce(host_id,''),
		 (SELECT count(*) FROM execution WHERE session_id=$1 AND kind='agent_run'),
		 (SELECT count(*) FROM command WHERE execution_id=execution.id AND kind='start'),
		 (SELECT count(*) FROM execution WHERE host_id IS NOT NULL AND state IN ('preparing','running') AND kind='agent_run'),
		 (SELECT count(*) FROM message WHERE execution_id=execution.id AND text=$2)
		 FROM execution WHERE session_id=$1 AND kind='agent_run' ORDER BY seq LIMIT 1`, start.SessionId, body["text"]).
			Scan(&id, &state, &detail, &assigned, &turns, &starts, &slots, &messages)
		if err != nil || state != wantState || !strings.Contains(detail, wantDetail) || assigned != wantHost ||
			turns != 1 || starts != wantCommands || slots != wantSlots || messages != 1 {
			t.Errorf("retained turn %s: state=%s detail=%q host=%q turns=%d starts=%d slots=%d messages=%d (%v)",
				id, state, detail, assigned, turns, starts, slots, messages, err)
		}
		if _, s := e.callJSON(t, "POST", "/api/ops/session_get", doc{"sessionId": start.SessionId}, h); s["state"] != wantState {
			t.Errorf("session status=%v want %s", s["state"], wantState)
		}
		var status contract.ExecutionStatusReply
		e.opInto(t, "execution_status", doc{"executionId": id}, h, &status)
		if status.State != wantState || !strings.Contains(deref(status.Reason), wantDetail) {
			t.Errorf("execution status=%s reason=%q, want %s and %q", status.State, deref(status.Reason), wantState, wantDetail)
		}
		return id
	}

	original := read("waiting", "first sealed design offer", "", 0, 0)
	dispatch()
	e.opInto(t, "session_start", body, h, &start)
	dispatch()
	read("waiting", "first sealed design offer", "", 0, 0)

	offer := newID()
	lifecycleSQL(t, e, `INSERT INTO question (id,kind,project_id,task_id,text,asked_by,addressed_to,data)
	 VALUES ($1,'operator_decision','fleet',$2,'Choose the draft','execution:designer',$3,
	 '{"productChoice":{"unsealedArtifacts":{"A":[]}}}')`, offer, task.Id, testOwnerEmail)
	dispatch()
	read("waiting", "Fleet owner's design selection", "", 0, 0)
	lifecycleSQL(t, e, "UPDATE question SET state='withdrawn' WHERE id=$1", offer)

	artifact := newID()
	lifecycleSQL(t, e, `INSERT INTO artifact (id,project_id,scope,content_hash,size,media_type,name,task_id,state)
	 VALUES ($1,'fleet','prod',$2,9,'text/html','draft.html',$3,'stored')`, artifact, strings.Repeat("a", 64), task.Id)
	var selection contract.DesignUnsealedSelectReply
	e.opInto(t, "design_unsealed_select", contract.DesignUnsealedSelectRequest{TaskId: task.Id, ArtifactIds: []string{artifact}}, h, &selection)
	dispatch()
	read("waiting", "No compatible host and subscription", "", 0, 0)

	lifecycleSQL(t, e, "UPDATE artifact SET content_hash=$2 WHERE id=$1", artifact, strings.Repeat("b", 64))
	secret := e.registerHost(t, host)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ('design-writer','design-writer','codex',$1,'all',$2)`, testOwnerEmail,
		jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": "design-writer-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}}}))
	code, poll := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{"codex", string(contract.CapabilityStartAccessV1)},
	}, map[string]string{"Authorization": "Bearer " + secret})
	if code != 200 {
		t.Fatalf("poll: %d %v", code, poll)
	}
	dispatch()
	read("waiting", "Selected design evidence has changed", "", 0, 0)
	lifecycleSQL(t, e, "UPDATE artifact SET content_hash=$2 WHERE id=$1", artifact, strings.Repeat("a", 64))
	dispatch()
	dispatch()
	if admitted := read("preparing", "", host, 1, 1); admitted != original {
		t.Fatalf("admitted turn %q differs from retained turn %q", admitted, original)
	}
	var writer string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->>'designBuildExecution' FROM question WHERE id=$1`,
		selection.QuestionId).Scan(&writer); err != nil || writer != original {
		t.Fatalf("selection admitted %q, want retained turn %q (%v)", writer, original, err)
	}
}
