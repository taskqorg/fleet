package main

import (
	"strings"

	"testing"

	"fleet/coordinator/db"
)

func TestTaskFailureTriageCardPreservesUnspacedReason(t *testing.T) {
	reason := strings.Repeat("接続失敗", 300)
	card := telegramTaskFailureCard(db.TelegramPrivateDecisionsRow{Text: reason}, &taskFailureTriage{}, "en", "q:", true)
	if !strings.HasPrefix(reason, strings.TrimSuffix(card.Details, "…")) || len([]rune(card.Details)) != 600 {
		t.Fatalf("expected a readable failure excerpt, got %q", card.Details)
	}
}
