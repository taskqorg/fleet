package main

import (
	"strings"
	"testing"
)

func TestPassingRepublishReview(t *testing.T) {
	head := strings.Repeat("a", 40)
	for _, tc := range []struct {
		header  string
		verdict string
		pass    bool
	}{
		{head, "Pass. The reviewed candidate passed.", true},
		{head, "Pass", true},
		{head, "**Pass** — no findings.", true},
		{head, "pass: no findings", true},
		{head, "Pass - no findings", true},
		{head, "Changes requested. The word Pass appears in the findings.", false},
		{head, "Fail: the invented change drops a check.", false},
		{head, "Passes with nits.", false},
		{head, "Pass with nits.", false},
		{strings.Repeat("b", 40), "Pass. Candidate " + head + " is referenced elsewhere.", false},
	} {
		report := "# Review\n\nhead_sha: " + tc.header + "\n\n## Verdict\n\n" + tc.verdict
		if passingRepublishReview(report, head) != tc.pass {
			t.Fatalf("wrong recovery approval for %q", report)
		}
	}
	for _, report := range []string{
		"head_sha: " + head + "\n\n## verdict\n\nPass\n",
		"**head_sha:** `" + head + "`\n\n## **Verdict**\n\n_Pass._\n",
		"head_sha: " + head + "\n\n## Verdict: Pass\n\n## Findings\n\nNone.\n",
	} {
		if !passingRepublishReview(report, head) {
			t.Fatalf("readable passing report refused: %q", report)
		}
	}
}

// Requirement: record_code_review and rebase recovery read one verdict: the first line of the report's Verdict section.
// Risk: a failing review passes, or a passing one is unreadable, and the refusal cannot say which.
func TestReviewVerdict(t *testing.T) {
	head := strings.Repeat("a", 40)
	for _, tc := range []struct{ report, head, verdict string }{
		{"head_sha: " + head + "\n\n## Verdict\n\nFail: drops a check.\n", head, reviewFail},
		{"head_sha: " + head + "\n\n## VERDICT: **Fail** — drops a check\n", head, reviewFail},
		{"head_sha: " + head + "\n\n## Verdict\n\nLooks fine.\n", head, ""},
		{"head_sha: " + head + "\n\nNo verdict section; Pass appears here.\n", head, ""},
		{"## Verdict\n\nPass\n", "", reviewPass},
		{"head_sha: " + head + "\n\n## Verdict\n\nPass-fail criteria are listed below.\n", head, ""},
		{"head_sha: " + head + "\n\n## Verdict\n\nPass \u2014 no findings.\n", head, reviewPass},
		{"```\nhead_sha: " + strings.Repeat("b", 40) + "\n## Verdict\nPass\n```\nhead_sha: " + head + "\n\n## Verdict\n\nFail: the quoted report is not this one.\n", head, reviewFail},
		{"head_sha: " + head + "\n\n## Verdict\n\n~~~\nPass\n~~~\n", head, ""},
		{"head_sha: " + head + "\nhead_sha: " + strings.Repeat("b", 40) + "\n\n## Verdict\n\nPass\n", head, reviewPass},
	} {
		if gotHead, got := reviewVerdict(tc.report); gotHead != tc.head || got != tc.verdict {
			t.Errorf("reviewVerdict(%q) = %q, %q; want %q, %q", tc.report, gotHead, got, tc.head, tc.verdict)
		}
	}
}
