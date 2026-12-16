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
	// Placement moves a continuation off its home at once only while the host's last poll carries a failed probe
	// (placeContinuation). A poll without one (restart, new CLI version or login, invalidated proof) is not a refusal.
	refused := func(want bool) {
		t.Helper()
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			k, err := loadDispatchContext(q, q.ctx())
			if err == nil && k.sandboxRefused[host] != want {
				t.Fatalf("placement reads sandbox refused = %v, want %v", !want, want)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	refused(false)
	failed := &contract.AntigravitySandboxProbe{CheckedAt: ptr(int64(1)), Ok: ptr(false), Detail: ptr("fatal: gitfile does not point to a valid repository")}
	poll(failed)
	check("open", 1)
	refused(true)
	poll(nil)
	refused(false)
	poll(failed)
	check("open", 1)
	refused(true)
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
	poll(&contract.AntigravitySandboxProbe{CheckedAt: ptr(int64(2)), Ok: ptr(true)}, string(contract.CapabilityAntigravitySandboxWriteV1))
	handedOut(true)
	check("closed", 1)
	refused(false)
}

// The executor's heartbeat poll (?report=1) drops its reply, so it hands nothing out: a pending start stays
// unhanded until the command loop's own poll (fleet-system-management.md#hosts).
func TestReportOnlyPollHandsOutNothing(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "report-only"
	secret := e.registerHost(t, host)
	headers := map[string]string{"Authorization": "Bearer " + secret}
	probe := &contract.AntigravitySandboxProbe{CheckedAt: ptr(int64(2)), Ok: ptr(true)}
	poll := func(path string) map[string]any {
		t.Helper()
		request := contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux,
			Capabilities: []string{string(contract.CapabilityAntigravitySandboxWriteV1)}, Stores: []contract.StoreReport{}, Problems: []contract.EdgeProblem{},
			ProjectRoots: []string{}, GitConnections: []string{}, ActiveExecutions: []string{}, AntigravitySandboxProbe: probe,
		}
		code, reply := e.callJSON(t, "POST", path, request, headers)
		if code != 200 {
			t.Fatalf("poll %d: %v", code, reply)
		}
		return reply
	}
	poll("/api/hosts/poll")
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
	if r := poll("/api/hosts/poll?report=1"); r["commands"] != nil && len(r["commands"].([]any)) != 0 {
		t.Fatalf("report-only poll carried commands: %v", r["commands"])
	}
	handedOut(false)
	if r := poll("/api/hosts/poll"); r["commands"] == nil || len(r["commands"].([]any)) != 1 {
		t.Fatalf("command loop poll commands = %v, want the start", r["commands"])
	}
	handedOut(true)
}
