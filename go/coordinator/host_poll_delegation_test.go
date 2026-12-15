package main

import (
	"testing"

	"fleet/contract"
)

// Requirement: a teardown of an ended delegated child goes out without delegated inputs (FLEET-COORDINATOR-65). Risk:
// the delegation gate fails every poll for a child with no delegation record, so its workspace is never cleaned.
func TestTeardownOfEndedDelegatedChildIsHandedOut(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	for _, replan := range []bool{true, false} {
		_, sid, parent := seedWriterTask(t, e, "Delegated child teardown", "The child's workspace is cleaned.")
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1`, parent)
		child, command := newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, session_id, host_id, parent_execution_id, data, ended_at)
			VALUES ($1, 'agent_run', 'succeeded', 'confirmed', 'fleet', $2, $3, $4, jsonb_build_object('parentExecutionId', $4::text, 'reviewReplan', $5::boolean), now())`,
			child, sid, host, parent, replan)
		lifecycleSQL(t, e, `INSERT INTO command(id, execution_id, session_id, host_id, kind, status, payload)
			VALUES ($1, $2, $3, $4, 'teardown', 'pending', '{"payload":{}}')`, command, child, sid, host)
		code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path+"?wait=1ms", contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{"codex"},
		}, headers)
		if code != 200 {
			t.Fatalf("poll returned %d: %v", code, reply)
		}
		handed := false
		commands, _ := reply["commands"].([]any)
		for _, c := range commands {
			m, _ := c.(map[string]any)
			handed = handed || m["id"] == command && m["kind"] == "teardown"
		}
		if !handed {
			t.Fatalf("review replan %t: teardown not handed out: %v", replan, reply)
		}
	}
}

func TestDelegationGated(t *testing.T) {
	for _, c := range []struct {
		kind    string
		ev      pollExecutionView
		capture bool
		want    bool
	}{
		{"start", pollExecutionView{State: "preparing"}, false, true},
		{"steer", pollExecutionView{State: "running"}, false, true},
		{"script", pollExecutionView{State: "running"}, false, true},
		{"start", pollExecutionView{State: "preparing", ReviewReplan: true}, false, false},
		{"teardown", pollExecutionView{State: "running"}, false, false},
		{"teardown", pollExecutionView{State: "succeeded"}, false, false},
		{"teardown", pollExecutionView{State: "succeeded", ReviewReplan: true}, false, false},
		{"stop", pollExecutionView{State: "running"}, false, false},
		{"script", pollExecutionView{State: "running"}, true, false},
		{"script", pollExecutionView{State: "cancelled"}, false, false},
		{"start", pollExecutionView{State: "cancelled"}, false, true},
		{"input", pollExecutionView{State: "failed"}, false, true},
	} {
		if got := delegationGated(c.kind, c.ev, c.capture); got != c.want {
			t.Errorf("%s %+v capture=%t: %t, want %t", c.kind, c.ev, c.capture, got, c.want)
		}
	}
}
