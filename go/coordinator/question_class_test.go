package main

import (
	"encoding/json"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestClassifyQuestion(t *testing.T) {
	cases := []struct {
		name     string
		explicit string
		kind     string
		askedBy  string
		options  []string
		data     map[string]any
		want     string
	}{
		{
			name: "acceptance is always information",
			kind: "acceptance", askedBy: "fleet", options: []string{"accepted", "rejected"},
			want: questionClassInformation,
		},
		{
			name: "technical blocker is always information",
			kind: "operator_decision", askedBy: "execution:1", data: map[string]any{"blocker": "technical"},
			want: questionClassInformation,
		},
		{
			name: "task recovery is information",
			kind: "operator_decision", askedBy: "fleet", data: map[string]any{"taskRecovery": "delivery"},
			want: questionClassInformation,
		},
		{
			name: "operational alert with cause is information",
			kind: "operator_decision", askedBy: "fleet", data: map[string]any{"cause": "problem:host:mac:saturated"},
			want: questionClassInformation,
		},
		{
			name: "secret credential is owner_action",
			kind: "secret", askedBy: "execution:1",
			want: questionClassOwnerAction,
		},
		{
			name: "access grant is owner_action",
			kind: "operator_decision", askedBy: "execution:1", data: map[string]any{"access": map[string]any{"kind": "postgres"}},
			want: questionClassOwnerAction,
		},
		{
			name: "budget spend is owner_action",
			kind: "operator_decision", askedBy: "fleet", data: map[string]any{"budgetAsk": map[string]any{"id": "b1"}},
			want: questionClassOwnerAction,
		},
		{
			name: "product choice is owner_decision",
			kind: "operator_decision", askedBy: "execution:1", data: map[string]any{"productChoice": map[string]any{"decision": "Pick"}},
			want: questionClassOwnerDecision,
		},
		{
			name: "design offer is owner_decision",
			kind: "operator_decision", askedBy: "execution:1", data: map[string]any{"designOffer": map[string]any{"revision": 1}},
			want: questionClassOwnerDecision,
		},
		{
			name: "failed task triage is owner_decision",
			kind: "operator_decision", askedBy: "fleet", data: map[string]any{"taskFailureTriage": map[string]any{"title": "T"}},
			want: questionClassOwnerDecision,
		},
		{
			name:     "explicit information honored",
			explicit: questionClassInformation, kind: "operator_decision", askedBy: "execution:1", options: []string{"a", "b"},
			want: questionClassInformation,
		},
		{
			name:     "caller cannot force owner_action on bare agent_question",
			explicit: questionClassOwnerAction, kind: "agent_question", askedBy: "execution:1",
			want: questionClassInformation,
		},
		{
			name: "bare agent_question without options is information",
			kind: "agent_question", askedBy: "execution:1",
			want: questionClassInformation,
		},
		{
			name: "agent_question with two explicit options is owner_decision",
			kind: "agent_question", askedBy: "execution:1", options: []string{"Keep", "Drop"},
			want: questionClassOwnerDecision,
		},
		{
			name: "problem escalation is owner_decision",
			kind: "operator_decision", askedBy: "fleet", data: map[string]any{"problemId": "prob-1"},
			want: questionClassOwnerDecision,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var optBytes, dataBytes []byte
			if tc.options != nil {
				optBytes, _ = json.Marshal(tc.options)
			}
			if tc.data != nil {
				dataBytes, _ = json.Marshal(tc.data)
			}
			got := classifyQuestion(tc.explicit, tc.kind, tc.askedBy, optBytes, dataBytes)
			if got != tc.want {
				t.Fatalf("classifyQuestion() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildAcceptanceEvidence(t *testing.T) {
	pr := &deliveryMergedPR{Number: 131, Repo: "gradus/cyprusbz-next", Stage: "installed"}
	ev := buildAcceptanceEvidence(nil, "fleet:delivery", "project auto-accept policy", pr, "verified", "project integration.autoAccept")
	if ev.ByPerson {
		t.Fatalf("expected non-person acceptance")
	}
	wantPrefix := "accepted automatically by project auto-accept policy: checked "
	if !strings.HasPrefix(ev.Display, wantPrefix) {
		t.Fatalf("display = %q, want prefix %q", ev.Display, wantPrefix)
	}
	for _, part := range []string{"delivery proof (PR #131 (gradus/cyprusbz-next) installed)", "live check (verified)", "policy source (project integration.autoAccept)"} {
		if !strings.Contains(ev.Display, part) {
			t.Fatalf("display = %q missing %q", ev.Display, part)
		}
	}

	empty := buildAcceptanceEvidence(nil, "fleet", "", nil, "", "")
	if empty.Display != "accepted automatically by fleet: checked nothing" {
		t.Fatalf("empty display = %q", empty.Display)
	}

	person := buildAcceptanceEvidence(nil, "owner@example.com", "", pr, "", "")
	if !person.ByPerson || person.Display != "" {
		t.Fatalf("person acceptance = %+v", person)
	}
}

func TestCanAutoAcceptEvidenceOrDiagnosticTask(t *testing.T) {
	run := db.TaskAcceptanceExecutionRow{
		Kind:        db.ExecutionKindAgentRun,
		State:       db.ExecutionStateSucceeded,
		Observation: db.ObservationConfirmed,
		Outcome:     "succeeded",
	}
	diag := db.Task{
		Title:                  "Diagnose database timeouts",
		CompletionRequirements: []byte(`{}`),
	}
	if !canAutoAcceptEvidenceOrDiagnosticTask(diag, run) {
		t.Fatalf("expected diagnostic task without PR/human requirement to auto-accept")
	}
	human := db.Task{
		Title:                  "Diagnose database timeouts",
		CompletionRequirements: []byte(`{"acceptance":"human"}`),
	}
	if canAutoAcceptEvidenceOrDiagnosticTask(human, run) {
		t.Fatalf("expected explicit human acceptance task not to auto-accept")
	}
	prDest := "merged PR in taskqorg/fleet"
	prTask := db.Task{
		Title:                  "Fix bug",
		ResultDestination:      &prDest,
		CompletionRequirements: []byte(`{}`),
	}
	if canAutoAcceptEvidenceOrDiagnosticTask(prTask, run) {
		t.Fatalf("expected PR task not to auto-accept as evidence-only")
	}
}

func TestTaskAcceptRefusesUndeliveredAndStaleSnapshotAndReopenRecordsRejection(t *testing.T) {
	e := openTestCoordinator(t, false)
	headers := e.ownerHeaders()

	taskID, sessionID, runID := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sessionID, runID, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"acceptance":"human"}' WHERE id=$1`, taskID)
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded","summary":"Ready"}}' WHERE id=$1`, runID)
	artID := newID()
	lifecycleSQL(t, e, `INSERT INTO artifact(id,scope,content_hash,size,media_type,name,task_id,execution_id,state)
		VALUES($1,'prod','hash1',5,'text/plain','out.txt',$2,$3,'stored')`, artID, taskID, runID)

	// Undelivered task cannot be accepted.
	if code, body := e.callJSON(t, "POST", "/api/ops/task_accept", doc{"taskId": taskID}, headers); code != 409 {
		t.Fatalf("expected 409 accepting undelivered task, got %d: %v", code, body)
	}

	// Deliver the result (no open acceptance question).
	e.opInto(t, "task_request_acceptance", doc{"taskId": taskID}, headers, &contract.QuestionRow{})
	var detail contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": taskID}, headers, &detail)
	if detail.Delivered == nil || deref(detail.Delivered.ExecutionId) != runID {
		t.Fatalf("expected delivered state for %s, got %+v", runID, detail.Delivered)
	}

	// Pending work blocks accepting the stale delivered snapshot.
	pendingRun := newID()
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at)
		VALUES($1,'agent_run','running','confirmed',$2,$3,$4,now())`, pendingRun, taskID, sessionID, testOwnerEmail)
	if code, body := e.callJSON(t, "POST", "/api/ops/task_accept", doc{"taskId": taskID}, headers); code != 409 {
		t.Fatalf("expected 409 accepting delivered task with pending work, got %d: %v", code, body)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='failed',ended_at=now() WHERE id=$1`, pendingRun)

	// Reopening clears delivered_state and records rejection so the same execution is not immediately re-offered.
	var reopened contract.TaskReopenReply
	e.opInto(t, "task_reopen", doc{"taskId": taskID, "reason": "Needs revision"}, headers, &reopened)
	if reopened.State != contract.TaskStateInProgress {
		t.Fatalf("reopened state = %s, want in_progress", reopened.State)
	}
	var afterReopen contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": taskID}, headers, &afterReopen)
	if afterReopen.Delivered != nil {
		t.Fatalf("reopened task still has delivered state: %+v", afterReopen.Delivered)
	}
	var rejectedExecs []string
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		rows, err := q.db().TaskDeliveryRejections(q.ctx(), &taskID)
		if err != nil {
			return err
		}
		for _, r := range rows {
			rejectedExecs = append(rejectedExecs, r.ExecutionID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(rejectedExecs) == 0 || rejectedExecs[0] != runID {
		t.Fatalf("expected TaskDeliveryRejections to include reopened execution %s, got %v", runID, rejectedExecs)
	}

	// Verify idle settlement does NOT re-deliver the same execution after reopen (even with no newer failed run).
	lifecycleSQL(t, e, `DELETE FROM execution WHERE id=$1`, pendingRun)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		_, err := settleIdleTask(q, taskID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var afterIdle contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": taskID}, headers, &afterIdle)
	if afterIdle.Delivered != nil {
		t.Fatalf("idle settlement re-delivered reopened execution %s: %+v", runID, afterIdle.Delivered)
	}
}
