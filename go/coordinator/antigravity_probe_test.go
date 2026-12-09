package main

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"fleet/contract"
)

// A reported probe failure opens one Problem even without a placement request.
// An omitted report or repeated heartbeat must not clear it or count again.
func TestAntigravitySandboxProbeProblemThroughPoll(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "sandbox-probe"
	const cause = "host:" + host + ":antigravity-sandbox-write"
	secret := e.registerHost(t, host)
	headers := map[string]string{"Authorization": "Bearer " + secret}
	poll := func(probe *contract.AntigravitySandboxProbe, caps ...string) {
		t.Helper()
		request := contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux,
			Capabilities: append([]string{}, caps...), Stores: []contract.StoreReport{}, Problems: []contract.EdgeProblem{},
			ProjectRoots: []string{}, GitConnections: []string{}, ActiveExecutions: []string{},
			AntigravitySandboxProbe: probe,
		}
		code, reply := e.callJSON(t, "POST", "/api/hosts/poll", request, headers)
		if code != 200 {
			t.Fatalf("poll %d: %v", code, reply)
		}
	}
	check := func(state string, count int) {
		t.Helper()
		var gotState sql.NullString
		var gotCount int
		var text string
		err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state, count, text FROM problem WHERE cause=$1", cause).Scan(&gotState, &gotCount, &text)
		if err != nil || gotState.String != state || gotCount != count || !strings.Contains(text, "fatal: gitfile") {
			t.Fatalf("problem = (%v, %d, %q, %v), want %q and %d", gotState, gotCount, text, err, state, count)
		}
	}
	failed := &contract.AntigravitySandboxProbe{CheckedAt: 1, Detail: ptr("fatal: gitfile does not point to a valid repository")}
	poll(failed)
	check("open", 1)
	poll(nil)
	poll(failed)
	check("open", 1)
	// A start already queued before proof was invalidated also stays pending.
	runID, commandID := newID(), newID()
	if err := e.app.store.Write(e.ctx, nil, []string{"host:" + host}, func(q *Request) error {
		const project = "specq"
		if err := executionWrite(q, &agentExecution{ID: runID, ProjectID: project, HostID: ptr(host), State: "preparing",
			Actor: "program-worker", CreatedAt: nowMs()}); err != nil {
			return err
		}
		payload := contract.StartPayload{ProjectId: ptr(project), Harness: ptr("antigravity"),
			AgentConfig: map[string]json.RawMessage{"settings": json.RawMessage(`{"mode":"accept-edits","sandbox":true}`)}}
		return commandPut(q, &agentCommand{ID: commandID, ExecutionID: runID, ProjectID: project, HostID: host, Kind: "start",
			Status: "pending", HandedOut: new(bool), Payload: jsonBytes(payload)})
	}); err != nil {
		t.Fatal(err)
	}
	handedOut := func(want bool) {
		t.Helper()
		var got bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT handed_out FROM command WHERE id=$1", commandID).Scan(&got); err != nil || got != want {
			t.Fatalf("start handed_out = %v, want %v: %v", got, want, err)
		}
	}
	poll(nil)
	handedOut(false)
	poll(&contract.AntigravitySandboxProbe{CheckedAt: 2, Ok: true}, string(contract.CapabilityAntigravitySandboxWriteV1))
	handedOut(true)
	check("closed", 1)
}
