package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

	"fleet/contract"
	"fleet/obs"
)

func TestMachineReviewStartGrant(t *testing.T) {
	machine := &Person{Roles: []string{"operator"}, MachineProjects: []string{"fleet"}}
	for _, tc := range []struct {
		name, agent, args string
		projectAgent      bool
		want              int
	}{
		{"bound review", "execution:worker-run", `"preset":"review","reviewer":"auto","access":"read","branch":false`, true, 0},
		{"review defaults", "execution:worker-run", `"preset":"review"`, true, 0},
		{"direct machine", "", `"preset":"review"`, false, 400},
		{"different caller", "execution:other-run", `"preset":"review"`, false, 400},
		{"taskless write", "execution:worker-run", `"preset":"fix","access":"write","branch":true`, false, 400},
		{"task-bound call retains restrictions", "execution:worker-run", `"preset":"fix","taskId":"worker-task"`, false, 403},
		{"alternate host", "execution:worker-run", `"preset":"review","hostId":"other-host"`, true, 403},
		{"expanded focus", "execution:worker-run", `"preset":"review","projects":["other-project"]`, true, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &Request{person: machine, agent: tc.agent, body: json.RawMessage(
				`{"projectId":"fleet","callerSessionId":"worker-session","callerExecutionId":"worker-run",` + tc.args + `}`)}
			if tc.projectAgent {
				q.agentRunProject = "fleet"
			}
			err := machineGrantOp(q, "session_start")
			var denied *HTTPError
			if tc.want == 0 && err != nil || tc.want != 0 && (!errors.As(err, &denied) || denied.Code != tc.want) {
				t.Fatalf("session_start grant = %v, want status %d", err, tc.want)
			}
		})
	}
}

func TestMachineReviewStartProfile(t *testing.T) {
	q := &Request{person: &Person{Roles: []string{"operator"}, MachineProjects: []string{"fleet"}}}
	settings := agentView[rawObject](doc{"roles": doc{"reviewer": claudeReviewProfile, "worker": "coding-worker"}})
	review := &preset{ID: "review", Role: "reviewer", Access: "read"}
	chooser := &contract.SessionStartRequest{Reviewer: ptr(reviewAuto)}
	for _, tc := range []struct {
		name, role, profile string
		pre                 *preset
		request             *contract.SessionStartRequest
		review, allowed     bool
	}{
		{"configured reviewer with picker", "reviewer", claudeReviewProfile, review, chooser, true, true},
		{"unmapped reviewer", "reviewer", codexReviewProfile, review, chooser, true, false},
		{"mapped worker override", "worker", "coding-worker", review, chooser, true, false},
		{"explicit profile override", "reviewer", claudeReviewProfile, review, &contract.SessionStartRequest{ProfileId: ptr(claudeReviewProfile)}, true, false},
		{"task conversation with picker", "reviewer", claudeReviewProfile, nil, chooser, false, false},
		{"task conversation with unmapped profile", "worker", "unmapped", nil, &contract.SessionStartRequest{}, false, false},
		{"task conversation with mapped profile", "worker", "coding-worker", nil, &contract.SessionStartRequest{}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := machineRequestProfile(q, settings, tc.role, tc.profile, tc.pre, tc.request, tc.review)
			var denied *HTTPError
			if tc.allowed && err != nil || !tc.allowed && (!errors.As(err, &denied) || denied.Code != 403) {
				t.Fatalf("session_start profile = %v, allowed = %t", err, tc.allowed)
			}
		})
	}
}

// The refusal must carry the proved execution's caller dimensions without labelling an admitted task call.
func TestMachineToolRefusalSpan(t *testing.T) {
	ctx, span := obs.Start(context.Background(), "agent-tools", obs.KindServer)
	q := &Request{
		r:      httptest.NewRequest("POST", contract.RouteAgentTools.Path, nil).WithContext(ctx),
		person: &Person{Roles: []string{"operator"}, MachineProjects: []string{"fleet"}},
		agent:  "execution:invented-run",
	}
	bindToolHTTPSpan(q, "invented-run", "fleet", "queue_list")
	bindToolCallerSpan(q, "invented-task", "worker")
	q.agentRunProject = "fleet"
	if err := machineGrantOp(q, "queue_list"); err != nil || span.Attrs["fleet.authorization_refusal"] != "" {
		t.Fatalf("task call mislabeled as refused: %v, %v", err, span.Attrs)
	}
	q.agentRunProject = ""
	if err := machineGrantOp(q, "queue_list"); err == nil ||
		span.Attrs["fleet.authorization_refusal"] != "machine_operation" ||
		span.Attrs["fleet.operation"] != "queue_list" || span.Attrs["fleet.caller_role"] != "worker" ||
		deref(span.TaskID) != "invented-task" || deref(span.ExecutionID) != "invented-run" {
		t.Fatalf("refusal lost its caller dimensions: %v, %+v", err, span)
	}
}
