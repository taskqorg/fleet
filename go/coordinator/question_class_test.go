package main

import (
	"encoding/json"
	"strings"
	"testing"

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
			name: "explicit information honored",
			explicit: questionClassInformation, kind: "operator_decision", askedBy: "execution:1", options: []string{"a", "b"},
			want: questionClassInformation,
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
