package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestDailySummaryFormatting(t *testing.T) {
	clear := contract.DailySummaryViewReply{
		OwnerActions:  []contract.DailySummaryOwnerAction{},
		Degraded:      []contract.DailySummaryDegraded{},
		Delivered:     contract.DailySummaryDelivered{Count: 0, Rows: []contract.DailySummaryDelivery{}},
		LostOrStopped: []contract.DailySummaryStopped{},
	}
	bounds := dailySummaryBounds{
		WindowStart: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC),
		WindowEnd:   time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC),
		Loc:         time.UTC,
	}
	gotClear := formatDailySummaryTelegram(clear, "2026-12-09", bounds)
	if gotClear.htmlText != "Nothing needs you." || gotClear.payload.Document {
		t.Fatalf("clear summary = %q (doc=%v), want single line", gotClear.htmlText, gotClear.payload.Document)
	}

	noActions := clear
	noActions.Degraded = []contract.DailySummaryDegraded{
		{Work: "windows takes no Cyprus BZ work", Since: "6 Dec"},
		{Work: "pds18 is offline", Since: "Start time unknown"},
	}
	noActions.Delivered = contract.DailySummaryDelivered{
		Count: 2,
		Rows: []contract.DailySummaryDelivery{
			{Title: "Restore customer export", Unproven: ptr(true)},
			{Title: "Install reconciliation"},
		},
	}
	noActions.LostOrStopped = []contract.DailySummaryStopped{
		{Title: "Rebuild dashboard", Reason: "Lost"},
		{Title: "Migrate alerts", Reason: "Paused"},
		{Title: "Publish report", Reason: "Waiting for stopped Report Bot"},
	}
	gotNoActions := formatDailySummaryTelegram(noActions, "2026-12-09", bounds)
	for _, want := range []string{
		"<b>Daily summary</b>",
		"Nothing needs you.",
		"windows takes no Cyprus BZ work since 6 Dec",
		"pds18 is offline · Start time unknown",
		"<b>Delivered since the last summary · 2</b>",
		"Restore customer export · Live check unproven",
		"Rebuild dashboard · Lost",
		"Publish report · Waiting for stopped Report Bot",
	} {
		if !strings.Contains(gotNoActions.htmlText, want) {
			t.Fatalf("no-owner-actions missing %q in:\n%s", want, gotNoActions.htmlText)
		}
	}

	// Overflow > 4096 chars produces a single document message with a valid <=1024 UTF-16 caption.
	dense := noActions
	dense.OwnerActions = []contract.DailySummaryOwnerAction{
		{Text: "Install the GitLab key gradus-gitlab on windows", Href: "/questions/Q-TST-1"},
		{Text: "Finish the Claude sign-in on windows", Href: "/questions/Q-TST-2"},
	}
	dense.MoreActions = &contract.DailySummaryMoreActions{Count: 4, Href: dailySummaryOverflow}
	for i := 0; i < 120; i++ {
		dense.LostOrStopped = append(dense.LostOrStopped, contract.DailySummaryStopped{
			Title:  "Long stopped task name that forces the daily summary to overflow Telegram text limit",
			Reason: "Lost",
		})
	}
	gotDense := formatDailySummaryTelegram(dense, "2026-12-09", bounds)
	if !gotDense.payload.Document {
		t.Fatalf("expected document overflow for dense summary (html len=%d)", len(gotDense.htmlText))
	}
	if gotDense.payload.FileName != "daily-summary-2026-12-09.txt" {
		t.Fatalf("fileName = %q", gotDense.payload.FileName)
	}
	if !strings.Contains(gotDense.payload.FullBody, "Install the GitLab key gradus-gitlab on windows") ||
		!strings.Contains(gotDense.payload.FullBody, "Long stopped task name") {
		t.Fatalf("full document body missing expected entries")
	}
	if n := contract.TelegramCaptionLength(gotDense.htmlText, "HTML"); n > contract.TelegramCaptionLimit {
		t.Fatalf("document caption length %d exceeds %d", n, contract.TelegramCaptionLimit)
	}
	if !strings.Contains(gotDense.htmlText, "Install the GitLab key gradus-gitlab on windows") {
		t.Fatalf("document caption missing owner action: %s", gotDense.htmlText)
	}
}
