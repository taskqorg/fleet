package main

import (
	"testing"

	"fleet/contract"
)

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
}
