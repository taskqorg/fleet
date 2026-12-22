package main

import (
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestTelegramPhotoCardCaptionLimit(t *testing.T) {
	body := "Q-T1 · Fleet\n\n**Warning & evidence**\n\n" + strings.Repeat("界🙂&", 600) + "\n\n✓ Selected: Header"
	for _, plain := range []bool{false, true} {
		caption, mode := telegramFitPhotoCaption(body, true, plain)
		actual := contract.TelegramCaptionText(caption, mode)
		if size := contract.TelegramCaptionLength(caption, mode); size > 1024 || size < 1020 {
			t.Fatalf("caption used %d units", size)
		}
		if !strings.HasPrefix(actual, "Q-T1 · Fleet\n\nWarning & evidence") ||
			!strings.HasSuffix(actual, "…\n\n✓ Selected: Header") {
			t.Fatalf("caption lost its header, context or answer: %q", actual)
		}
	}
	exact := strings.Repeat("&", 1024)
	if caption, mode := telegramFitPhotoCaption(exact, false, false); mode != "HTML" || contract.TelegramCaptionText(caption, mode) != exact {
		t.Fatal("escaped entities counted against the visible limit")
	}
	const reminder = "Still waiting for your decision · T-1"
	summary := strings.Repeat("This keeps the warning visible. ", 12) + "Where should it go?"
	long := strings.Join([]string{"Q-T1 · Fleet", summary,
		"1. Sidebar " + strings.Repeat("inventory ", 200), "2. Header " + strings.Repeat("visibility ", 200),
		"Without a decision the release waits.", reminder}, "\n\n")
	caption, mode := telegramFitPhotoCaption(long, true, false)
	for _, mustKeep := range []string{summary, "1. Sidebar", "2. Header", "Without a decision the release waits.", reminder} {
		if !strings.Contains(caption, mustKeep) {
			t.Fatalf("caption compaction lost %q", mustKeep)
		}
	}
	if size := contract.TelegramCaptionLength(caption, mode); size > 1024 {
		t.Fatalf("compacted decision caption has %d units", size)
	}
	russianReminder := say("ru", "decisionReminder", "T-1, T-2, T-3")
	o := db.TelegramOutbox{ID: "qcopy:invented", Text: strings.TrimSuffix(long, reminder) + russianReminder}
	wire := telegramPhotoPresentation(o, tgMarkup{}, nil, "invented", "en", false)
	if !strings.HasSuffix(wire.Caption, russianReminder) {
		t.Fatalf("language change lost the queued reminder or its task codes: %q", wire.Caption)
	}
}
