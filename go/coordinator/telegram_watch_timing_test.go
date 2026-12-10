package main

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/obs"
)

func TestTelegramWatchStageTimings(t *testing.T) {
	e := openTestCoordinator(t, false)
	origReady := telegramReady
	telegramReady = func(context.Context, *App) (bool, error) { return true, nil }
	t.Cleanup(func() { telegramReady = origReady })

	runWatch := func(t *testing.T) (*obs.Span, []string) {
		t.Helper()
		ctx, root := obs.Start(e.ctx, "pass.telegram-watch", obs.KindPass)
		var writeSpan *obs.Span
		var childNames []string
		obs.SetSink(func(s *obs.Span) {
			if s.TraceID != root.TraceID || s.SpanID == root.SpanID {
				return
			}
			childNames = append(childNames, s.Name)
			if s.Name == "telegram.watch.write" {
				writeSpan = s
			}
		})
		t.Cleanup(func() { obs.SetSink(nil) })
		err := telegramWatch(ctx, e.app)
		root.End(err)
		obs.SetSink(nil)
		if err != nil {
			t.Fatalf("telegramWatch: %v", err)
		}
		if writeSpan == nil {
			t.Fatal("missing telegram.watch.write span")
		}
		return writeSpan, childNames
	}

	requiredStages := []string{
		"room_decisions",
		"repair_cards",
		"check_delivery",
		"private_decisions",
		"localize_answered",
		"close_decisions",
		"questions_ended",
		"clear_legacy_notices",
		"milestones",
		"overlaps",
		"tx_commit",
	}

	assertStages := func(t *testing.T, write *obs.Span, wantRows int, wantRender, wantOutbox bool) {
		t.Helper()
		for _, stage := range requiredStages {
			prefix := "fleet.telegram_watch." + stage
			if got := write.Attrs[prefix+"_calls"]; got != "1" {
				t.Errorf("%s_calls = %q, want 1", prefix, got)
			}
			if got := write.Attrs[prefix+"_errors"]; got != "0" {
				t.Errorf("%s_errors = %q, want 0", prefix, got)
			}
			us, err := strconv.ParseInt(write.Attrs[prefix+"_us"], 10, 64)
			if err != nil || us < 0 {
				t.Errorf("%s_us = %q (err=%v), want non-negative integer", prefix, write.Attrs[prefix+"_us"], err)
			}
			if _, ok := write.Attrs["missing.telegram_watch_"+stage+"_us"]; ok {
				t.Errorf("unexpected missing attribute for %s", stage)
			}
		}
		if got := write.Attrs["fleet.telegram_watch.questions_ended_rows"]; got != strconv.Itoa(wantRows) {
			t.Errorf("questions_ended_rows = %q, want %d", got, wantRows)
		}
		checkOptional := func(name string, wantReached bool) {
			prefix := "fleet.telegram_watch." + name
			if wantReached {
				calls, err := strconv.Atoi(write.Attrs[prefix+"_calls"])
				if err != nil || calls < 1 {
					t.Errorf("%s_calls = %q, want >= 1", prefix, write.Attrs[prefix+"_calls"])
				}
				if _, ok := write.Attrs[prefix+"_us"]; !ok {
					t.Errorf("missing %s_us", prefix)
				}
			} else if got := write.Attrs["missing.telegram_watch_"+name+"_us"]; got != "not_reached" {
				t.Errorf("missing.telegram_watch_%s_us = %q, want not_reached", name, got)
			}
		}
		checkOptional("render", wantRender)
		checkOptional("outbox", wantOutbox)
		for k, v := range write.Attrs {
			if !strings.HasPrefix(k, "fleet.telegram_watch.") && !strings.HasPrefix(k, "missing.telegram_watch_") {
				t.Errorf("unexpected attribute key %q=%q", k, v)
			}
			upper := strings.ToUpper(v)
			if strings.Contains(upper, "SELECT") || strings.Contains(v, "q-ended-fixture") || strings.Contains(v, "fixture secret") {
				t.Errorf("attribute %q leaked restricted content: %q", k, v)
			}
		}
	}

	// Pass 1: empty database reuses the four existing child spans and records all stages.
	write1, names1 := runWatch(t)
	slices.Sort(names1)
	wantNames := []string{
		"telegram.watch.readiness",
		"telegram.watch.tx-admission",
		"telegram.watch.tx-work",
		"telegram.watch.write",
	}
	if !slices.Equal(names1, wantNames) {
		t.Errorf("child spans = %v, want %v", names1, wantNames)
	}
	assertStages(t, write1, 0, false, false)

	// Pass 2: an answered question with a sent original card exercises TelegramQuestionsEnded,
	// rendering, outbox bookkeeping, and preserves the qend edit row.
	if _, err := e.ownerStore.pool.Exec(e.ctx, `
		INSERT INTO question (id, project_id, kind, text, state, answer, answered_by, answered_at)
		VALUES ('q-ended-fixture', 'hello-world', 'operator_decision', 'fixture secret text', 'answered', 'Yes', 'owner@example.com', now());
		INSERT INTO telegram_outbox (id, chat_id, kind, text, state, telegram_message_id, sent_at)
		VALUES ('q:q-ended-fixture', -100123456, 'text', 'fixture secret text', 'sent', 777, now());
	`); err != nil {
		t.Fatal(err)
	}
	write2, names2 := runWatch(t)
	slices.Sort(names2)
	if !slices.Equal(names2, wantNames) {
		t.Errorf("pass 2 child spans = %v, want %v", names2, wantNames)
	}
	assertStages(t, write2, 1, true, true)

	var editState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM telegram_outbox WHERE id = 'qend:q-ended-fixture'`).Scan(&editState); err != nil {
		t.Fatalf("expected qend outbox row: %v", err)
	}
	if editState != "pending" {
		t.Errorf("qend outbox state = %q, want pending", editState)
	}
}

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
