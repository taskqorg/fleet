package main

import (
	"os"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement: docs/contracts/task-lifecycle.md: what the owner wrote stays until it is proved or the owner waives it.
// Risk: a requirement disappears when its task is replanned, replaced or closed.
func TestOwnerRequirementsSurvive(t *testing.T) {
	const roster, grant = "The roster is verified.", "The grant moves to the new holder."
	const outcome = "- " + roster + "\n- " + grant + "\nLanding: wait"

	t.Run("every written requirement is a row", func(t *testing.T) {
		for text, want := range map[string][]string{
			outcome:                              {roster, grant},
			"First\nstill first.\n\nSecond.":     {"First still first.", "Second."},
			"One.\n\n  Two, indented.":           {"One.", "Two, indented."},
			"- One.\n\n  More on one.\n- Two.":   {"One. More on one.", "Two."},
			"- One.\n- Landing: wait\n  a week":  {"One."},
			"One.\n\nStop condition: it is done": {"One."},
		} {
			if got := requirementTexts(text); !slices.Equal(got, want) {
				t.Errorf("%q: %q, want %q", text, got, want)
			}
		}
	})

	// The replay: T-FLT-1029 was closed on 14 December with four accepted parts unbuilt and unnamed.
	t.Run("a closing task names what was not built", func(t *testing.T) {
		text, err := os.ReadFile("testdata/t-flt-1029-outcome.txt")
		if err != nil {
			t.Fatal(err)
		}
		// The closer names what was built (task_accept requirementIds); the rest is the remainder.
		task := db.Task{ID: "t", ExpectedOutcome: ptr(string(text))}
		unbuilt := []string{"Fleet checks a down route", "Work does not stop", "Fleet diagnoses a down route", "Verify with a drill"}
		named := map[string][]contract.TaskRequirementEvidence{}
		for _, s := range requirementTexts(string(text)) {
			if !slices.ContainsFunc(unbuilt, func(p string) bool { return strings.HasPrefix(s, p) }) {
				named[requirementID(s)] = []contract.TaskRequirementEvidence{{Ref: "named by the closer"}}
			}
		}
		rows, _, _, err := applyRequirementClosure(task, requirementClosure{Trigger: "accepted", Settle: named}, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		task.RequirementRows = jsonBytes(rows)
		rest := remainderRows(task)
		if len(rest) != len(unbuilt) {
			t.Fatalf("remainder %+v", rest)
		}
		for i, r := range rest {
			if !strings.HasPrefix(r.Text, unbuilt[i]) {
				t.Errorf("part %d is %q, want %q", i, r.Text, unbuilt[i])
			}
		}
		if s := stated("run", contract.WorkerRequirement{Evidence: ptr("half"), Missing: ptr("the rest")}); s.evidence != "" {
			t.Errorf("a part named missing counted as built: %+v", s)
		}
		// Headings, limits and background are no requirements, also in rows an earlier split recorded.
		const planned = "Owner decision of 2 May, item 7.\n\nFACTS\nIt was closed.\n\nRESULT\n1. Name it.\n\nLimits:\n- No second mechanism."
		for outcome, want := range map[string]string{planned: "Name it.", "Deploy it.\n\nLIMITS\nNo schema change.": "Deploy it.", "Deploy it.\n\nTime box:\n- 15 minutes.": "Deploy it."} {
			if got := requirementTexts(outcome); !slices.Equal(got, []string{want}) {
				t.Errorf("split of %q: %q", outcome, got)
			}
		}
		old := db.Task{ExpectedOutcome: ptr(planned), RequirementRows: jsonBytes([]contract.TaskRequirement{
			{Id: requirementID("RESULT"), Text: "RESULT"}, {Id: requirementID("Name it."), Text: "Name it."}, {Id: "edited", Text: "Since removed."}})}
		if got := obligations(old); len(got) != 2 || got[0].Text != "Name it." || got[1].Id != "edited" {
			t.Errorf("obligations: %+v", got)
		}
	})

	t.Run("replan", func(t *testing.T) {
		const keep = "Expected outcome:\nCheck the route.\nKeep the receipt.\n"
		for _, c := range []struct{ old, next, dropped string }{
			{keep + "\nAcceptance:\n- Extra test\n", keep, ""}, // acceptance checks may change
			{keep, "## Expected outcome\nCheck the route.\nKeep the receipt.", ""},
			{keep, "Check the route.", "Keep the receipt."},
			{keep, "Check the route.\nRetain the receipt.", "Keep the receipt."},
			{keep, "Check the route.\n# Keep the receipt.", "Keep the receipt."}, // a heading requires nothing
			{keep, "Check the route.\n\nKeep the receipt.\n====", "Keep the receipt."},
			{"#Tests\nKeep it.", "Keep it.", "#Tests"},
			{"Tests: retain these receipts:\nKeep it.", "Keep it.", "Tests: retain these receipts:"},
			{"Tests:\n- Extra test\n## Receipt handling\nKeep the receipt.", "Tests:\n- Extra test", "Keep the receipt."},
		} {
			if got := droppedReviewOutcomeLine(c.old, c.next); got != c.dropped {
				t.Errorf("%q to %q: dropped line %q, want %q", c.old, c.next, got, c.dropped)
			}
		}
		task := db.Task{ID: "t", ExpectedOutcome: ptr("Edited since."), CompletionRequirements: jsonBytes(doc{"liveCheck": "Check"})}
		fields, changed := reviewReplanFields(task, &reviewReplan{OldText: "Before the edit.", OldLiveCheck: "Check",
			ProposedText: ptr("Replanned."), ProposedLiveCheck: ptr("New check")})
		if !changed || fields.ExpectedOutcome != nil || deref(fields.LiveCheck) != "New check" {
			t.Errorf("a replan overwrote a newer edit: %+v", fields)
		}
	})

	t.Run("closure", func(t *testing.T) {
		a, b := requirementID(roster), requirementID(grant)
		task := db.Task{ID: "task", Code: ptr("T-APP-1"), DirectedBy: ptr(testOwnerEmail), ExpectedOutcome: ptr(outcome)}
		next := db.Task{ID: "next", Code: ptr("T-APP-2"), DirectedBy: ptr("pm@trial.test")}
		proof := []contract.TaskRequirementEvidence{{Ref: "execution:proof"}}
		for _, c := range []struct {
			name    string
			closure requirementClosure
			carried []contract.TaskRequirementEvidence // what the successor already proved
			want    map[string]string
		}{
			{"accepted without proof", requirementClosure{Trigger: "accepted", Gap: "no live proof"}, nil, map[string]string{a: reqOpen, b: reqOpen}},
			{"cancelled", requirementClosure{Trigger: "cancel"}, nil, map[string]string{a: reqOpen, b: reqOpen}},
			{"one proved", requirementClosure{Trigger: "gap", Settle: map[string][]contract.TaskRequirementEvidence{a: proof}}, nil, map[string]string{a: reqSatisfied, b: reqOpen}},
			{"one waived by the owner", requirementClosure{Trigger: "accepted", Waive: map[string]string{b: "question:q"}}, nil, map[string]string{a: reqOpen, b: reqWaived}},
			{"replaced", requirementClosure{Trigger: "transfer", Successor: &next}, nil, map[string]string{a: reqTransferred, b: reqTransferred}},
			{"replaced by a task that proved them", requirementClosure{Trigger: "transfer", Successor: &next}, proof, map[string]string{a: reqSatisfied, b: reqSatisfied}},
			{"replanned", requirementClosure{Trigger: "replan", NextText: "- Narrower."}, nil, map[string]string{a: reqOpen, b: reqOpen, requirementID("Narrower."): reqOpen}},
		} {
			rows, _, _, err := applyRequirementClosure(task, c.closure, "2026-12-22T10:00:00Z", func(contract.TaskRequirement) ([]contract.TaskRequirementEvidence, error) {
				return c.carried, nil
			})
			if err != nil || len(rows) != len(c.want) {
				t.Errorf("%s: %d rows, want %d: %v", c.name, len(rows), len(c.want), err)
				continue
			}
			for _, r := range rows {
				unproved := r.Disposition == reqOpen || r.Disposition == reqTransferred
				if r.Disposition != c.want[r.Id] || unproved && (deref(r.Assignee) == "" || deref(r.Readback) == "") {
					t.Errorf("%s: %q is %s with %q, want %s with a person", c.name, r.Text, r.Disposition, deref(r.Assignee), c.want[r.Id])
				}
			}
		}
		// A later close reopens neither a proved nor a waived row.
		first := requirementClosure{Trigger: "gap", Settle: map[string][]contract.TaskRequirementEvidence{a: proof}, Waive: map[string]string{b: "question:q"}}
		rows, _, _, err := applyRequirementClosure(task, first, "2026-12-22T10:00:00Z", nil)
		if err != nil {
			t.Fatal(err)
		}
		task.RequirementRows = jsonBytes(rows)
		none := func(contract.TaskRequirement) ([]contract.TaskRequirementEvidence, error) { return nil, nil }
		rows, _, changed, err := applyRequirementClosure(task, requirementClosure{Trigger: "transfer", Successor: &next}, "2026-12-23T10:00:00Z", none)
		if err != nil || changed || len(rows) != 2 || rows[0].Disposition != reqSatisfied || rows[1].Disposition != reqWaived {
			t.Errorf("a transfer changed settled rows: changed %v, %+v, %v", changed, rows, err)
		}
	})
}
