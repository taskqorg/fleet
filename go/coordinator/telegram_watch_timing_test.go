package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"fleet/obs"
)

func TestTelegramWatchTimingsOmitRowsOnQueryError(t *testing.T) {
	var timings telegramWatchTimings
	timings.stages[telegramWatchQuestionsEnded].record(time.Now(), errors.New("boom"))
	_, span := obs.Start(context.Background(), "telegram.watch.write", obs.KindCheck)
	timings.setAttrs(span)
	if _, ok := span.Attrs["fleet.telegram_watch.questions_ended_rows"]; ok {
		t.Errorf("questions_ended_rows should be omitted when all calls failed, got %q", span.Attrs["fleet.telegram_watch.questions_ended_rows"])
	}
	if got := span.Attrs["fleet.telegram_watch.questions_ended_errors"]; got != "1" {
		t.Errorf("questions_ended_errors = %q, want 1", got)
	}
	if got := span.Attrs["missing.telegram_watch_tx_commit_us"]; got != "not_reached" {
		t.Errorf("missing.telegram_watch_tx_commit_us = %q, want not_reached", got)
	}
}
