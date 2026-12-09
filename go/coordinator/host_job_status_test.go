package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"fleet/contract"
)

// Requirement: a host job has no session (fleet-conversations.md, migration step 2), and its status still reads.
// Risk: execution_status resumes the run's session and answers 400 "Expected sessionId" for every readiness check
// (prod 2026-11-26, after release 2).
func TestSessionlessHostJobStatus(t *testing.T) {
	e := openTestCoordinator(t, false)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		for _, id := range []string{"caller-session", "other-session"} {
			if err := sessionPut(q, &agentSession{ID: id}); err != nil {
				return err
			}
		}
		h := "h1"
		for _, x := range []agentExecution{
			{ID: "caller-run", ExecutionID: "caller-run", SessionID: "caller-session", State: "running", CreatedAt: nowMs()},
			{ID: "rx", ExecutionID: "rx", HostID: &h, ReadinessOfSessionID: "caller-session", State: "preparing", CreatedAt: nowMs(), Actor: "program-worker"},
		} {
			if err := executionPut(q, &x); err != nil {
				return err
			}
		}
		bound, err := agentBoundArguments(q, "execution_status", map[string]json.RawMessage{"executionId": jsonBytes("rx")}, "caller-run")
		if err != nil {
			return err
		}
		id, _ := jsonText(bound["executionId"])
		rep, err := executionStatus(q, &contract.ExecutionStatusRequest{ExecutionId: id})
		if err != nil {
			return err
		}
		if rep.ExecutionId != "rx" || rep.SessionId != nil {
			t.Fatalf("expected the sessionless readiness job, got %+v", rep)
		}
		for _, tc := range []struct {
			session string
			code    int
			hint    string
		}{
			{"rx", 404, "pass executionId"},
			{"other-session", 403, "executions_list"},
		} {
			_, err := agentBoundArguments(q, "execution_status", map[string]json.RawMessage{"sessionId": jsonBytes(tc.session)}, "caller-run")
			var httpErr *HTTPError
			if !errors.As(err, &httpErr) || httpErr.Code != tc.code || !strings.Contains(httpErr.Msg, tc.hint) {
				t.Errorf("sessionId %q: expected HTTP %d with %q, got %v", tc.session, tc.code, tc.hint, err)
			}
		}
		const project = "desiign"
		for _, sid := range []string{"caller-session", "other-session"} {
			if err := sessionPut(q, &agentSession{ID: sid, ProjectID: project}); err != nil {
				return err
			}
		}
		for _, run := range []agentExecution{
			{ID: "caller-run", SessionID: "caller-session", ProjectID: project, State: "running", CreatedAt: nowMs()},
			{ID: "other-run", SessionID: "other-session", ProjectID: project, State: "running", CreatedAt: nowMs()},
		} {
			if err := executionPut(q, &run); err != nil {
				return err
			}
		}
		q.person = q.peopleSnapshot().person("member@trial.test")
		bound, err = agentBoundArguments(q, "execution_status", map[string]json.RawMessage{"sessionId": jsonBytes("other-session")}, "caller-run")
		if err != nil {
			return err
		}
		if id, _ := jsonText(bound["executionId"]); id != "other-run" {
			t.Fatalf("project session status resolved to %q", id)
		}
		return rep.Validate()
	}); err != nil {
		t.Fatal(err)
	}
}
