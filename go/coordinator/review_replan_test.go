package main

import (
	"slices"
	"strings"
	"testing"

	"fleet/coordinator/db"
)

func TestReviewReplanPreservesNewerTaskFields(t *testing.T) {
	task := db.Task{ID: "invented-task", ExpectedOutcome: ptr("Newer acceptance wording."), CompletionRequirements: jsonBytes(doc{"liveCheck": "Original check"})}
	plan := reviewReplan{OldText: "Original task wording.", OldLiveCheck: "Original check",
		ProposedText: ptr("Replanned acceptance."), ProposedLiveCheck: ptr("Read the new receipt.")}
	fields, changed := reviewReplanFields(task, &plan)
	if !changed || fields.ExpectedOutcome != nil || deref(fields.LiveCheck) != "Read the new receipt." {
		t.Fatalf("replan overwrote a newer task edit or dropped an unaffected amendment: %+v", fields)
	}
}

// droppedReviewOutcomeLine: the first owner-written expected-outcome line a narrowing drops, or "" when it keeps every
// one. A narrowing that keeps every line names none (applied without a question); one that drops a line names exactly
// that line for the single owner question. Headings in any style carry no requirement; a statement turned into a
// heading is dropped; requirements that resemble section labels stay owner lines; an amendable section's items are not.
func TestReplanDroppedOutcomeLine(t *testing.T) {
	const keep, receipt = "Keep it.", "Keep the receipt."
	for _, c := range []struct{ old, next, want string }{
		{"Expected outcome:\nCheck the route.\nKeep the receipt.\n\nAcceptance:\n- Extra test\n", "Expected outcome:\nCheck the route.\nKeep the receipt.\n", ""},
		{"Expected outcome:\nCheck the route.\nKeep the receipt.\n\nAcceptance:\n- Extra test\n", "Expected outcome:\nCheck the route.\n", receipt},
		{"Expected outcome:\nKeep the receipt.\n\nAcceptance:\nCheck both routes.\n", "## Expected outcome\nKeep the receipt.", ""},
		{"- Keep the exact receipt prefix RECEIVED:\nKeep two.", "Keep two.", "- Keep the exact receipt prefix RECEIVED:"},
		{"#123 must stay linked.\nKeep two.", "Keep two.", "#123 must stay linked."},
		{"**Expected outcome**\nKeep it.", "## Expected outcome\nKeep it.", ""},
		{"Expected outcome\n================\nKeep it.", "## Expected outcome\nKeep it.", ""},
		{"## Receipt handling\nKeep the receipt.", "**Receipt handling**\nKeep the receipt.", ""},
		{receipt, "Keep the receipt.\n==============", receipt},
		{receipt, "# Keep the receipt.", receipt},
		{"##\tReceipt handling\nKeep the receipt.", receipt, ""},
		{"#Tests\nKeep it.", keep, "#Tests"},
		{"**Keep** the **receipt.**\nKeep it.", keep, "**Keep** the **receipt.**"},
		{"#Scope\nKeep it.", keep, "#Scope"},
		{"#Keep\nKeep it.", keep, "#Keep"},
		{"Tests: retain these receipts:\nKeep it.", keep, "Tests: retain these receipts:"},
		{"Keep it.\n## Acceptance\n- extra", "Keep it.\n__Acceptance__\n", ""},
		{"## Acceptance\n- extra\n**Expected outcome**\nKeep the receipt.", "## Acceptance\n", receipt},
		{"#Scope:\nKeep it.", keep, "#Scope:"},
		{"#Tests:\nKeep it.", keep, "#Tests:"},
		{"## Acceptance\n- Extra test\n## Receipt handling\nKeep the receipt.", "## Acceptance\n- Extra test", receipt},
		{"Tests:\n- Extra test\n## Receipt handling\nKeep the receipt.", "Tests:\n- Extra test", receipt},
		{"Tests:\n- Extra test\nReceipt handling\n---\nKeep the receipt.", "Tests:\n- Extra test", receipt},
		{"#Tests:\nKeep it.\nKeep the receipt.", "#Tests:\nKeep it.", receipt},
	} {
		if got := droppedReviewOutcomeLine(c.old, c.next); got != c.want {
			t.Errorf("%q -> %q: dropped line = %q, want %q", c.old, c.next, got, c.want)
		}
	}
}

func TestReviewReplanOwnerLineNumbersAndPreservation(t *testing.T) {
	long := strings.Repeat("Привет, мир ✓ ", 40)
	old := "# Brief\n\nKeep the receipt.\n" + long + "\nKeep the receipt.\n\nAcceptance checks:\nCheck the route.\nKeep the receipt."
	var numbers []int
	for _, l := range reviewOutcomeLines(old) {
		if !l.heading {
			numbers = append(numbers, l.number)
		}
	}
	// Repeated text keeps its own 1-based line; the heading and the amendable section are excluded.
	if want := []int{3, 4, 5}; !slices.Equal(numbers, want) {
		t.Fatalf("owner lines = %v want %v", numbers, want)
	}
	if !strings.Contains(reviewReplanPrompt("T-1"), "Preserve every owner line") {
		t.Fatal("prompt must require exact owner lines")
	}
	if droppedReviewOutcome(old, strings.ReplaceAll(old, "Check the route.", "Check it.")) {
		t.Fatal("changing acceptance checks keeps owner lines")
	}
	if !droppedReviewOutcome(old, strings.ReplaceAll(old, "Keep the receipt.", "Retain the receipt.")) {
		t.Fatal("a paraphrase of an owner line must still go to the owner")
	}
	if !droppedReviewOutcome(old, strings.ReplaceAll(old, long, "")) {
		t.Fatal("actual removal of an owner line must still go to the owner")
	}
}
