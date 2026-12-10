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

func TestTelegramWatchQueryEquivalenceAndScope(t *testing.T) {
	e := openTestCoordinator(t, false)
	if _, err := e.ownerStore.pool.Exec(e.ctx, `
		INSERT INTO definition (kind, id, path, head)
		VALUES ('project', 'proj-a', 'projects/proj-a', 1),
		       ('project', 'proj-b', 'projects/proj-b', 1);

		INSERT INTO session (id, project_id, title)
		VALUES ('sess-a', 'proj-a', 'Session A'),
		       ('sess-b', 'proj-b', 'Session B');

		INSERT INTO telegram_person (email, telegram_user_id, username, language)
		VALUES ('ru@example.com', 200001, 'ruuser', 'ru'),
		       ('en@example.com', 200002, 'enuser', 'en');

		-- Answered acceptance with both qp: and qp:...:resend sent to ru user -> deduplicated to 1 localize candidate;
		-- also cover resend-only card, literal :resend question ID, and project-B closure visibility.
		INSERT INTO question (id, project_id, kind, text, state, answer, answered_by, answered_at, data)
		VALUES
		  ('q-loc-dedup', 'proj-a', 'acceptance', 'Accept A', 'answered', 'accepted', 'ru@example.com', now(), '{}'::jsonb),
		  ('q-loc-resend-only', 'proj-a', 'acceptance', 'Resend only', 'answered', 'accepted', 'ru@example.com', now(), '{}'::jsonb),
		  ('q-loc-lit:resend', 'proj-a', 'acceptance', 'Literal resend id', 'answered', 'accepted', 'ru@example.com', now(), '{}'::jsonb),
		  ('q-loc-done', 'proj-a', 'acceptance', 'Already localized', 'answered', 'accepted', 'ru@example.com', now(), '{"inboxPresentation":{"summary":"x"}}'::jsonb),
		  ('q-loc-en', 'proj-a', 'acceptance', 'English user', 'answered', 'accepted', 'en@example.com', now(), '{}'::jsonb),
		  ('q-loc-b', 'proj-b', 'operator_decision', 'Product choice B', 'answered', 'A', 'ru@example.com', now(), '{"productChoice":{}}'::jsonb),
		  ('q-room', 'proj-a', 'operator_decision', 'Room Q', 'answered', 'Yes', 'ru@example.com', now(), '{}'::jsonb),
		  ('q-room-b', 'proj-b', 'operator_decision', 'Room Q B', 'answered', 'Yes', 'ru@example.com', now(), '{}'::jsonb),
		  ('q-needs', 'proj-a', 'agent_question', 'Needs Q', 'withdrawn', '', 'ru@example.com', now(), '{}'::jsonb),
		  ('q-ctx', 'proj-a', 'secret', 'Secret Q', 'answered', 'done', 'ru@example.com', now(), '{}'::jsonb),
		  ('q-rec', 'proj-a', 'acceptance', 'Rec Q', 'answered', 'accepted', 'ru@example.com', now(), '{"inboxPresentation":{"summary":"x"},"inboxRecommendation":{"option":"accepted","reason":"ok"}}'::jsonb),
		  ('q-suppressed', 'proj-a', 'operator_decision', 'Already logged', 'answered', 'Yes', 'ru@example.com', now(), '{}'::jsonb),
		  ('q-open', 'proj-a', 'operator_decision', 'Still open', 'open', NULL, NULL, NULL, '{}'::jsonb);

		INSERT INTO telegram_outbox (id, chat_id, kind, text, state, telegram_message_id, sent_at, session_id)
		VALUES
		  ('qp:q-loc-dedup', 200001, 'text', 'Card 1', 'sent', 101, now(), 'sess-a'),
		  ('qp:q-loc-dedup:resend', 200001, 'text', 'Card 1 resend', 'sent', 102, now(), 'sess-a'),
		  ('qlog:q-loc-dedup', 200001, 'edit', 'Closed', 'sent', 101, now(), 'sess-a'),
		  ('qlog:q-loc-dedup:resend', 200001, 'edit', 'Closed', 'sent', 102, now(), 'sess-a'),
		  ('qp:q-loc-resend-only:resend', 200001, 'text', 'Resend only card', 'sent', 108, now(), 'sess-a'),
		  ('qlog:q-loc-resend-only:resend', 200001, 'edit', 'Closed resend only', 'sent', 108, now(), 'sess-a'),
		  ('qp:q-loc-lit:resend', 200001, 'text', 'Literal resend id card', 'sent', 109, now(), 'sess-a'),
		  ('qlog:q-loc-lit:resend', 200001, 'edit', 'Closed literal resend', 'sent', 109, now(), 'sess-a'),
		  ('qp:q-loc-done', 200001, 'text', 'Card 2', 'sent', 103, now(), 'sess-a'),
		  ('qlog:q-loc-done:ru', 200001, 'edit', 'Closed ru', 'sent', 103, now(), 'sess-a'),
		  ('qp:q-loc-en', 200002, 'text', 'Card 3', 'sent', 104, now(), 'sess-a'),
		  ('qlog:q-loc-en', 200002, 'edit', 'Closed en', 'sent', 104, now(), 'sess-a'),
		  ('qp:q-loc-b', 200001, 'text', 'Card B', 'sent', 105, now(), 'sess-b'),
		  ('qlog:q-loc-b', 200001, 'edit', 'Closed B', 'sent', 105, now(), 'sess-b'),
		  ('q:q-room', -1001, 'text', 'Room card', 'sent', 201, now(), 'sess-a'),
		  ('q:q-room:extra', -1001, 'text', 'Ignored extra', 'sent', 202, now(), 'sess-a'),
		  ('q:q-room-b', -1002, 'text', 'Room card B', 'sent', 208, now(), 'sess-b'),
		  ('qn:q-needs:1', -1001, 'text', 'Needs card', 'sent', 203, now(), 'sess-a'),
		  ('qp:q-ctx', 200001, 'text', 'Secret card', 'sent', 204, now(), 'sess-a'),
		  ('qlog:q-ctx', 200001, 'edit', 'Can you complete the requested action in Fleet?', 'sent', 204, now(), 'sess-a'),
		  ('qp:q-rec', 200001, 'text', 'Rec card', 'sent', 205, now(), 'sess-a'),
		  ('qlog:q-rec:ru', 200001, 'edit', 'Closed without star', 'sent', 205, now(), 'sess-a'),
		  ('qp:q-suppressed', 200001, 'text', 'Suppressed card', 'sent', 206, now(), 'sess-a'),
		  ('qlog:q-suppressed:ru', 200001, 'edit', 'Already closed in ru', 'sent', 206, now(), 'sess-a'),
		  ('qp:q-open', 200001, 'text', 'Open card', 'sent', 207, now(), 'sess-a');
	`); err != nil {
		t.Fatal(err)
	}

	type locWant struct {
		id     string
		chatID int64
	}
	type editWant struct {
		editID string
		chatID int64
		msgID  int64
	}
	checkLoc := func(t *testing.T, label string, q *Request, want []locWant) error {
		t.Helper()
		loc, err := q.db().TelegramAnsweredPrivateCardsToLocalize(q.ctx())
		if err != nil {
			return err
		}
		var got []locWant
		for _, r := range loc {
			got = append(got, locWant{id: r.ID, chatID: r.ChatID})
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s localize = %+v, want %+v", label, got, want)
		}
		return nil
	}
	checkEnded := func(t *testing.T, label string, q *Request, want []editWant) error {
		t.Helper()
		ended, err := q.db().TelegramQuestionsEnded(q.ctx())
		if err != nil {
			return err
		}
		var got []editWant
		for _, r := range ended {
			got = append(got, editWant{editID: r.EditID, chatID: r.ChatID, msgID: deref64(r.TelegramMessageID)})
		}
		slices.SortFunc(got, func(a, b editWant) int { return strings.Compare(a.editID, b.editID) })
		if !slices.Equal(got, want) {
			t.Errorf("%s ended = %+v, want %+v", label, got, want)
		}
		return nil
	}

	// Coordinator scope (*): verify localization deduplication, resend-only and literal :resend IDs,
	// and ended-card edit selection including chat and original message IDs.
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		if err := checkLoc(t, "global", q, []locWant{
			{id: "q-loc-b", chatID: 200001},
			{id: "q-loc-dedup", chatID: 200001},
			{id: "q-loc-lit:resend", chatID: 200001},
			{id: "q-loc-resend-only", chatID: 200001},
		}); err != nil {
			return err
		}
		return checkEnded(t, "global", q, []editWant{
			{editID: "qend:q-room", chatID: -1001, msgID: 201},
			{editID: "qend:q-room-b", chatID: -1002, msgID: 208},
			{editID: "qend:qn:q-needs:1", chatID: -1001, msgID: 203},
			{editID: "qlog:q-ctx:context", chatID: 200001, msgID: 204},
			{editID: "qlog:q-rec:recommendation:ru", chatID: 200001, msgID: 205},
		})
	}); err != nil {
		t.Fatal(err)
	}

	// Restricted project scope (proj-a only): proj-b localization and closure rows must remain invisible under RLS.
	reqA := &Request{app: e.app, person: &Person{Email: "ru@example.com", MachineProjects: []string{"proj-a"}}}
	if err := e.app.store.Read(e.ctx, reqA, func(q *Request) error {
		if err := checkLoc(t, "scoped", q, []locWant{
			{id: "q-loc-dedup", chatID: 200001},
			{id: "q-loc-lit:resend", chatID: 200001},
			{id: "q-loc-resend-only", chatID: 200001},
		}); err != nil {
			return err
		}
		return checkEnded(t, "scoped", q, []editWant{
			{editID: "qend:q-room", chatID: -1001, msgID: 201},
			{editID: "qend:qn:q-needs:1", chatID: -1001, msgID: 203},
			{editID: "qlog:q-ctx:context", chatID: 200001, msgID: 204},
			{editID: "qlog:q-rec:recommendation:ru", chatID: 200001, msgID: 205},
		})
	}); err != nil {
		t.Fatal(err)
	}
}
