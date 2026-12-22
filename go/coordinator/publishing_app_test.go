package main

import (
	"encoding/json"
	"strings"
	"testing"

	"fleet/contract"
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

func TestRetirementPublishingWakesEveryCaller(t *testing.T) {
	cmd := newID()
	t.Cleanup(func() {
		pubMu.Lock()
		delete(pubCmdOutcomes, cmd)
		pubMu.Unlock()
	})
	first, cancelFirst := publishingRegisterWaiter(cmd)
	defer cancelFirst()
	second, cancelSecond := publishingRegisterWaiter(cmd)
	defer cancelSecond()
	_, cancelThird := publishingRegisterWaiter(cmd)
	cancelThird()
	publishingNotifyCommand(cmd, "completed", "")
	for _, signal := range []chan struct{}{first, second} {
		select {
		case <-signal:
		default:
			t.Fatal("a caller waiting on the shared retirement missed completion")
		}
	}
}

func TestPublishingReceiptCheckActivity(t *testing.T) {
	head := strings.Repeat("a", 40)
	for _, b := range []contract.PublishingHostRecord{
		{State: "OPEN", Provider: "github", HeadSha: head, Result: json.RawMessage(`{"statusCheckRollup":[{"status":"COMPLETED","conclusion":"SUCCESS"}]}`)},
		{State: "OPEN", Provider: "gitlab", HeadSha: head, Result: jsonBytes(doc{"headPipeline": doc{"sha": head, "status": "success"}})},
	} {
		record := publishingRecordToContract(&b, "")
		if record.Stage != string(contract.DeliveryStagePrOpen) || deref(record.ChecksState) != "completed" {
			t.Fatalf("%s check completion not recorded: %+v", b.Provider, record)
		}
	}
	for _, status := range []string{"WAITING", "REQUESTED", "UNRECOGNIZED"} {
		t.Run(status, func(t *testing.T) {
			b := contract.PublishingHostRecord{State: "OPEN", Provider: "github", HeadSha: head,
				Result: jsonBytes(doc{"statusCheckRollup": []doc{{"status": "COMPLETED", "conclusion": "SUCCESS"}, {"status": status}}})}
			record := publishingRecordToContract(&b, "")
			if status == "UNRECOGNIZED" {
				if record.ChecksState != nil {
					t.Fatalf("unknown check status settled activity: %+v", record)
				}
			} else if record.Stage != string(contract.DeliveryStagePrCi) || deref(record.ChecksState) != "running" {
				t.Fatalf("pending check did not preserve activity: %+v", record)
			}
		})
	}
}
