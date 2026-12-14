package main

import (
	"testing"

	"fleet/contract"
)

func ptrTo(s string) *string { return &s }

func TestDesignFirstOnlyReplanAppliesWithoutOwner(t *testing.T) {
	old := "Adopt, review and land PR #2090: a zero share excludes an agent kind.\n\nOwner priority 2026-12-13: this goes first."
	mk := func(text, d string) reviewReplan {
		return reviewReplan{OldText: old, ProposedText: &text, Proposal: &contract.TaskReviewReplanProposal{OwnerDecision: &d}}
	}
	add := "Design first. Specify placement before changing the implementation.\n\n" + old
	if !designFirstOnlyReplan(mk(add, "answered-decision")) {
		t.Fatal("additive design-first proposal must apply without the owner")
	}
	if designFirstOnlyReplan(mk("Design first. Something else.\n\nAdopt PR #2090.", "answered-decision")) {
		t.Fatal("a rewritten line goes to the owner")
	}
	if designFirstOnlyReplan(mk(add, "false-premise")) {
		t.Fatal("false-premise stays an owner decision")
	}
	if designFirstOnlyReplan(mk(old+"\nExtra.", "answered-decision")) {
		t.Fatal("no design-first line")
	}
	if designFirstOnlyReplan(mk(add+"\nSkip the existing acceptance checks.", "answered-decision")) {
		t.Fatal("an added non-design line goes to the owner")
	}
	if designFirstOnlyReplan(mk("Owner priority 2026-12-13: this goes first.\nDesign first. X.\nAdopt, review and land PR #2090: a zero share excludes an agent kind.", "answered-decision")) {
		t.Fatal("reordered lines go to the owner")
	}
	same := old
	live := "check"
	r := mk(add, "answered-decision")
	r.OldLiveCheck, r.ProposedLiveCheck = live, &live
	if !designFirstOnlyReplan(r) {
		t.Fatal("an unchanged live check does not block")
	}
	_ = same
	rewritten := "## Acceptance\n- Design first. A.\n" + old
	r = reviewReplan{OldText: rewritten, Proposal: &contract.TaskReviewReplanProposal{OwnerDecision: ptrTo("answered-decision")}}
	next := "## Acceptance\n- Design first. B.\n- Design first. C.\n" + old
	r.ProposedText = &next
	if designFirstOnlyReplan(r) {
		t.Fatal("an edited existing design-first line goes to the owner")
	}
	moved := "## Acceptance\n- Keep B.\n- Design first. A.\n"
	r = reviewReplan{OldText: moved, Proposal: &contract.TaskReviewReplanProposal{OwnerDecision: ptrTo("answered-decision")}}
	next = "## Acceptance\n- Design first. A.\n- Keep B.\n- Design first. C.\n"
	r.ProposedText = &next
	if designFirstOnlyReplan(r) {
		t.Fatal("a moved existing line goes to the owner")
	}
}
