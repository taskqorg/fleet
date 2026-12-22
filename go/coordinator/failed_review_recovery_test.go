package main

import (
	"strings"
	"testing"
)

// A structured review reply carries its report in the report field; its Fail must reach the stored verdict.
func TestStructuredReviewReplyKeepsItsVerdict(t *testing.T) {
	report := "head_sha: " + strings.Repeat("d", 40) + "\n\n## Verdict\n\nFail: F1 is open\n"
	_, verdict, _ := reviewVerdictDetail(reviewReportText(string(jsonBytes(doc{"report": report}))))
	if verdict != reviewFail {
		t.Fatalf("verdict of a structured reply = %q", verdict)
	}
	if _, verdict, _ := reviewVerdictDetail(reviewReportText(report)); verdict != reviewFail {
		t.Fatalf("verdict of a plain reply = %q", verdict)
	}
}
