package main

import (
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

const t918Outcome = `- The intended people-management agent manages groups and project memberships with audit, through the outside MCP dispatcher.
- Seed Gradus and Alina after release, verify the roster and transfer the CS grant from Simon to Gradus.
Landing: wait`

func TestRequirementTexts(t *testing.T) {
	got := requirementTexts(t918Outcome)
	for _, in := range []string{"- Landing: wait\n\n  Verify the installed target.", "- A.\n\n  Second paragraph of A.\n\nLanding: wait", "- A.\n- Landing: wait", "1. B.\n2. Stop condition: done\n   wrapped", "* C.\n* Time box: 90 minutes"} {
		if got := requirementTexts(in); len(got) > 1 || len(got) == 1 && (strings.Contains(got[0], "Landing") || strings.Contains(got[0], "Verify")) {
			t.Fatalf("control line in %q: %q", in, got)
		}
	}
	if len(got) != 2 || requirementID(got[0]) == requirementID(got[1]) || strings.Contains(got[1], "Landing") {
		t.Fatalf("list items: %q", got)
	}
	if got := requirementTexts("First paragraph\nstill first.\n\nSecond.\n\nStop condition: x"); len(got) != 2 || got[0] != "First paragraph still first." {
		t.Fatalf("paragraphs: %q", got)
	}
}

func requireOpenTracked(t *testing.T, r contract.TaskRequirement) {
	t.Helper()
	if r.Disposition != reqOpen && r.Disposition != reqTransferred || r.Assignee == nil || *r.Assignee == "" || r.Readback == nil || *r.Readback == "" || r.SourceDecision == "" {
		t.Fatalf("not an open tracked row: %+v", r)
	}
}

var _ = db.Task{}

func TestRequirementTextsIndentedProse(t *testing.T) {
	if got := requirementTexts("Verify the roster.\n\n  Verify the grant."); len(got) != 2 {
		t.Fatalf("separate paragraphs merged: %q", got)
	}
	if got := requirementTexts("- Verify.\n\n  More on it.\n- Other."); len(got) != 2 || !strings.Contains(got[0], "More on it") {
		t.Fatalf("list continuation: %q", got)
	}
}

// One table over applyRequirementClosure, the store-free part of reconcileTaskRequirements: a closure never drops a
// row; an unproven closure keeps rows open and tracked with what was observed; a proof settles its own row and names
// the predecessor rows it settles; a waiver needs the named decision; a transfer tracks the successor unless the
// successor already proved the row; a replan adds the new text's rows; settled and waived rows never change.
func TestRequirementClosureRows(t *testing.T) {
	const at = "2026-12-22T10:00:00Z"
	code, successorCode := "T-FLT-918", "T-FLT-919"
	successor := db.Task{ID: "successor", Code: &successorCode, DirectedBy: strPtr("pm@trial.test")}
	texts := requirementTexts(t918Outcome)
	a, b := requirementID(texts[0]), requirementID(texts[1])
	seen := contract.TaskRequirementEvidence{Ref: "execution:check", CheckedAt: "2026-12-22T09:00:00Z"}
	proof := contract.TaskRequirementEvidence{Ref: "execution:proof"}
	origin := contract.TaskRequirementOrigin{TaskId: "predecessor", RowId: a}
	task := func(rows ...contract.TaskRequirement) db.Task {
		tk := db.Task{ID: "task", Code: &code, DirectedBy: strPtr(testOwnerEmail), ExpectedOutcome: strPtr(t918Outcome)}
		if rows != nil {
			tk.RequirementRows = jsonBytes(rows)
		}
		return tk
	}
	recorded, _, _, err := applyRequirementClosure(task(), requirementClosure{Trigger: "record"}, at, nil)
	if err != nil || len(recorded) != 2 || recorded[0].Id != a || recorded[1].Id != b {
		t.Fatalf("record: %+v %v", recorded, err)
	}
	for _, r := range recorded {
		requireOpenTracked(t, r)
		if *r.Assignee != testOwnerEmail || *r.Readback != "task:"+code+"/requirements/"+r.Id || r.SourceDecision != "task:"+code+" expected outcome" {
			t.Fatalf("recorded row: %+v", r)
		}
	}
	with := func(i int, f func(*contract.TaskRequirement)) []contract.TaskRequirement {
		rows := append([]contract.TaskRequirement(nil), recorded...)
		f(&rows[i])
		return rows
	}
	carried := 0
	for _, tc := range []struct {
		name      string
		rows      []contract.TaskRequirement
		c         requirementClosure
		carry     []contract.TaskRequirementEvidence
		want      map[string]string // row id -> disposition
		check     func(t *testing.T, rows []contract.TaskRequirement)
		settled   int
		unchanged bool
	}{
		{name: "record again changes nothing", rows: recorded, c: requirementClosure{Trigger: "record"}, unchanged: true,
			want: map[string]string{a: reqOpen, b: reqOpen}},
		{name: "unproven acceptance keeps rows open with the gap and the observed check once", rows: with(0, func(r *contract.TaskRequirement) {
			r.Evidence = []contract.TaskRequirementEvidence{seen}
		}), c: requirementClosure{Trigger: "accepted", Gap: "no live proof", Observed: []contract.TaskRequirementEvidence{seen}},
			want: map[string]string{a: reqOpen, b: reqOpen},
			check: func(t *testing.T, rows []contract.TaskRequirement) {
				for _, r := range rows {
					requireOpenTracked(t, r)
					if deref(r.Note) != "no live proof" || len(r.Evidence) != 1 || r.Evidence[0] != seen {
						t.Fatalf("open row after unproven acceptance: %+v", r)
					}
				}
			}},
		{name: "a proof settles only its row and names the origin it settles", rows: with(0, func(r *contract.TaskRequirement) {
			r.Origins = []contract.TaskRequirementOrigin{origin}
		}), c: requirementClosure{Trigger: "gap", Gap: "partial", Settle: map[string][]contract.TaskRequirementEvidence{a: {proof}}},
			want: map[string]string{a: reqSatisfied, b: reqOpen}, settled: 1,
			check: func(t *testing.T, rows []contract.TaskRequirement) {
				if r := rows[0]; r.Assignee != nil || r.Readback != nil || r.Note != nil || len(r.Evidence) != 1 || r.Evidence[0].CheckedAt != at {
					t.Fatalf("settled row: %+v", r)
				}
				if deref(rows[1].Note) != "partial" {
					t.Fatalf("unsettled row of a gap close: %+v", rows[1])
				}
			}},
		{name: "a waiver names the decision", rows: recorded, c: requirementClosure{Trigger: "accepted", Waive: map[string]string{b: "question:q"}},
			want: map[string]string{a: reqOpen, b: reqWaived},
			check: func(t *testing.T, rows []contract.TaskRequirement) {
				if r := rows[1]; deref(r.Waiver) != "question:q" || r.Assignee != nil || r.Readback != nil {
					t.Fatalf("waived row: %+v", r)
				}
			}},
		{name: "settled and waived rows never change", rows: func() []contract.TaskRequirement {
			rows := with(1, func(r *contract.TaskRequirement) { r.Disposition, r.Assignee, r.Readback = reqWaived, nil, nil })
			rows[0].Disposition, rows[0].Assignee, rows[0].Readback = reqSatisfied, nil, nil
			return rows
		}(), c: requirementClosure{Trigger: "transfer", Successor: &successor, Settle: map[string][]contract.TaskRequirementEvidence{b: {proof}}},
			want: map[string]string{a: reqSatisfied, b: reqWaived}, unchanged: true},
		{name: "a transfer tracks the successor", rows: recorded, c: requirementClosure{Trigger: "transfer", Successor: &successor},
			want: map[string]string{a: reqTransferred, b: reqTransferred},
			check: func(t *testing.T, rows []contract.TaskRequirement) {
				for _, r := range rows {
					if deref(r.Successor) != "successor" || deref(r.Assignee) != "pm@trial.test" || deref(r.Readback) != "task:"+successorCode+"/requirements/"+r.Id {
						t.Fatalf("transferred row: %+v", r)
					}
				}
			}},
		{name: "a transfer to a successor that proved the row settles it", rows: recorded, c: requirementClosure{Trigger: "transfer", Successor: &successor},
			carry: []contract.TaskRequirementEvidence{proof}, want: map[string]string{a: reqSatisfied, b: reqSatisfied}},
		{name: "a replan adds the new text and keeps the removed requirement", rows: recorded,
			c:    requirementClosure{Trigger: "replan", NextText: "- A narrowed requirement.", Source: "question:replan"},
			want: map[string]string{a: reqOpen, b: reqOpen, requirementID("A narrowed requirement."): reqOpen},
			check: func(t *testing.T, rows []contract.TaskRequirement) {
				if r := rows[2]; r.SourceDecision != "question:replan" || r.Text != "A narrowed requirement." {
					t.Fatalf("replan row: %+v", r)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			carry := func(contract.TaskRequirement) ([]contract.TaskRequirementEvidence, error) {
				carried++
				return tc.carry, nil
			}
			rows, settled, changed, err := applyRequirementClosure(task(tc.rows...), tc.c, at, carry)
			if err != nil || changed == tc.unchanged || len(settled) != tc.settled || len(rows) != len(tc.want) {
				t.Fatalf("rows %+v settled %+v changed %v err %v", rows, settled, changed, err)
			}
			for _, r := range rows {
				if r.Disposition != tc.want[r.Id] {
					t.Fatalf("row %s: %s, want %s", r.Id, r.Disposition, tc.want[r.Id])
				}
			}
			if tc.check != nil {
				tc.check(t, rows)
			}
		})
	}
	if carried == 0 {
		t.Fatal("no transfer called carry")
	}
}
