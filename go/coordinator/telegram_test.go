package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

func (e *testCoordEnv) telegramPass(t *testing.T, queue string) {
	t.Helper()
	if err := kitOf(e.app).passQueue(e.ctx, kitQueueNamed(queue)); err != nil {
		t.Fatalf("%s: %v", queue, err)
	}
}

func (e *testCoordEnv) telegramUpdate(t *testing.T, id string) db.TelegramUpdate {
	t.Helper()
	var u db.TelegramUpdate
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) { u, err = q.db().TelegramUpdateGet(q.ctx(), id); return err }); err != nil {
		t.Fatal(err)
	}
	return u
}

func TestTelegramChunksKeepEveryRune(t *testing.T) {
	long := strings.Repeat("строка текста\n", 700)
	parts := chunks(long, telegramChunk)
	if len(parts) < 2 {
		t.Fatal("not split")
	}
	total := 0
	for _, p := range parts {
		if n := len([]rune(p)); n > telegramChunk {
			t.Fatalf("part of %d runes", n)
		}
		total += len([]rune(strings.ReplaceAll(p, "\n", "")))
	}
	if total != len([]rune(strings.ReplaceAll(long, "\n", ""))) {
		t.Fatal("runes lost")
	}
}

func TestTelegramMessageLink(t *testing.T) {
	for _, c := range []struct {
		chat, thread, msg int64
		want              string
	}{
		{-1003995096980, 3, 42, "https://t.me/c/3995096980/3/42"},
		{-1003995096980, 0, 42, "https://t.me/c/3995096980/42"},
		{134142744, 0, 42, ""},
	} {
		if got := telegramMessageLink(c.chat, c.thread, c.msg); got != c.want {
			t.Errorf("%d/%d/%d: %q, want %q", c.chat, c.thread, c.msg, got, c.want)
		}
	}
}

func TestTelegramStatusPing(t *testing.T) {
	for text, want := range map[string]bool{"So?": true, "??": true, "sooo?": true, "ну?": true, "Что там?": true, "is it live?": true,
		"so all is live?": true, "make mockup": false, "show mobile also": false, "so ull do it or?": false, "ok": false} {
		if isStatusPing(text) != want {
			t.Errorf("%q: %v", text, !want)
		}
	}
}

func TestTelegramPlainHasNoMarks(t *testing.T) {
	if got := tgPlain("**1.261125.63** see [PR](https://x/1) and `code`"); got != "1.261125.63 see PR (https://x/1) and code" {
		t.Fatal(got)
	}
}

func TestTelegramApprovalText(t *testing.T) {
	for text, want := range map[string]bool{"good u can live": true, "Go live": true, "live it, works": true, "use it i allow": true, "давай": true,
		"выкатывай": true, "not now": false, "don't release it yet": false, "не выкатывай": false, "make mockup": false, "show mobile also": false} {
		if isApprovalText(text) != want {
			t.Errorf("%q: %v", text, !want)
		}
	}
}

// One registry drives dispatch, /help and the menu: every command reads in every language Fleet speaks, fits the
// menu's limits, and /help lists exactly the commands a chat kind offers.
func TestTelegramCommandRegistry(t *testing.T) {
	name := regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
	seen := map[string]bool{}
	for _, c := range telegramCommands {
		if !name.MatchString(c.name) || seen[c.name] || c.run == nil {
			t.Errorf("command %q: bad name, repeated or without a handler", c.name)
		}
		seen[c.name] = true
		for lang := range telegramWords {
			w, ok := c.words[lang]
			if !ok || w.does == "" || utf8.RuneCountInString(w.does) > 256 {
				t.Errorf("command %s: no or too long words in %s", c.name, lang)
			}
		}
	}
	for lang := range telegramWords {
		for _, key := range []string{"helpIntro", "helpTail", "noRun", "stopped", "runStoppedReply", "statusStopped", "version", "newHome", "noNeeds"} {
			if telegramWords[lang][key] == "" {
				t.Errorf("%s: no word %s", lang, key)
			}
		}
		for _, kind := range []string{"private", "supergroup"} {
			help := telegramHelp(lang, kind)
			for _, c := range telegramCommands {
				listed := strings.Contains(help, "- /"+c.name)
				if listed != (!c.hidden && tgCommandIn(&c, kind)) {
					t.Errorf("%s %s: /help lists /%s = %v", lang, kind, c.name, listed)
				}
				if telegramCommandFor(c.name, kind) == nil == tgCommandIn(&c, kind) {
					t.Errorf("%s: dispatch of /%s disagrees with where it works", kind, c.name)
				}
			}
		}
	}
	if !strings.Contains(telegramHelp("ru", "private"), "/new: начать новый разговор") || strings.Contains(telegramHelp("ru", "supergroup"), "/new") {
		t.Error("ru help: /new is offered only in private chats")
	}
}

func TestTelegramMenuPublication(t *testing.T) {
	e := openTestCoordinator(t, false)
	if _, err := e.ownerStore.pool.Exec(e.ctx, `
		INSERT INTO telegram_person (email, telegram_user_id, language) VALUES
		  ('ann@example.com', 42, 'ru'), ('bob@example.com', 43, 'en');
		INSERT INTO telegram_room (id, chat_id, thread_id, kind) VALUES
		  ('-100:0', -100, 0, 'supergroup'), ('-100:3', -100, 3, 'supergroup'),
		  ('-200:0', -200, 0, 'group'), ('-300:0', -300, 0, 'supergroup'),
		  ('-400:0', -400, 0, 'channel'), ('42:0', 42, 0, 'private');
	`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, rejection, wantReason, wantError string
		wantStreak                             int
	}{
		{"unavailable member", "Bad Request: USER_ID_INVALID", "user-id-invalid", "", 0},
		{"invalid command", "Bad Request: BOT_COMMAND_INVALID", "command-invalid", "telegram: command menu rejected (HTTP 400, command-invalid)", 1},
		{"unknown rejection", "Bad Request: BOT_COMMAND_INVALID (invented private payload)", "unknown", "telegram: command menu rejected (HTTP 400, unknown)", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := telegramCall
			t.Cleanup(func() { telegramCall = original })
			type target struct {
				scope tgScope
				lang  string
			}
			calls := map[target]int{}
			telegramCall = func(_ context.Context, _ *App, tool string, args any) contract.CallLine {
				var payload struct {
					Commands     []struct{ Command, Description string }
					Scope        tgScope
					LanguageCode string `json:"language_code"`
				}
				if err := json.Unmarshal(jsonBytes(args), &payload); err != nil {
					t.Fatal(err)
				}
				if tool != "set_my_commands" || len(payload.Commands) == 0 || len(payload.Commands) > 100 ||
					payload.Commands[0].Command == "" || payload.Commands[0].Description == "" {
					t.Fatalf("unexpected menu call %s: %+v", tool, payload)
				}
				scope := payload.Scope
				calls[target{scope, payload.LanguageCode}]++
				description := ""
				status, code := int64(400), "http-400"
				switch {
				case scope.Type == "chat" && scope.ChatID == 42:
					description = "Bad Request: private chat not found"
				case scope.ChatID == -200:
					description = "Bad Request: group chat was upgraded to a supergroup chat"
				case scope.ChatID == -300:
					status, code = 403, "http-403"
					description = "Forbidden: bot was kicked from the supergroup chat"
				case scope.ChatID == -100 && scope.UserID == 42:
					description = tc.rejection
				}
				if description != "" {
					return contract.CallLine{CallId: "test-menu", Status: status, Outcome: contract.CallOutcomeError, ErrorCode: &code,
						Output: jsonBytes(map[string]any{"ok": false, "description": description})}
				}
				return contract.CallLine{Status: 200, Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"ok":true,"result":true}`)}
			}
			// Recreate the old persisted backoff for an already recognized missing target.
			scope := tgScope{Type: "chat", ChatID: 42}
			targetID := telegramMenuTarget(scope, "").cause()
			if _, err := e.ownerStore.pool.Exec(e.ctx, `
				INSERT INTO provider_poll_backoff (id, status, streak, skip_reason, retry_at)
				VALUES ($1, 400, 3, 'missing-chat', now() + interval '1 hour')
			`, targetID); err != nil {
				t.Fatal(err)
			}
			ctx, poll := obs.Start(e.ctx, "pass.telegram-poll", obs.KindPass)
			var rejected []*obs.Span
			obs.SetSink(func(s *obs.Span) {
				if s.TraceID == poll.TraceID && s.Name == "telegram.poll.menu-rejection" {
					rejected = append(rejected, s)
				}
			})
			t.Cleanup(func() { obs.SetSink(nil) })
			err := telegramMenu(ctx, e.app, tgMenuBot{})
			if (tc.wantError == "" && err != nil) || (tc.wantError != "" && (err == nil || err.Error() != tc.wantError)) {
				t.Errorf("menu error = %v, want %q", err, tc.wantError)
			}
			wantRejections := map[string]map[string]string{
				"private-chat-not-found": {"fleet.telegram_menu.scope": "chat", "http.status_code": "400"},
				"group-upgraded":         {"fleet.telegram_menu.scope": "chat_member", "http.status_code": "400"},
				"bot-kicked":             {"fleet.telegram_menu.scope": "chat_member", "http.status_code": "403"},
				tc.wantReason:            {"fleet.telegram_menu.scope": "chat_member", "http.status_code": "400"},
			}
			for _, s := range rejected {
				reason := s.Attrs["fleet.telegram_menu.reason"]
				want, ok := wantRejections[reason]
				if ok {
					want["fleet.telegram_menu.reason"] = reason
				}
				if !ok || !maps.Equal(s.Attrs, want) || s.ParentSpanID != poll.SpanID || s.Kind != obs.KindCheck {
					t.Errorf("unexpected rejection span %s %v", s.Kind, s.Attrs)
				}
				delete(wantRejections, reason)
			}
			if len(wantRejections) != 0 {
				t.Errorf("missing rejection spans: %v", wantRejections)
			}
			// The same member is used in each case. Only unexpected rejections advance the streak.
			member := telegramMenuTarget(tgScope{Type: "chat_member", ChatID: -100, UserID: 42}, "").cause()
			var streak int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((SELECT streak FROM provider_poll_backoff WHERE id=$1), 0)`, member).Scan(&streak); err != nil || streak != tc.wantStreak {
				t.Errorf("member rejection streak = %d, want %d, query error %v", streak, tc.wantStreak, err)
			}
			var pending int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM provider_poll_backoff WHERE id=$1`, targetID).Scan(&pending); err != nil || pending != 0 {
				t.Errorf("settled missing target has %d backoff rows, query error %v", pending, err)
			}
			want := map[target]int{
				{scope: tgScope{Type: "chat", ChatID: 42}}:                      1,
				{scope: tgScope{Type: "chat", ChatID: 43}}:                      1,
				{scope: tgScope{Type: "chat_member", ChatID: -100, UserID: 42}}: 1,
				{scope: tgScope{Type: "chat_member", ChatID: -100, UserID: 43}}: 1,
				{scope: tgScope{Type: "chat_member", ChatID: -200, UserID: 42}}: 1,
				{scope: tgScope{Type: "chat_member", ChatID: -300, UserID: 42}}: 1,
			}
			for _, scope := range []string{"all_private_chats", "all_group_chats"} {
				for _, lang := range []string{"", "en", "ru"} {
					want[target{tgScope{Type: scope}, lang}] = 1
				}
			}
			if !maps.Equal(calls, want) {
				t.Errorf("menu calls = %v, want %v", calls, want)
			}
		})
	}
}

// The startup menu keeps valid menus and learns only exact missing chats across restarts.
func TestTelegramMenuUnavailableChats(t *testing.T) {
	e := openTestCoordinator(t, false)
	if _, err := e.ownerStore.pool.Exec(e.ctx, `
		INSERT INTO telegram_person (email, telegram_user_id, language) VALUES
		  ('owner@trial.test', 42, 'ru'), ('member@trial.test', 43, 'en');
		INSERT INTO telegram_room (id, chat_id, thread_id, kind) VALUES
		  ('-100:0', -100, 0, 'supergroup'), ('-200:0', -200, 0, 'group'), ('-300:0', -300, 0, 'group');
	`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_GATEWAY_URL", "")
	originalCall, originalBinding := telegramCall, telegramPollBinding
	resetMenu := func() {
		telegramHealth.Lock()
		telegramHealth.botID = 0
		telegramHealth.botUsername = ""
		telegramHealth.botKey, telegramHealth.menuKeySet = "", ""
		telegramHealth.Unlock()
		telegramMenuStale(true)
	}
	t.Cleanup(func() {
		telegramCall, telegramPollBinding = originalCall, originalBinding
		resetMenu()
		telegramNote("")
	})
	activeKey, replyKey := "invented-first-key", "invented-first-key"
	telegramPollBinding = func(context.Context, *App) (db.TelegramPollBindingRow, error) {
		return db.TelegramPollBindingRow{Ready: true, KeySet: activeKey, Fingerprint: activeKey}, nil
	}
	botID := int64(987)
	calls := map[int64]int{}
	var refuseChat int64
	var refuseIdentity bool
	var refreshDuringRefusal bool
	var menuReplyKey string
	unavailable := map[int64]bool{42: true, -100: true, -200: true}
	telegramCall = func(_ context.Context, _ *App, tool string, args any) contract.CallLine {
		switch tool {
		case "get_me":
			if refuseIdentity {
				return contract.CallLine{Outcome: contract.CallOutcomeError}
			}
			return contract.CallLine{Outcome: contract.CallOutcomeOk, KeyFingerprint: ptr(replyKey), Output: jsonBytes(map[string]any{
				"ok": true, "result": tgUser{ID: botID, Username: "fixture_bot"},
			})}
		case "set_my_commands":
			chatID := args.(tgArgs).Scope.(tgScope).ChatID
			calls[chatID]++
			key := or(menuReplyKey, replyKey)
			if refuseChat != 0 && chatID == refuseChat {
				if refreshDuringRefusal {
					telegramMenuStale(false)
				}
				code := "http-400"
				return contract.CallLine{CallId: "fixture-menu", KeyFingerprint: &key, Status: 400, Outcome: contract.CallOutcomeError,
					ErrorCode: &code, Output: json.RawMessage(`{"ok":false,"description":"Bad Request: BOT_COMMAND_INVALID"}`)}
			}
			if unavailable[chatID] {
				code := "http-400"
				return contract.CallLine{CallId: "fixture-menu", KeyFingerprint: &key, Status: 400, Outcome: contract.CallOutcomeError,
					ErrorCode: &code, Output: json.RawMessage(`{"ok":false,"description":"Bad Request: chat not found"}`)}
			}
			return contract.CallLine{CallId: "fixture-menu", KeyFingerprint: &key, Status: 200, Outcome: contract.CallOutcomeOk,
				Output: json.RawMessage(`{"ok":true,"result":true}`)}
		default:
			t.Fatalf("unexpected call %s", tool)
			return contract.CallLine{}
		}
	}
	checkPoll := func(label string, restart bool, want map[int64]int) *obs.Span {
		t.Helper()
		if restart {
			resetMenu()
		}
		clear(calls)
		ctx, span := obs.Start(e.ctx, "pass.telegram-poll", obs.KindPass)
		if err := telegramPoll(ctx, e.app); err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if !maps.Equal(calls, want) {
			t.Errorf("%s calls = %v, want %v", label, calls, want)
		}
		return span
	}
	all := map[int64]int{0: 6, 42: 1, 43: 1, -100: 1, -200: 1, -300: 2}
	defaultsAndValid := map[int64]int{0: 6, 43: 1, -300: 2}
	checkPoll("first startup", true, all)
	checkPoll("one rejection leaves a second startup eligible", true, all)
	trace := checkPoll("confirmed targets are skipped after restart", true, defaultsAndValid)
	if trace.Attrs["fleet.telegram_menu.skipped_groups"] != "2" || trace.Attrs["fleet.telegram_menu.skipped_private_chats"] != "1" {
		t.Errorf("startup skips = %v, want two groups and one private chat", trace.Attrs)
	}
	refuseChat = 43
	trace = checkPoll("private refusal aborts before reaching group scopes", true, map[int64]int{43: 1})
	if trace.Attrs["fleet.telegram_menu.skipped_groups"] != "0" {
		t.Errorf("early abort skip count = %v, want zero groups", trace.Attrs)
	}
	refuseChat = 0
	// An old queued message is not evidence that a rejected chat has returned.
	record := func(id, chatID, date int64, kind string) {
		t.Helper()
		raw := jsonBytes(tgUpdate{UpdateID: id, Message: &tgMessage{
			MessageID: id, Date: date, Chat: tgChat{ID: chatID, Type: kind}, From: &tgUser{ID: 42}, Text: "/help",
		}})
		if err := telegramRecordUpdates(e.ctx, e.app, botID, time.Now(), []json.RawMessage{raw}, nil); err != nil {
			t.Fatal(err)
		}
	}
	record(1, -100, time.Now().Add(-time.Hour).Unix(), "supergroup")
	checkPoll("old activity leaves targets skipped", true, defaultsAndValid)

	renameEvidence := func(from, to string) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, "ALTER TABLE "+from+" RENAME TO "+to); err != nil {
			t.Fatal(err)
		}
	}
	delete(unavailable, -100)
	renameEvidence("telegram_menu_missing", "fixture_unavailable_menu")
	record(2, -100, time.Now().Unix(), "supergroup")
	checkPoll("recovery failure leaves menu work pending", false, map[int64]int{})
	e.telegramPass(t, "telegram-intake")
	renameEvidence("fixture_unavailable_menu", "telegram_menu_missing")
	if u := e.telegramUpdate(t, "tg:2"); u.Outcome != "command" {
		t.Fatalf("fresh message intake = %s, want command", u.Outcome)
	}
	checkPoll("fresh group message restores both member menus on the next poll", false,
		map[int64]int{0: 6, 43: 1, -100: 2, -300: 2})

	delete(unavailable, 42)
	record(3, 42, time.Now().Unix(), "private")
	checkPoll("fresh private message survives restart before refresh", true,
		map[int64]int{0: 6, 42: 1, 43: 1, -100: 2, -300: 2})

	unavailable[42] = true
	recovered := map[int64]int{0: 6, 42: 1, 43: 1, -100: 2, -300: 2}
	checkPoll("fresh private rejection", true, recovered)
	delete(unavailable, 42)
	checkPoll("success clears the first rejection", true, recovered)
	unavailable[42] = true
	checkPoll("new first rejection remains eligible", true, recovered)
	checkPoll("new second rejection remains eligible", true, recovered)
	privateSkipped := map[int64]int{0: 6, 43: 1, -100: 2, -300: 2}
	checkPoll("private is confirmed missing again", true, privateSkipped)
	personSet := func(req contract.TelegramPersonSetRequest) {
		t.Helper()
		if status, body := e.callJSON(t, "POST", "/api/ops/telegram_person_set", req, e.ownerHeaders()); status != 200 {
			t.Fatalf("telegram_person_set = %d %v", status, body)
		}
	}
	personSet(contract.TelegramPersonSetRequest{Language: ptr("en")})
	checkPoll("language-only change preserves the skip", false, privateSkipped)
	personSet(contract.TelegramPersonSetRequest{Unlink: ptr(true)})
	personSet(contract.TelegramPersonSetRequest{TelegramUserId: ptr(int64(42))})
	delete(unavailable, 42)
	checkPoll("new private binding restores eligibility", false, recovered)

	// A real refusal still waits ten minutes if another chat returns meanwhile.
	refuseChat = -300
	refreshDuringRefusal = true
	checkPoll("real refusal with concurrent refresh", true, map[int64]int{0: 6, 42: 1, 43: 1, -100: 2, -300: 2})
	telegramHealth.Lock()
	retryAt := telegramHealth.menuRetryAt
	telegramHealth.Unlock()
	if remaining := time.Until(retryAt); remaining < 9*time.Minute || remaining > 10*time.Minute {
		t.Fatalf("real refusal retry in %s, want ten minutes", remaining)
	}
	record(4, -200, time.Now().Unix(), "group")
	refuseChat, refreshDuringRefusal = 0, false
	checkPoll("activity keeps the refusal retry", false, map[int64]int{})
	checkPoll("one renewed rejection for returning group", true,
		map[int64]int{0: 6, 42: 1, 43: 1, -100: 2, -200: 1, -300: 2})
	checkPoll("second renewed rejection for returning group", true,
		map[int64]int{0: 6, 42: 1, 43: 1, -100: 2, -200: 1, -300: 2})

	// Discover the replacement group through normal intake with a running coordinator.
	record(5, -201, time.Now().Unix(), "supergroup")
	e.telegramPass(t, "telegram-intake")
	checkPoll("replacement chat discovered through intake", false,
		map[int64]int{0: 6, 42: 1, 43: 1, -100: 2, -300: 2, -201: 2})
	if status, body := e.callJSON(t, "POST", "/api/ops/telegram_room_set",
		contract.TelegramRoomSetRequest{ChatId: ptr(int64(-202))}, e.ownerHeaders()); status != 200 {
		t.Fatalf("telegram_room_set = %d %v", status, body)
	}
	checkPoll("room set refreshes the new group", false,
		map[int64]int{0: 6, 42: 1, 43: 1, -100: 2, -300: 2, -201: 2, -202: 2})

	// During adoption the gateway may still answer with the previous key.
	// The old bot's confirmed skip must be ineligible with the new binding.
	activeKey = "invented-next-key"
	refuseIdentity = true
	attemptedIntake := false
	obs.SetSink(func(span *obs.Span) {
		attemptedIntake = attemptedIntake || span.Name == "telegram.poll.offset-read"
	})
	checkPoll("failed identity refresh still enters intake preparation", false, map[int64]int{})
	obs.SetSink(nil)
	if !attemptedIntake {
		t.Error("cached bot identity refresh failure stopped polling")
	}
	refuseIdentity = false
	replacement := map[int64]int{0: 6, 42: 1, 43: 1, -100: 2, -200: 1, -300: 2, -201: 2, -202: 2}
	checkPoll("unconfirmed gateway binding", false, replacement)
	replyKey = activeKey
	botID++
	checkPoll("replacement bot without coordinator restart", false, replacement)
	menuReplyKey = "invented-first-key"
	checkPoll("a rejection from another key does not confirm the new bot's chat", true, replacement)
	menuReplyKey = ""
	checkPoll("the new bot still gets its second eligible attempt", true, replacement)
}

func TestTelegramNewWorkCue(t *testing.T) {
	for text, want := range map[string]bool{"Новая задача: сколько вопросов": true, "Другой вопрос: сколько всего": true, "new task: x": true,
		"Another thing": true, "А какая из этих трёх самая старая?": false, "show mobile also": false, "newsletter draft": false} {
		if newWorkCue.MatchString(strings.ToLower(text)) != want {
			t.Errorf("%q: %v", text, !want)
		}
	}
}

func TestTelegramBackReference(t *testing.T) {
	for text, want := range map[string]bool{"А какая из этих трёх самая старая?": true, "а его когда закрыли?": true, "which of them is oldest?": true,
		"Сколько хостов онлайн?": false, "how many hosts are online?": false, "этаж": false} {
		if backReference.MatchString(strings.ToLower(text)) != want {
			t.Errorf("%q: %v", text, !want)
		}
	}
}

func TestTelegramForceNewWork(t *testing.T) {
	for text, want := range map[string]bool{"Новая задача: какие варианты приёма платежей": true, "Другой вопрос: сколько всего": true,
		"New task: list hosts": true, "новый дизайн шапки": false, "А какая из этих новая?": false} {
		if forceNewWork.MatchString(strings.ToLower(text)) != want {
			t.Errorf("%q: %v", text, !want)
		}
	}
	if got := workTitle(forceNewWork.ReplaceAllString("Новая задача: какие варианты оплаты", "")); got != "какие варианты оплаты" {
		t.Errorf("title %q", got)
	}
}

// FLT-82: the roomless decision uses the linked person's scope, respects their
// settings, and settles through the same answer path as Fleet.
func TestTelegramPrivateDecisionFlow(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const chat int64 = 918001 // invented
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, nil, fn); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO telegram_person(email,telegram_user_id,language) VALUES ($1,$2,'ru')`, testOwnerEmail, chat)
	exec(`INSERT INTO telegram_room(id,chat_id,thread_id,kind) VALUES ($1,$2,0,'private')`, telegramRoomID(chat, 0), chat)
	exec(`INSERT INTO task(id,project_id,title,state,wait_reason,directed_by) VALUES ('tg-choice-task','hello-world','Choose','waiting','question',$1)`, testOwnerEmail)

	ask := func(request string, task string) string {
		t.Helper()
		var result contract.QuestionAskReply
		body := doc{"projectId": "hello-world", "requestId": request, "text": "Какую подпись используем?",
			"choice": doc{"decision": "Какую подпись используем?", "onSilence": "Текущая подпись остаётся.",
				"options": []string{"A", "B"}, "optionDetails": doc{
					"A": doc{"label": "Краткая подпись", "effect": "Показывает название без объяснения."},
					"B": doc{"label": "Полная подпись", "effect": "Показывает определение из глоссария."},
				}, "recommendation": doc{"option": "B", "reason": "Совпадает с глоссарием."}}}
		if task != "" {
			body["taskId"] = task
		}
		e.opInto(t, "question_ask", body, h, &result)
		return result.Id
	}
	id := ask("tg-choose", "tg-choice-task")
	exec(`UPDATE question SET data=data||'{"humanOnly":true}'::jsonb WHERE id=$1`, id)
	exec(`INSERT INTO question(id,kind,project_id,text,options,addressed_to) VALUES
	 ('tg-bot-question','operator_decision','hello-world','Bot decision','["A","B"]','bot:fixture')`)
	settings := func(patch doc) contract.PersonSettings {
		t.Helper()
		var result contract.PersonSettings
		e.opInto(t, "person_settings_set", doc{"telegramNotify": patch}, h, &result)
		return result
	}
	checkCard := func(now time.Time, want bool) {
		t.Helper()
		write(func(q *Request) error {
			if err := telegramPrivateDecisions(q, now); err != nil {
				return err
			}
			card, err := q.db().TelegramOutboxGet(q.ctx(), "qp:"+id)
			if !want {
				if !errors.Is(err, pgx.ErrNoRows) {
					t.Fatalf("suppressed card present: %s, %v", card.ID, err)
				}
				return nil
			}
			if err != nil {
				return err
			}
			if card.ChatID != chat || !strings.Contains(card.Text, "Совпадает с глоссарием.") ||
				!strings.Contains(string(card.Payload), "На доработку") ||
				strings.Index(string(card.Payload), "qp:"+id+":1") < strings.Index(string(card.Payload), "qp:"+id+":0") {
				t.Fatalf("incorrect private decision card: %s, %s", card.Text, card.Payload)
			}
			_, err = q.db().TelegramOutboxGet(q.ctx(), "qp:tg-bot-question")
			if !errors.Is(err, pgx.ErrNoRows) {
				t.Fatal("bot-addressed question entered the inbox")
			}
			return nil
		})
	}
	update := func(number int64, payload tgUpdate) string {
		t.Helper()
		id := fmt.Sprintf("tg:%d", number)
		write(func(q *Request) error {
			_, err := q.db().TelegramUpdateAdd(q.ctx(), db.TelegramUpdateAddParams{ID: id, UpdateID: number, Payload: jsonBytes(payload)})
			return err
		})
		e.telegramPass(t, "telegram-intake")
		return id
	}
	now := time.Now().Truncate(time.Minute)
	quiet := doc{"start": now.Add(-time.Hour).UTC().Format("15:04"), "end": now.Add(time.Hour).UTC().Format("15:04"), "timezone": "UTC"}
	private := tgChat{ID: chat, Type: "private"}
	sender := tgUser{ID: chat}
	command := update(500, tgUpdate{Message: &tgMessage{MessageID: 100, From: &sender, Chat: private, Text: "/notify choice off"}})
	if result := e.telegramUpdate(t, command); result.Outcome != "command" {
		t.Fatalf("/notify outcome = %q", result.Outcome)
	}
	var prefs contract.PersonSettings
	e.opInto(t, "person_settings_get", doc{}, h, &prefs)
	if deref(prefs.TelegramNotify.Choice) != "off" {
		t.Fatal("/notify did not write through person settings")
	}
	write(func(q *Request) error {
		menu, err := q.db().TelegramOutboxGet(q.ctx(), "notify:"+command)
		if err == nil && !strings.Contains(string(menu.Payload), "Выбор · Выкл.") {
			t.Fatal("/notify did not show the saved mode")
		}
		return err
	})
	checkCard(now, false)
	settings(doc{"choice": "instant", "quietHours": quiet})
	checkCard(now, false)
	checkCard(now.Add(time.Hour), true)
	checkCard(now.Add(time.Hour), true)

	// Move the synthetic card to the state Telegram records when it accepts
	// a send. Drive the real intake queue with the linked person's callback.
	const message int64 = 101
	exec(`UPDATE telegram_outbox SET state='sent',telegram_message_id=$2,sent_at=$3 WHERE id=$1`, "qp:"+id, message, now)
	write(func(q *Request) error {
		for range 2 {
			if err := telegramPrivateDecisions(q, now.Add(2*time.Hour)); err != nil {
				return err
			}
		}
		reminder, err := q.db().TelegramOutboxGet(q.ctx(), "qrem:"+id)
		if err != nil {
			return err
		}
		if reminder.EditMessageID == nil || *reminder.EditMessageID != message {
			t.Fatal("reminder did not edit the original card")
		}
		return nil
	})
	exec(`UPDATE question SET addressed_to='agents@trial.test' WHERE id=$1`, id)
	raw := jsonBytes(tgUpdate{UpdateID: 501, CallbackQuery: &tgCallback{
		ID: "fixture-tap", From: tgUser{ID: chat}, Message: &tgMessage{MessageID: message, Chat: tgChat{ID: chat, Type: "private"}},
		Data: "qp:" + id + ":1",
	}})
	acks := 0
	for range 2 {
		err := telegramRecordUpdates(e.ctx, e.app, 0, time.Now(), []json.RawMessage{raw}, func(_ context.Context, args tgArgs) contract.CallLine {
			acks++
			if row := e.telegramUpdate(t, "tg:501"); row.Outcome != "" || args.CallbackQueryID != "fixture-tap" || args.Text != nil {
				t.Fatal("acknowledgment must follow the journal commit and precede the answer")
			}
			return contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"ok":true,"result":true}`)}
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if acks != 1 {
		t.Fatalf("callback acknowledgments = %d", acks)
	}

	e.telegramPass(t, "telegram-intake")
	if update := e.telegramUpdate(t, "tg:501"); update.Outcome != "answered" {
		t.Fatalf("callback outcome = %q", update.Outcome)
	}
	write(func(q *Request) error {
		question, err := q.db().TaskQuestion(q.ctx(), id)
		if err != nil {
			return err
		}
		if question.State != db.QuestionStateAnswered || deref(question.Answer) != "B" || deref(question.AnsweredBy) != testOwnerEmail {
			t.Fatal("answer did not settle as the linked Fleet person")
		}
		task, err := taskLoad(q, "tg-choice-task")
		if err != nil {
			return err
		}
		if task.State == db.TaskStateWaiting && deref(task.WaitReason) == "question" {
			t.Fatal("answer left the task blocked on the question")
		}
		edits, err := q.db().TelegramQuestionsEnded(q.ctx())
		if err != nil {
			return err
		}
		if len(edits) != 1 || edits[0].EditID != "qlog:"+id {
			t.Fatal("answer did not target the original card")
		}
		text, keys, err := telegramPrivateDecisionEnd(q, edits[0])
		if err != nil {
			return err
		}
		if !strings.Contains(text, "Какую подпись используем?") || !strings.Contains(text, "Выбрано: 2 · Полная подпись · ") ||
			edits[0].AnsweredAt == nil || !strings.Contains(text, edits[0].AnsweredAt.UTC().Format("UTC 15:04")) ||
			strings.Contains(text, edits[0].AnsweredAt.UTC().Format(time.RFC3339)) ||
			strings.Contains(string(jsonBytes(keys)), "callback_data") {
			t.Fatalf("answered card lost decision context or kept answer buttons: %q", text)
		}
		return nil
	})
	// Old roomless cards may have been answered before any Russian copy arrived.
	exec(`INSERT INTO bot(id, project_id, director, revision) VALUES ('tg-duty','hello-world',$1,1)`, testOwnerEmail)
	exec(`INSERT INTO execution(id, kind, state, observation, bot_id, directed_by)
		VALUES ('tg-localizer','agent_run','running','confirmed','tg-duty',$1)`, testOwnerEmail)
	exec(`INSERT INTO telegram_outbox(id, chat_id, kind, edit_message_id, text, state)
		VALUES ('qlog:'||$1,$2,'edit',$3,'Earlier answer history','sent')`, id, chat, message)
	write(func(q *Request) error {
		candidates, err := q.db().TelegramAnsweredPrivateCardsToLocalize(q.ctx())
		if err != nil {
			return err
		}
		if len(candidates) != 1 || candidates[0].ID != id {
			t.Fatal("answered Russian card was not eligible for backfill")
		}
		if count, err := q.db().TelegramDecisionAskRecommendation(q.ctx(), db.TelegramDecisionAskRecommendationParams{
			ID: id, BotID: "tg-duty", Russian: true,
		}); err != nil || count != 1 {
			t.Fatalf("answered card localization could not be assigned: %d, %v", count, err)
		}
		before, err := q.db().TaskQuestion(q.ctx(), id)
		if err != nil {
			return err
		}
		q.person, q.agent = &Person{Email: testOwnerEmail, Owner: true}, "execution:tg-localizer"
		if _, err := recommendDecision(q, &contract.QuestionRecommendRequest{
			QuestionCode:   deref(before.Code),
			Recommendation: &contract.QuestionRecommendation{Option: "A", Reason: "Earlier draft"},
			Presentation: &contract.TelegramDecisionPresentation{
				Language: "ru", Summary: "Какую подпись поставить на карточке?",
				OnSilence: ptr("Текущая подпись остаётся."), Reason: ptr("Совпадает с глоссарием."),
				Options: map[string]contract.TelegramDecisionOption{
					"A":          {Label: "Первая подпись", Effect: "Оставить исходную подпись"},
					"B":          {Label: "Вторая подпись", Effect: "Поставить подпись из глоссария"},
					designRework: {Label: "На доработку", Effect: "Вернуть работу с замечаниями"},
				},
			},
		}); err != nil {
			return err
		}
		after, err := q.db().TaskQuestion(q.ctx(), id)
		if err != nil {
			return err
		}
		if deref(after.Answer) != deref(before.Answer) || deref(after.AnsweredBy) != deref(before.AnsweredBy) ||
			after.AnsweredAt == nil || !after.AnsweredAt.Equal(*before.AnsweredAt) {
			t.Fatal("localization changed the recorded decision")
		}
		row, data, _, err := telegramPrivateDecision(q, id, true)
		if err != nil {
			return err
		}
		fresh, freshKeys, err := telegramDecisionContent(q, row, data, "choice", "ru", nil, true)
		if err != nil {
			return err
		}
		if !strings.Contains(fresh, "2. ★ Поставить подпись из глоссария") ||
			freshKeys.InlineKeyboard[1][0]["callback_data"] != "qp:"+id+":1" {
			t.Fatal("localized fresh copy changed the recommended answer value or order")
		}
		_, englishKeys, err := telegramDecisionContent(q, row, data, "choice", "en", nil, true)
		if err != nil {
			return err
		}
		if englishKeys.InlineKeyboard[1][0]["text"] != "2 · Полная подпись" {
			t.Fatal("Russian presentation replaced the English option labels")
		}
		edits, err := q.db().TelegramQuestionsEnded(q.ctx())
		if err != nil {
			return err
		}
		if len(edits) != 1 || edits[0].EditID != "qlog:"+id+":ru" || deref64(edits[0].TelegramMessageID) != message {
			t.Fatal("late localization did not target the answered card")
		}
		text, keys, err := telegramPrivateDecisionEnd(q, edits[0])
		if err != nil {
			return err
		}
		if !strings.Contains(text, "Какую подпись поставить на карточке?") || !strings.Contains(text, "Выбрано: 2 · Вторая подпись") ||
			strings.Contains(string(jsonBytes(keys)), "callback_data") {
			t.Fatal("localized history lost the question or recorded answer")
		}
		return nil
	})
}

func TestTelegramStructuredChoiceKeyboard(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels []string
		stack  bool
	}{
		{"short labels", []string{"Да", "Нет", "Позже"}, false},
		{"Cyrillic at the row threshold", []string{"абвгдежзийклм", "Нет"}, false},
		{"one long label", []string{"абвгдежзийклмн", "Нет"}, true},
		{"row at the width budget", []string{"012345", "012345", "012345"}, false},
		{"row over the width budget", []string{"Запустить", "Отложить", "Обсудить ещё"}, true},
		{"reported long labels", []string{"Два подписанных релиза", "Переключение вручную", "Land high-volume reduction"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := telegramCardSpec{Language: "ru", CallbackPrefix: "qp:test:", Open: true}
			var want [][]map[string]string
			for i, label := range tc.labels {
				spec.Options = append(spec.Options, telegramCardOption{Label: label, Recommended: i == 1})
				button := map[string]string{"text": fmt.Sprintf("%d · %s", i+1, label), "callback_data": fmt.Sprintf("qp:test:%d", i)}
				if tc.stack || len(want) == 0 {
					want = append(want, []map[string]string{button})
				} else {
					want[0] = append(want[0], button)
				}
			}
			_, keys := renderTelegramCard(spec)
			rows := keys.InlineKeyboard
			if got := string(jsonBytes(rows)); got != string(jsonBytes(want)) {
				t.Errorf("keyboard = %s, want %s", got, jsonBytes(want))
			}
		})
	}
}

// FLT-85: the asking agent's effects and retained previews survive localization;
// the recommended design and the one rework action keep their stored answer values.
func TestTelegramStructuredDraftChoice(t *testing.T) {
	e := openTestCoordinator(t, false)
	previousOrigin := browserOrigin
	browserOrigin = "https://fleet.example.test"
	t.Cleanup(func() { browserOrigin = previousOrigin })
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	first, second := newID(), newID()
	exec(`INSERT INTO artifact (id,project_id,scope,content_hash,size,media_type,name,state)
		VALUES ($1,'hello-world','prod',$3,9,'image/png','Desktop draft','stored'),
		       ($2,'hello-world','prod',$4,9,'image/png','Phone draft','stored')`,
		first, second, strings.Repeat("a", 64), strings.Repeat("b", 64))
	choice := doc{"decision": "Where should the warning appear?", "onSilence": "The design stays open.",
		"options": []string{"sidebar", "header"},
		"optionDetails": doc{
			"sidebar": doc{"label": "Sidebar", "effect": "Show the warning below the inventory.", "imageArtifactIds": []string{first}},
			"header":  doc{"label": "Header", "effect": "Show the warning above the inventory.", "imageArtifactIds": []string{second}},
		}, "recommendation": doc{"option": "header", "reason": "The warning stays visible on phones."}}
	frameNames := map[string]string{first: "Desktop draft", second: "Phone draft"}
	for _, option := range []string{"sidebar", "header"} {
		details := choice["optionDetails"].(doc)[option].(doc)
		ids := details["imageArtifactIds"].([]string)
		for _, label := range []string{"Desktop dark", "Desktop light", "Mobile dark", "Mobile light"} {
			id := newID()
			name := option + " " + label
			if option == "header" && label == "Mobile light" {
				name = "warning-settings-mobile-light"
			}
			exec(`INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,state)
				VALUES ($1,'hello-world','prod',$2,9,'image/png',$3,'stored')`, id, strings.Repeat("c", 64), name)
			ids = append(ids, id)
			frameNames[id] = name
		}
		details["imageArtifactIds"] = ids
	}
	// A choice acts through its task (T-FLT-1224): a project-only choice is refused at creation.
	exec(`INSERT INTO task(id,title,project_id) VALUES ('structured-draft-task','Warning placement','hello-world')`)
	ask := doc{"projectId": "hello-world", "requestId": "structured-draft", "text": "Choose the warning placement.", "choice": choice,
		"taskId": "structured-draft-task"}
	header := choice["optionDetails"].(doc)["header"].(doc)
	for _, bad := range []struct{ field, value, want string }{
		{"label", "Request a revised draft", "distinct from Rework"},
		{"effect", "Record this choice in Fleet.", "actual consequence"},
	} {
		old := header[bad.field]
		header[bad.field] = bad.value
		status, reply := e.callJSON(t, "POST", "/api/ops/question_ask", ask, e.ownerHeaders())
		if status != 400 || !strings.Contains(fmt.Sprint(reply), bad.want) {
			t.Fatalf("expected a %s error: %d %v", bad.field, status, reply)
		}
		header[bad.field] = old
	}
	// A reserved option value is refused with advice to omit it, not to relabel it.
	details := choice["optionDetails"].(doc)
	details["rework"] = doc{"label": "Change the design", "effect": "Send the draft back to the designer."}
	choice["options"] = []string{"header", "rework"}
	status, reply := e.callJSON(t, "POST", "/api/ops/question_ask", ask, e.ownerHeaders())
	if status != 400 || !strings.Contains(fmt.Sprint(reply), "Omit") || strings.Contains(fmt.Sprint(reply), "Set choice.optionDetails") {
		t.Fatalf("expected the reserved-value error: %d %v", status, reply)
	}
	delete(details, "rework") // the same refusal without a matching detail entry
	status, reply = e.callJSON(t, "POST", "/api/ops/question_ask", ask, e.ownerHeaders())
	if status != 400 || !strings.Contains(fmt.Sprint(reply), "Omit") {
		t.Fatalf("expected the reserved-value error without details: %d %v", status, reply)
	}
	choice["options"] = []string{"sidebar", "header"}
	var result contract.QuestionAskReply
	e.opInto(t, "question_ask", ask, e.ownerHeaders(), &result)
	exec(`INSERT INTO bot(id, project_id, director, revision) VALUES ('draft-duty','hello-world',$1,1)`, testOwnerEmail)
	exec(`INSERT INTO execution(id, kind, state, observation, bot_id, directed_by)
		VALUES ('draft-localizer','agent_run','running','confirmed','draft-duty',$1)`, testOwnerEmail)
	const chat int64 = 918008 // invented
	exec(`INSERT INTO telegram_person(email,telegram_user_id,language) VALUES ($1,$2,'ru')`, testOwnerEmail, chat)
	exec(`INSERT INTO telegram_room(id,chat_id,kind) VALUES ($1,$2,'private')`, telegramRoomID(chat, 0), chat)
	var technical []string
	for _, name := range []string{"pilotq.tar", "pilotq-recipe", "pilotq-observations", "pilotq-evidence", "pilotq-fixture", "pilotq-retention"} {
		id := newID()
		exec(`INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,state)
			VALUES ($1,'hello-world','prod',$2,9,'application/octet-stream',$3,'stored')`, id, strings.Repeat("d", 64), name)
		technical = append(technical, id)
	}
	draftOnly := newID()
	exec(`INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,state)
		VALUES ($1,'hello-world','prod',$2,9,'image/png','pilotq-evidence-desktop-dark','stored')`, draftOnly, strings.Repeat("e", 64))
	technical = append(technical, draftOnly)
	var candidate string
	err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		if _, err := q.db().TelegramDecisionAskRecommendation(q.ctx(), db.TelegramDecisionAskRecommendationParams{
			ID: result.Id, BotID: "draft-duty", Russian: true,
		}); err != nil {
			return err
		}
		q.person, q.agent = &Person{Email: testOwnerEmail, Owner: true}, "execution:draft-localizer"
		copy := &contract.TelegramDecisionPresentation{
			Language: "ru", Summary: "Где показать предупреждение?", OnSilence: ptr("Мобильный выпуск ждёт выбора."),
			Reason: ptr("Предупреждение останется видно на телефоне."),
			Options: map[string]contract.TelegramDecisionOption{
				"sidebar":    {Label: "Боковая панель", Effect: "Показать предупреждение под списком."},
				"header":     {Label: "Верх страницы", Effect: "Показать предупреждение над списком."},
				designRework: {Label: "Вернуть на доработку", Effect: "Дизайнер подготовит новую версию."},
			},
		}
		req := &contract.QuestionRecommendRequest{QuestionCode: deref(result.Code), Presentation: copy}
		original := copy.Options["header"]
		recommendationError := func(code int, message string) {
			t.Helper()
			_, err := recommendDecision(q, req)
			var rejection *HTTPError
			if !errors.As(err, &rejection) || rejection.Code != code || !strings.Contains(rejection.Msg, message) {
				t.Fatalf("question_recommend error = %v, want %d containing %q", err, code, message)
			}
		}
		delete(copy.Options, "header")
		recommendationError(400, `Include presentation.options["header"]`)
		overlong := original
		overlong.Effect = strings.Repeat("я", 289)
		copy.Options["header"] = overlong
		recommendationError(400, `presentation.options["header"].effect`)
		copy.Options["header"] = original
		if saved, err := recommendDecision(q, req); err != nil || !saved.Saved {
			t.Fatalf("question_recommend save = %+v, %v", saved, err)
		}
		changed := original
		changed.Effect = "Показать предупреждение рядом со списком."
		copy.Options["header"] = changed
		recommendationError(409, "The decision already has localized copy. Read the question with questions_list")
		row, data, _, err := telegramPrivateDecision(q, result.Id, false)
		if err != nil {
			return err
		}
		data.ProductChoice.UnsealedArtifacts = map[string][]string{"sidebar": append(slices.Clone(technical), first, first)}
		body, keys, err := telegramDecisionContent(q, row, data, "choice", "ru", nil, true)
		if err != nil {
			return err
		}
		wantCopy := []string{"1. Показать предупреждение под списком.", "/results/" + first,
			"2. ★ Показать предупреждение над списком.", "/results/" + second, "Мобильный выпуск ждёт выбора."}
		start := 0
		for _, want := range wantCopy {
			at := strings.Index(body[start:], want)
			if at < 0 {
				t.Fatalf("missing or misplaced %q in %s", want, body)
			}
			start += at + len(want)
		}
		wantValues := []string{"0", "1", "2"}
		wantLabels := []string{"1 · Боковая панель", "2 · Верх страницы", "3 · Вернуть на доработку"}
		if len(keys.InlineKeyboard) != len(wantValues)+1 {
			t.Fatalf("expected one row per action and one Fleet link: %+v", keys)
		}
		for i, row := range keys.InlineKeyboard[:len(wantValues)] {
			if len(row) != 1 || row[0]["callback_data"] != "qp:"+result.Id+":"+wantValues[i] || row[0]["text"] != wantLabels[i] {
				t.Fatalf("unexpected action row %d: %+v", i, row)
			}
		}
		if strings.Contains(body, "Show the warning") || strings.Contains(body, say("ru", "effectChoice", "")) {
			t.Fatalf("localized copy leaked the source or a placeholder: %s", body)
		}
		for _, id := range technical {
			if strings.Contains(body, "/results/"+id) {
				t.Fatalf("technical draft artifact %s leaked into the private card", id)
			}
		}
		if strings.Count(body, "/results/"+first+")") != 1 {
			t.Fatal("the preview declared as an image and a draft artifact needs exactly one fallback link")
		}
		candidate = body
		for id, name := range frameNames {
			if !strings.Contains(body, telegramDecisionFrameName(name, "ru")+"](https://fleet.example.test/results/"+id+")") {
				t.Fatalf("frame %s lost its exact named fallback", name)
			}
		}

		data.ProductChoice.Recommendation = &contract.QuestionRecommendation{Option: designRework, Reason: "Нужен новый макет."}
		data.InboxPresentation.Reason = ptr("Нужен новый макет.")
		roomSpec, err := telegramDecisionSpec(q, row, data, "choice", "ru", nil, "q:", true)
		if err != nil {
			return err
		}
		reworkBody, rework := renderTelegramCard(roomSpec)
		for _, id := range technical {
			if strings.Contains(reworkBody, "/results/"+id) {
				t.Fatalf("technical draft artifact %s leaked into the room card", id)
			}
		}
		if len(rework.InlineKeyboard) != 4 || rework.InlineKeyboard[2][0]["callback_data"] != "q:"+row.ID+":2" ||
			!strings.Contains(reworkBody, "3. ★ Дизайнер подготовит новую версию.") {
			t.Fatalf("recommended rework lost its number or stable value: %s, %v", reworkBody, rework)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	rich := tgRichFormatted(db.TelegramOutbox{ID: "qp:" + result.Id, Text: candidate}, time.Now()).Markdown
	for _, markup := range []struct{ text, gap, marker string }{
		{rich, "  \n\u00a0  \n", `\.`},
		{tgHTML(candidate), "\n\n", "."},
		{tgPlain(candidate), "\n\n", "."},
	} {
		if !strings.Contains(markup.text, markup.gap+"1"+markup.marker+" Показать") {
			t.Fatalf("options lost their separation: %s", markup.text)
		}
	}
	// Seed the pre-upgrade outbox shape so the regression cases below exercise
	// pending albums and text cards that were already queued at cutover.
	queueLegacyAlbum := func(q *Request, id string, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, waiting []string) error {
		body, keys, err := telegramDecisionContent(q, row, data, "choice", "ru", waiting, true)
		if err != nil {
			return err
		}
		frames, err := telegramCardFrames(q, row, data, "ru")
		if err != nil {
			return err
		}
		if err := telegramOutbox(q, db.TelegramOutboxAddParams{ID: "qp:" + id, ChatID: chat, Kind: "text",
			Text: body, Payload: jsonBytes(keys)}); err != nil {
			return err
		}
		return telegramOutbox(q, db.TelegramOutboxAddParams{ID: "qalbum:" + id, ChatID: chat, Kind: "photo",
			Payload: jsonBytes(telegramDecisionMediaPayload{CardID: "qp:" + id, Frames: frames})})
	}
	originalUpload, originalCall := telegramUploadDecisionMedia, telegramCall
	t.Cleanup(func() { telegramUploadDecisionMedia, telegramCall = originalUpload, originalCall })
	for i, tc := range []struct {
		name, mediaState string
		count            int
	}{{"ten", "sent", 10}, {"three", "sent", 3}, {"refused", "failed", 3}, {"interrupted", "unknown", 3},
		{"text-interrupted", "failed", 3}, {"format-refused", "sent", 3}, {"quiet", "sent", 3}, {"partial", "sent", 3},
		{"long-fallback", "failed", 3}, {"legacy-album", "sent", 3}, {"single", "sent", 1}} {
		cardMessage := int64(1000 + i)
		id := result.Id
		if tc.count != 10 {
			ask["requestId"] = "structured-" + tc.name
			// Each card is its own task's choice: a task holds one open decision.
			exec(`INSERT INTO task(id,title,project_id) VALUES ($1,'Warning placement','hello-world')`, "structured-task-"+tc.name)
			ask["taskId"] = "structured-task-" + tc.name
			for option, n := range map[string]int{"sidebar": 2, "header": 1} {
				details := choice["optionDetails"].(doc)[option].(doc)
				details["imageArtifactIds"] = details["imageArtifactIds"].([]string)[:n]
			}
			var small contract.QuestionAskReply
			if tc.count == 1 {
				sidebar := choice["optionDetails"].(doc)["sidebar"].(doc)
				left, right := sidebar["imageArtifactIds"], header["imageArtifactIds"]
				sidebar["imageArtifactIds"], header["imageArtifactIds"] = []string{first}, []string{}
				e.opInto(t, "question_ask", ask, e.ownerHeaders(), &small)
				sidebar["imageArtifactIds"], header["imageArtifactIds"] = left, right
			} else {
				e.opInto(t, "question_ask", ask, e.ownerHeaders(), &small)
			}
			id = small.Id
		}
		var waiting []string
		if tc.name == "long-fallback" {
			for i := range 520 {
				waiting = append(waiting, fmt.Sprintf("T-HW-%d", i+1000))
			}
		}
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			row, data, _, err := telegramPrivateDecision(q, id, false)
			if err != nil {
				return err
			}
			for range 2 {
				if err := queueLegacyAlbum(q, id, row, data, waiting); err != nil {
					return err
				}
			}
			switch tc.name {
			case "interrupted":
				_, err := q.db().TelegramOutboxFence(q.ctx(), "qalbum:"+id)
				return err
			case "text-interrupted":
				_, err := q.db().TelegramOutboxFence(q.ctx(), "qp:"+id)
				return err
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if tc.name == "legacy-album" {
			frame := telegramDecisionFrame{ID: draftOnly, Label: "pilotq-evidence-desktop-dark"}
			exec(`UPDATE telegram_outbox SET created_at=created_at-interval '1 minute',
				payload=jsonb_set(payload-'cardId', '{frames}', payload->'frames' || $2::jsonb)
				WHERE id='qalbum:'||$1`, id, jsonBytes([]telegramDecisionFrame{frame}))
			exec(`UPDATE telegram_outbox SET text=text || E'\n' || $2 WHERE id='qp:'||$1`, id, telegramDecisionFrameLink(frame, "ru"))
		}
		sends := []string{}
		telegramUploadDecisionMedia = func(_ context.Context, _ *App, target, replyTo int64, frames []telegramMediaUploadFrame) telegramMediaResult {
			sends = append(sends, "media")
			if target != chat || replyTo != cardMessage || len(frames) != tc.count {
				t.Fatalf("wrong chat, reply target or photo count for %s: %d, %d, %d", tc.name, target, replyTo, len(frames))
			}
			var photos []doc
			seenLight := false
			for i, f := range frames {
				if !(strings.HasPrefix(f.caption, "1 · ") || strings.HasPrefix(f.caption, "2 · ")) ||
					!strings.HasSuffix(f.caption, telegramDecisionFrameName(frameNames[f.artifact.ID], "ru")) {
					t.Fatalf("wrong caption: %s", f.caption)
				}
				if !f.source.Dark {
					seenLight = true
				} else if seenLight {
					t.Fatalf("dark frame follows a light or unclassified frame: %s", f.caption)
				}
				caption := f.caption
				if tc.name == "partial" && f.artifact.ID == first {
					caption = ""
				}
				photos = append(photos, doc{"message_id": 800 + i, "media_group_id": "invented-album",
					"chat": doc{"id": chat, "type": "private"}, "photo": []doc{{}}, "caption": caption})
			}
			if tc.mediaState == "failed" {
				return telegramMediaResult{line: contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: ptr("http-400")}, frames: frames}
			}
			var result any = photos
			if len(photos) == 1 {
				delete(photos[0], "media_group_id")
				result = photos[0]
			}
			return telegramMediaResult{line: contract.CallLine{Outcome: contract.CallOutcomeOk,
				Output: jsonBytes(doc{"ok": true, "result": result})}, frames: frames}
		}
		telegramCall = func(_ context.Context, _ *App, tool string, args any) contract.CallLine {
			sends = append(sends, tool)
			wire := args.(tgArgs)
			if wire.ChatID != chat || !strings.Contains(string(wire.ReplyMarkup), "qp:"+id+":0") ||
				!strings.Contains(string(wire.ReplyMarkup), "/home?question="+id) {
				t.Fatalf("wrong original text card for %s", tc.name)
			}
			if tool == "edit_message_text" {
				firstRemains := tc.name == "partial"
				if deref64(wire.MessageID) != cardMessage || wire.RichMessage == nil ||
					strings.Contains(wire.RichMessage.Markdown, "/results/"+first) != firstRemains ||
					strings.Contains(wire.RichMessage.Markdown, "/results/"+second) {
					t.Fatalf("media edit changed the reply target or kept the wrong frame links for %s", tc.name)
				}
			} else if tool == "send_rich_message" {
				if wire.RichMessage == nil || !strings.Contains(wire.RichMessage.Markdown, "/results/"+first) ||
					strings.Contains(wire.RichMessage.Markdown, "/results/"+draftOnly) {
					t.Fatalf("wrong fallback links before media for %s", tc.name)
				}
				if tc.name == "format-refused" || tc.name == "long-fallback" {
					return contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: ptr("http-400")}
				}
			} else {
				if tool != "send_message" || wire.ParseMode != "HTML" {
					t.Fatal("the refused formatting did not fall back on the original card")
				}
				if tc.name == "long-fallback" {
					visible := html.UnescapeString(regexp.MustCompile("<[^>]+>").ReplaceAllString(deref(wire.Text), ""))
					length := len([]rune(visible))
					frame := strings.Contains(string(wire.ReplyMarkup), "/results/"+first)
					effect := strings.Contains(visible, "Show the warning above the inventory.")
					if length > telegramChunk || !frame || !effect {
						t.Fatalf("oversized fallback: %d visible characters, named link=%t, option wording=%t", length, frame, effect)
					}
				} else if !strings.Contains(deref(wire.Text), "/results/"+first) {
					t.Fatal("HTML fallback did not keep the correct frame links")
				}
			}
			return contract.CallLine{Outcome: contract.CallOutcomeOk, Output: jsonBytes(doc{"ok": true, "result": doc{"message_id": cardMessage}})}
		}
		if tc.name == "quiet" {
			now := time.Now().UTC()
			var prefs contract.PersonSettings
			e.opInto(t, "person_settings_set", doc{"telegramNotify": doc{"quietHours": doc{
				"start": now.Add(-time.Hour).Format("15:04"), "end": now.Add(time.Hour).Format("15:04"), "timezone": "UTC",
			}}}, e.ownerHeaders(), &prefs)
			e.telegramPass(t, "telegram-send")
			var rows int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM telegram_outbox WHERE id IN ('qalbum:'||$1,'qp:'||$1)`, id).Scan(&rows); err != nil || rows != 0 {
				t.Fatal("quiet hours removed only one half of the decision")
			}
			clock := kitOf(e.app).now
			kitOf(e.app).now = func() time.Time { return now.Add(2 * time.Hour) }
			if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
				row, data, _, err := telegramPrivateDecision(q, id, false)
				if err != nil {
					return err
				}
				return queueLegacyAlbum(q, id, row, data, nil)
			}); err != nil {
				t.Fatal(err)
			}
			defer func() { kitOf(e.app).now = clock }()
		}
		for range 4 {
			e.telegramPass(t, "telegram-send")
		}
		wantSends := []string{"send_rich_message", "media"}
		switch tc.name {
		case "interrupted":
			wantSends = wantSends[:1]
		case "text-interrupted":
			wantSends = nil
			var state string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM telegram_outbox WHERE id='qp:'||$1`, id).Scan(&state); err != nil || state != "unknown" {
				t.Fatal("the unconfirmed original was not recorded as unknown")
			}
		case "format-refused", "long-fallback":
			wantSends = []string{"send_rich_message", "send_message", "media"}
		}
		if tc.mediaState == "sent" {
			wantSends = append(wantSends, "edit_message_text")
		}
		if !slices.Equal(sends, wantSends) {
			t.Fatalf("%s: wrong order or duplicate dispatch: %v", tc.name, sends)
		}
		var state string
		var acknowledged, labelled int
		var replyTo *int64
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, reply_to, COALESCE(jsonb_array_length(payload->'accepted'->'messageIds'),0),
			COALESCE(jsonb_array_length(payload->'accepted'->'captions'),0)
			FROM telegram_outbox WHERE id='qalbum:'||$1`, id).Scan(&state, &replyTo, &acknowledged, &labelled); err != nil {
			t.Fatal(err)
		}
		wantAcknowledged := 0
		if tc.mediaState == "sent" {
			wantAcknowledged = tc.count
			if deref64(replyTo) != cardMessage {
				t.Fatalf("%s: album did not retain its reply target", tc.name)
			}
		}
		if state != tc.mediaState || acknowledged != wantAcknowledged || labelled != wantAcknowledged {
			t.Fatalf("%s: media state %q has %d accepted IDs", tc.name, state, acknowledged)
		}
		if tc.name == "long-fallback" {
			if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
				row, data, _, err := telegramPrivateDecision(q, id, false)
				if err != nil {
					return err
				}
				body, keys, err := telegramDecisionContent(q, row, data, "choice", "ru", waiting, true)
				if err != nil {
					return err
				}
				edit := db.TelegramOutboxAddParams{ID: "qrepair:" + id, ChatID: chat, Kind: "edit", EditMessageID: ptr(cardMessage),
					Text: body, Payload: jsonBytes(keys)}
				if err := telegramOutbox(q, edit); err != nil {
					return err
				}
				pending, err := q.db().TelegramOutboxGet(q.ctx(), edit.ID)
				if err != nil {
					return err
				}
				if err := telegramSent(q, time.Now(), pending, contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: ptr("http-400")}, false); err != nil {
					return err
				}
				retry, err := q.db().TelegramOutboxGet(q.ctx(), edit.ID)
				if err != nil {
					return err
				}
				if len([]rune(tgPlain(retry.Text))) > telegramChunk || deref64(retry.EditMessageID) != cardMessage ||
					!strings.Contains(retry.Text, "Show the warning above the inventory.") ||
					!strings.Contains(string(retry.Payload), "/results/"+first) || !strings.Contains(string(retry.Payload), "qp:"+id+":0") {
					t.Fatal("oversized repair lost the same message, option wording, fallback or action")
				}
				return q.db().TelegramPrivateCardDrop(q.ctx(), retry.ID)
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// An existing release may already have queued individual replies. Its accepted photo still removes only that
	// frame's link through an edit, without moving the buttons or replaying any media.
	ask["requestId"] = "structured-legacy-pending-media"
	exec(`INSERT INTO task(id,title,project_id) VALUES ('structured-task-legacy','Warning placement','hello-world')`)
	ask["taskId"] = "structured-task-legacy"
	var oldFrame string
	for id, name := range frameNames {
		if name == "warning-settings-mobile-light" {
			oldFrame = id
		}
	}
	header["imageArtifactIds"] = append(slices.Clone(header["imageArtifactIds"].([]string)), oldFrame)
	var legacy contract.QuestionAskReply
	e.opInto(t, "question_ask", ask, e.ownerHeaders(), &legacy)
	originalPhoto := telegramUploadPhoto
	t.Cleanup(func() { telegramUploadPhoto = originalPhoto })
	const originalMessage int64 = 933
	third := choice["optionDetails"].(doc)["sidebar"].(doc)["imageArtifactIds"].([]string)[1]
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		row, data, _, err := telegramPrivateDecision(q, legacy.Id, false)
		if err != nil {
			return err
		}
		body, keys, err := telegramDecisionContent(q, row, data, "choice", "ru", nil, true)
		if err != nil {
			return err
		}
		if err := telegramOutbox(q, db.TelegramOutboxAddParams{ID: "qp:" + legacy.Id, ChatID: chat, Kind: "text",
			Text: body, Payload: jsonBytes(keys)}); err != nil {
			return err
		}
		if err := q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{
			ID: "qp:" + legacy.Id, State: "sent", TelegramMessageID: ptr(originalMessage),
		}); err != nil {
			return err
		}
		old := db.TelegramOutboxAddParams{ID: "qphoto:" + legacy.Id + ":old", ChatID: chat, Kind: "photo", ReplyTo: ptr(originalMessage),
			Text: "header · " + frameNames[oldFrame], Payload: jsonBytes(oldFrame)}
		if err := telegramOutbox(q, old); err != nil {
			return err
		}
		if err := q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{ID: old.ID, State: "sent", TelegramMessageID: ptr(int64(937))}); err != nil {
			return err
		}
		for i, frame := range []telegramDecisionFrame{{ID: first, Label: "sidebar · " + frameNames[first]},
			{ID: second, Label: "header · " + frameNames[second]}, {ID: third, Label: "sidebar · " + frameNames[third]}} {
			if err := telegramOutbox(q, db.TelegramOutboxAddParams{
				ID: fmt.Sprintf("qphoto:%s:0:%d", legacy.Id, i), ChatID: chat, Kind: "photo", ReplyTo: ptr(originalMessage),
				Text: frame.Label, Payload: jsonBytes(frame.ID),
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	telegramUploadPhoto = func(_ context.Context, _ *App, _ db.TelegramOutbox, a db.Artifact) contract.CallLine {
		switch a.ID {
		case second:
			return contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"ok":true,"result":{"message_id":935}}`)}
		case third:
			return contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"ok":true,"result":{"message_id":936,"photo":[{}]}}`)}
		default:
			return contract.CallLine{Outcome: contract.CallOutcomeOk, Output: jsonBytes(doc{"ok": true,
				"result": doc{"message_id": 934, "photo": []doc{{}}, "caption": "sidebar · " + frameNames[first]}})}
		}
	}
	edits := 0
	telegramCall = func(_ context.Context, _ *App, tool string, args any) contract.CallLine {
		wire := args.(tgArgs)
		edits++
		if tool != "edit_message_text" || deref64(wire.MessageID) != originalMessage || wire.RichMessage == nil ||
			strings.Contains(wire.RichMessage.Markdown, "/results/"+first) ||
			!strings.Contains(wire.RichMessage.Markdown, "/results/"+second) ||
			!strings.Contains(wire.RichMessage.Markdown, "/results/"+third) ||
			!strings.Contains(wire.RichMessage.Markdown, "/results/"+oldFrame) ||
			!strings.Contains(string(wire.ReplyMarkup), "qp:"+legacy.Id+":0") {
			t.Fatalf("legacy edit lost the original reply, fallback or actions: %+v", wire)
		}
		return contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"ok":true,"result":{"message_id":933}}`)}
	}
	for range 5 {
		e.telegramPass(t, "telegram-send")
	}
	if edits != 1 {
		t.Fatalf("legacy media closed with %d fallback edits", edits)
	}

}

func TestTelegramLegacyOpenCardRepair(t *testing.T) {
	e := openTestCoordinator(t, false)
	const chat int64 = 918002 // invented
	lifecycleSQL(t, e, `INSERT INTO telegram_person(email,telegram_user_id,language) VALUES ($1,$2,'ru')`, testOwnerEmail, chat)
	lifecycleSQL(t, e, `INSERT INTO telegram_room(id,chat_id,thread_id,kind) VALUES ($1,$2,0,'private')`, telegramRoomID(chat, 0), chat)
	for i, id := range []string{"sole", "collapsed", "complete-duplicate", "incomplete-duplicate"} {
		options := `["One","Two"]`
		if id == "collapsed" {
			options = "null"
		}
		body := "Full question " + id + "\n" + strings.Repeat("More context. ", 60)
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,text,options,addressed_to,data)
			VALUES ($1,'agent_question','hello-world',$2,$3::jsonb,$4,'{"escalation":"product"}')`, id, body, options, testOwnerEmail)
		var originalKeys [][]map[string]string
		if id != "collapsed" {
			originalKeys = [][]map[string]string{
				{{"text": "One", "callback_data": "qp:" + id + ":0"}},
				{{"text": "Two", "callback_data": "qp:" + id + ":1"}},
			}
		}
		lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,kind,text,payload,state,telegram_message_id,sent_at)
			VALUES ('qp:'||$1,$2,'text',$3,$4,'sent',$5,now())`, id, chat, body, jsonBytes(tgMarkup{InlineKeyboard: originalKeys}), i+10)
		if id != "sole" {
			lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,kind,text,state,telegram_message_id,edit_message_id)
				VALUES ('qclear:qp:'||$1,$2,'edit','Archived','sent',$3,$3)`, id, chat, i+10)
		}
		if id == "complete-duplicate" || id == "incomplete-duplicate" {
			first := map[string]string{"text": "One", "callback_data": "q:" + id + ":0"}
			keys := [][]map[string]string{{first}}
			if id == "complete-duplicate" {
				keys[0] = append(keys[0], map[string]string{"text": "Two", "callback_data": "q:" + id + ":1"})
			}
			lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,kind,text,payload,state,telegram_message_id)
				VALUES ('q:'||$1,$2,'text',$3,$4,'sent',$5)`, id, chat, body, jsonBytes(tgMarkup{InlineKeyboard: keys}), i+20)
		}
	}
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		if err := telegramClearLegacyDecisionNotices(q); err != nil {
			return err
		}
		if err := telegramPrivateDecisions(q, time.Now()); err != nil {
			return err
		}
		for range 2 {
			if err := telegramRepairCollapsedCards(q); err != nil {
				return err
			}
		}
		if _, err := q.db().TelegramOutboxGet(q.ctx(), "qclear:qp:sole"); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal("cleanup scheduled an edit against the only open card")
		}
		_, _, holder, err := telegramPrivateDecision(q, "sole", false)
		if err != nil || holder == nil || holder.Email != testOwnerEmail {
			t.Fatal("existing legacy card lost its answer route")
		}
		if _, err := q.db().TelegramOutboxGet(q.ctx(), "qrepair:complete-duplicate"); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal("a confirmed usable duplicate caused an unnecessary repair")
		}
		for _, tc := range []struct {
			id      string
			message int64
			answer  string
		}{{"collapsed", 11, say("ru", "replyToAnswer", "")}, {"incomplete-duplicate", 13, "qp:incomplete-duplicate:1"}} {
			edit, err := q.db().TelegramOutboxGet(q.ctx(), "qrepair:"+tc.id)
			if err != nil {
				return err
			}
			if edit.Kind != "edit" || deref64(edit.EditMessageID) != tc.message ||
				!strings.Contains(edit.Text, "Full question "+tc.id) ||
				!strings.Contains(edit.Text+string(edit.Payload), tc.answer) ||
				tc.id == "collapsed" && !strings.Contains(edit.Text, strings.TrimSpace(strings.Repeat("More context. ", 60))) {
				t.Fatalf("repair did not restore the original actionable card for %s", tc.id)
			}
			allowed, err := telegramPrivateSendAllowed(q, edit, tc.id, time.Now())
			if err != nil || !allowed {
				t.Fatalf("repair was blocked for its still-authorized chat: %v", err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTelegramDecisionDelivery(t *testing.T) {
	e := openTestCoordinator(t, false)
	const chat int64 = 918003 // invented
	previousOrigin := browserOrigin
	browserOrigin = "https://fleet.example.test"
	t.Cleanup(func() { browserOrigin = previousOrigin })
	lifecycleSQL(t, e, `INSERT INTO telegram_person(email,telegram_user_id,language) VALUES ($1,$2,'ru')`, testOwnerEmail, chat)
	lifecycleSQL(t, e, `INSERT INTO telegram_room(id,chat_id,kind) VALUES ($1,$2,'private')`, telegramRoomID(chat, 0), chat)
	now := time.Now()
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,directed_by) VALUES ('tg-delivery','hello-world',$1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,session_id,text,options,request_id,addressed_to,asked_at,data)
		VALUES ('fresh','agent_question','hello-world','tg-delivery','Choose a draft from the attached evidence',NULL,'fresh',NULL,$1,'{"escalation":"product"}'),
		       ('bot','agent_question','hello-world','tg-delivery','Bot question',NULL,'bot','bot:fixture',$1 - interval '1 hour','{}')`, now)
	for _, tc := range []struct{ id, state string }{
		{"missing", ""}, {"wrong-chat", "sent"}, {"failed", "failed"}, {"collapsed", "sent"},
		{"usable", "sent"}, {"repaired", "sent"}, {"pending", "pending"}, {"unknown", "unknown"},
	} {
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,text,options,addressed_to,asked_at,data)
			VALUES($1,'operator_decision','Choose one','["One","Two"]',$2,$3,'{"escalation":"product"}')`, tc.id, testOwnerEmail, now.Add(-6*time.Minute))
		if tc.state == "" {
			continue
		}
		keys := jsonBytes(tgMarkup{InlineKeyboard: [][]map[string]string{
			{{"text": "One", "callback_data": "qp:" + tc.id + ":0"}},
			{{"text": "Two", "callback_data": "qp:" + tc.id + ":1"}},
		}})
		recipient := chat
		if tc.id == "wrong-chat" {
			recipient++
		}
		lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,kind,text,payload,state,telegram_message_id,sent_at)
			VALUES('qp:'||$1,$2,'text','Choose one',$3,$4,CASE WHEN $4='sent' THEN ascii(substr($1,1,1)) END,$5)`,
			tc.id, recipient, keys, tc.state, now.Add(-4*time.Minute))
		if tc.id == "collapsed" || tc.id == "repaired" || tc.id == "usable" {
			state := "sent"
			if tc.id == "usable" {
				state = "failed"
			}
			lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,kind,text,state,telegram_message_id,edit_message_id,sent_at)
				VALUES('qclear:qp:'||$1,$2,'edit','Placeholder',$3,ascii(substr($1,1,1)),ascii(substr($1,1,1)),$4)`,
				tc.id, chat, state, now.Add(-3*time.Minute))
		}
		if tc.id == "repaired" {
			lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,kind,text,payload,state,telegram_message_id,edit_message_id,sent_at)
				VALUES('qrepair:'||$1,$2,'edit','Choose one',$3,'sent',ascii(substr($1,1,1)),ascii(substr($1,1,1)),$4)`,
				tc.id, chat, keys, now.Add(-2*time.Minute))
		}
	}
	for range 2 {
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			if err := telegramCheckDecisionDelivery(q, now); err != nil {
				return err
			}
			return telegramPrivateDecisions(q, now)
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		id, reason string
		resend     bool
	}{
		{"missing", "not enqueued", true}, {"wrong-chat", "not enqueued", true},
		{"failed", "send failed", true}, {"collapsed", "card collapsed", true},
		{"pending", "send failed to acknowledge (pending)", false},
		{"unknown", "send failed to acknowledge (outcome unknown)", false},
		{"usable", "", false}, {"repaired", "", false}, {"fresh", "", false}, {"bot", "", false},
	} {
		var problems, resends int
		var reason string
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), coalesce(max(p.text), ''),
			(SELECT count(*) FROM telegram_outbox WHERE id='qp:'||$1||':resend' AND chat_id=$2)
			FROM problem p JOIN question q ON p.cause='telegram-card:'||q.code WHERE q.id=$1`, tc.id, chat).Scan(&problems, &reason, &resends)
		if err != nil {
			t.Fatal(err)
		}
		if (resends == 1) != tc.resend || tc.reason == "" && problems != 0 ||
			tc.reason != "" && (problems != 1 || !strings.HasSuffix(reason, tc.reason)) {
			t.Fatalf("%s: Problems=%d reason=%q resends=%d", tc.id, problems, reason, resends)
		}
	}
	lifecycleSQL(t, e, `UPDATE telegram_outbox SET state='failed' WHERE id='qp:pending'`)
	for range 2 {
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			return telegramCheckDecisionDelivery(q, now)
		}); err != nil {
			t.Fatal(err)
		}
	}
	var problems, retries int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*),
		(SELECT count(*) FROM telegram_outbox WHERE id='qp:pending:resend')
		FROM problem p JOIN question q ON p.cause='telegram-card:'||q.code WHERE q.id='pending'`).Scan(&problems, &retries); err != nil {
		t.Fatal(err)
	}
	if problems != 1 || retries != 1 {
		t.Fatalf("pending card after refusal: Problems=%d resends=%d", problems, retries)
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		card, err := q.db().TelegramOutboxGet(q.ctx(), "qp:fresh")
		if err != nil {
			return err
		}
		if card.ChatID != chat || !strings.Contains(card.Text, "Choose a draft from the attached evidence") ||
			!strings.Contains(card.Text, say("ru", "replyToAnswer", "")) ||
			!strings.Contains(string(card.Payload), "https://fleet.example.test") {
			t.Fatal("fresh implicit human question lost its private reply path")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTelegramAcceptanceSourceAndLocalizedCopy(t *testing.T) {
	e := openTestCoordinator(t, false)
	const id = "accept-copy"
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,wait_reason,directed_by)
		VALUES ('accept-task','hello-world','Trace delayed receipts','waiting','awaiting result',$1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,data)
		VALUES ('accept-execution','agent_run','succeeded','confirmed','accept-task',
		        '{"report":{"summary":"Delivered the diagnosis-only outcome. Compared the receipts across three hosts. Internal notes follow."}}')`)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,execution_id,text,options,addressed_to)
		VALUES ($1,'acceptance','hello-world','accept-task','accept-execution','Accept the result of: Trace delayed receipts',
		        '["accepted","rejected"]',$2)`, id, testOwnerEmail)
	lifecycleSQL(t, e, `UPDATE question SET state='answered',answer='accepted',answered_by=$2,answered_at=now() WHERE id=$1`, id, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,kind,state,telegram_message_id,text)
		VALUES ('qp:'||$1,918009,'text','sent',110,'Earlier original')`, id)
	err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		row, data, _, err := telegramPrivateDecision(q, id, true)
		if err != nil {
			return err
		}
		source, _, err := telegramDecisionContent(q, row, data, "acceptance", "ru", nil, true)
		if err != nil {
			return err
		}
		if !strings.Contains(source, "Compared the receipts across three hosts. (На языке источника)") {
			t.Fatalf("source fallback missing or mislabeled: %s", source)
		}
		if strings.Contains(source, "diagnosis-only") || strings.Contains(source, "Internal notes follow") || strings.Contains(source, "Рекомендация") {
			t.Fatalf("source fallback is verbose or invented a recommendation: %s", source)
		}
		data.InboxRecommendation = &contract.QuestionRecommendation{Option: "accepted", Reason: "Readback established the cause."}
		data.InboxPresentation = &contract.TelegramDecisionPresentation{
			Language: "ru",
			Summary:  "Результат: Сопоставлены задержки получения данных на трёх хостах. Причина установлена.",
			Reason:   ptr("Замеры подтвердили причину."),
			Options: map[string]contract.TelegramDecisionOption{
				"accepted": {Label: "Принять отчёт", Effect: "Закрыть задачу с подтверждённым диагнозом."},
				"rejected": {Label: "Вернуть отчёт", Effect: "Оставить задачу открытой для дальнейших замеров."},
			},
		}
		open, keys, err := telegramDecisionContent(q, row, data, "acceptance", "ru", nil, true)
		if err != nil {
			return err
		}
		closed, history, err := telegramDecisionContent(q, row, data, "acceptance", "ru", nil, false)
		if err != nil {
			return err
		}
		for _, body := range []string{open, closed} {
			for _, want := range []string{"\n\nСопоставлены задержки", "\n\n1. ★ Закрыть задачу", "подтверждённым диагнозом",
				"дальнейших замеров", "Замеры подтвердили причину."} {
				if !strings.Contains(body, want) {
					t.Fatalf("localized card lacks %q: %s", want, body)
				}
			}
			for _, unwanted := range []string{"Принять результат работы?", "Результат:", "Исходное описание результата:",
				"Принять отчёт —", "Ответьте на сообщение", "diagnosis-only"} {
				if strings.Contains(body, unwanted) {
					t.Fatalf("localized card carries %q: %s", unwanted, body)
				}
			}
		}
		if !strings.Contains(string(jsonBytes(keys)), "qp:"+id+":0") || strings.Contains(string(jsonBytes(history)), "callback_data") {
			t.Fatal("live actions or history retirement missing")
		}
		if _, err := q.tx.Exec(q.ctx(), `UPDATE question SET state='answered',answer='accepted',answered_by=$2,answered_at=now(),
			data=$3 WHERE id=$1`, id, testOwnerEmail, jsonBytes(doc{
			"inboxPresentation": data.InboxPresentation, "inboxRecommendation": data.InboxRecommendation,
		})); err != nil {
			return err
		}
		if _, err := q.tx.Exec(q.ctx(), `INSERT INTO telegram_person(email,telegram_user_id,language) VALUES ($1,918009,'ru')`,
			testOwnerEmail); err != nil {
			return err
		}
		if _, err := q.tx.Exec(q.ctx(), `INSERT INTO telegram_outbox(id,chat_id,kind,state,telegram_message_id,edit_message_id,text)
			VALUES ('qp:'||$1,918009,'text','sent',110,NULL,'Earlier original'),
			       ('qlog:'||$1||':ru',918009,'edit','sent',110,110,'Earlier localized history') ON CONFLICT (id) DO NOTHING`, id); err != nil {
			return err
		}
		edits, err := q.db().TelegramQuestionsEnded(q.ctx())
		if err != nil {
			return err
		}
		if len(edits) != 1 || edits[0].EditID != "qlog:"+id+":recommendation:ru" || edits[0].TelegramMessageID == nil ||
			*edits[0].TelegramMessageID != 110 || edits[0].AnsweredBy != testOwnerEmail || edits[0].Answer != "accepted" {
			t.Fatalf("legacy history repair lost the original answer or message: %+v", edits)
		}
		use, _, err := telegramPrivateDecisionEnd(q, edits[0])
		if err != nil {
			return err
		}
		if !strings.Contains(use, "1. ★ Закрыть задачу") || !strings.Contains(use, "Выбрано: 1 · Принять отчёт · ") {
			t.Fatalf("repaired history did not keep the recommendation and answer: %s", use)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestTelegramMachineDirectedAgentQuestionRecipient(t *testing.T) {
	const machine = "fleet-machine-example"
	app := &App{}
	app.publishPeople(map[string]*Person{
		testOwnerEmail: {Email: testOwnerEmail, Owner: true},
		machine:        {Email: machine},
	})
	q := &Request{app: app}
	row := db.TelegramPrivateDecisionsRow{
		Kind: "agent_question", TaskID: new("machine-task"), Project: "hello-world",
		TaskDirector: machine, Holder: machine,
	}
	if recipient := telegramDecisionPerson(q, row, telegramDecisionData{}); recipient == nil || recipient.Email != testOwnerEmail {
		t.Errorf("unaddressed question: want owner, got %v", recipient)
	}

	row.Holder = "bot:fixture"
	row.AddressedTo = new("bot:fixture")
	if recipient := telegramDecisionPerson(q, row, telegramDecisionData{}); recipient != nil {
		t.Errorf("bot-addressed question: want no private recipient, got %v", recipient)
	}
}

func TestTelegramMachineDirectedDecisions(t *testing.T) {
	e := openTestCoordinator(t, false)
	machine := siteAgentsTestHeaders(t, e)
	var me contract.MeReply
	e.opInto(t, "me", doc{}, machine, &me)
	if deref(me.Email) != siteAgentsTestActor {
		t.Fatalf("unexpected credential identity: %v", me.Email)
	}
	previousOrigin := browserOrigin
	browserOrigin = "https://fleet.example.test"
	t.Cleanup(func() { browserOrigin = previousOrigin })
	const ownerChat, memberChat int64 = 918011, 918012 // invented
	const member = "agents@trial.test"
	for _, target := range []struct {
		email string
		chat  int64
	}{{testOwnerEmail, ownerChat}, {member, memberChat}} {
		lifecycleSQL(t, e, `INSERT INTO telegram_person(email,telegram_user_id,language) VALUES ($1,$2,'en')`, target.email, target.chat)
		lifecycleSQL(t, e, `INSERT INTO telegram_room(id,chat_id,kind) VALUES ($1,$2,'private')`, telegramRoomID(target.chat, 0), target.chat)
	}
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,wait_reason,directed_by)
		VALUES ('machine-task','hello-world','Review the result','waiting','awaiting result','site-agents')`)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,options,data,addressed_to,request_id) VALUES
		('machine-acceptance','acceptance','hello-world','machine-task','Review the result','["accepted","rejected"]','{}',NULL,NULL),
		('machine-human-only','operator_decision','hello-world','machine-task','Decide rollout','["A","B"]','{"humanOnly":true,"escalation":"product"}',NULL,NULL),
		('machine-addressed','operator_decision','hello-world','machine-task','Decide rollout','["A","B"]','{"humanOnly":true,"escalation":"product"}',$1,NULL),
		('machine-agent','agent_question','hello-world','machine-task','Authorize the verification scope','["A","B"]','{"escalation":"authority"}',NULL,'machine-agent'),
		('machine-overdue','agent_question','hello-world','machine-task','Authorize the earlier verification',NULL,'{"escalation":"authority"}',NULL,'machine-overdue'),
		('machine-bot','agent_question','hello-world','machine-task','Check with the bot',NULL,'{}','bot:fixture','machine-bot')`, member)
	now := time.Now()
	lifecycleSQL(t, e, `UPDATE question SET asked_at=$1 WHERE id IN ('machine-overdue','machine-bot')`, now.Add(-6*time.Minute))

	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		for range 2 {
			if err := telegramCheckDecisionDelivery(q, now); err != nil {
				return err
			}
			if err := telegramPrivateDecisions(q, now); err != nil {
				return err
			}
		}
		for id, chat := range map[string]int64{
			"machine-human-only": ownerChat, "machine-addressed": memberChat, "machine-agent": ownerChat,
		} {
			card, err := q.db().TelegramOutboxGet(q.ctx(), "qp:"+id)
			button := "qp:" + id + ":0"

			if err != nil || card.ChatID != chat || !strings.Contains(string(card.Payload), button) {
				t.Errorf("%s: want actionable card in chat %d, got chat=%d, error=%v", id, chat, card.ChatID, err)
			}
		}
		stale := jsonBytes(tgMarkup{InlineKeyboard: [][]map[string]string{{
			{"text": "Accept", "callback_data": "qp:machine-acceptance:0"},
			{"text": "Reject", "callback_data": "qp:machine-acceptance:1"},
		}}})
		filtered, err := telegramCurrentPrivateMarkup(q, "machine-acceptance", ownerChat, stale)
		if err != nil || strings.Contains(string(filtered), "qp:machine-acceptance:0") ||
			strings.Contains(string(filtered), "qp:machine-acceptance:1") {
			t.Fatalf("stale queued buttons survived the send check: %s, %v", filtered, err)
		}
		cards, err := q.db().TelegramCardDeliveries(q.ctx(), db.TelegramCardDeliveriesParams{QuestionID: "machine-overdue", ChatID: ownerChat})
		if err != nil || len(cards) != 1 || cards[0].ID != "qp:machine-overdue:resend" ||
			!telegramActionableCard(cards[0], "machine-overdue", "choice", "en", 0) {
			t.Fatalf("overdue question: want one actionable recovery card to owner, got %d cards, error=%v", len(cards), err)
		}
		for _, id := range []string{"qp:machine-bot", "qp:machine-bot:resend", "qp:machine-acceptance", "qp:machine-acceptance:resend"} {
			if _, err := q.db().TelegramOutboxGet(q.ctx(), id); !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("%s: want no private card, got %v", id, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var answer contract.QuestionRow
	e.opInto(t, "question_answer", doc{"questionId": "machine-human-only", "answer": "A"}, machine, &answer)
	if deref(answer.AnsweredBy) != siteAgentsTestActor || deref(answer.Answer) != "A" {
		t.Fatalf("machine answer to the human-routed Telegram decision: %+v", answer)
	}

}

func TestTelegramOutsideProjectDecisions(t *testing.T) {
	e := openTestCoordinator(t, false)
	const ownerChat, memberChat int64 = 918009, 918010 // invented
	const member = "member@trial.test"
	for _, target := range []struct {
		email string
		chat  int64
	}{{testOwnerEmail, ownerChat}, {member, memberChat}} {
		lifecycleSQL(t, e, `INSERT INTO telegram_person(email,telegram_user_id,language) VALUES ($1,$2,'en')`, target.email, target.chat)
		lifecycleSQL(t, e, `INSERT INTO telegram_room(id,chat_id,kind) VALUES ($1,$2,'private')`, telegramRoomID(target.chat, 0), target.chat)
	}
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,directed_by) VALUES
		('machine-conversation','hello-world','site-agents'), ('unscoped-conversation',NULL,'site-agents'),
		('room-conversation',NULL,$1), ('person-conversation',NULL,$1), ('legacy-project-conversation','desiign',$1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO telegram_work(id,room_id,session_id,title,created_by)
		VALUES ('bound',$1,'room-conversation','Bound conversation',$2)`, telegramRoomID(ownerChat, 0), testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,text,session_id,addressed_to,asked_by,data,options)
		 VALUES ('inherited','operator_decision','Choose a product option','machine-conversation',NULL,'fleet','{"escalation":"product"}','["A","B"]'),
		        ('unscoped','operator_decision','Decide rollout scope','unscoped-conversation',NULL,'fleet','{"escalation":"product"}','["A","B"]'),
		        ('director','operator_decision','Decide with the director','person-conversation',NULL,'fleet','{"escalation":"product"}','["A","B"]'),
		        ('unclassified','operator_decision','Review an unclassified status','unscoped-conversation',NULL,'fleet','{}','["A","B"]'),
		        ('addressed','operator_decision','Choose a product option',NULL,$1,'fleet','{}','["A","B"]'),
		        ('legacy-project','operator_decision','Choose a project option','legacy-project-conversation',$1,'fleet','{"escalation":"product"}','["A","B"]'),
		        ('protected','operator_decision','Private project context','machine-conversation',$1,'fleet','{}','["A","B"]'),
		        ('recovery','operator_decision','Retry a failed technical step','unscoped-conversation',NULL,'fleet','{"idle":true,"taskRecovery":"run_failed"}','["Retry"]'),
		        ('bot','operator_decision','Choose a product option','unscoped-conversation','bot:fixture','fleet','{"escalation":"product"}','["A","B"]'),
		        ('room','operator_decision','Decision in a bound room','room-conversation',$2,'fleet','{"escalation":"product"}','["A","B"]')`, member, testOwnerEmail)
	setOwner := func(settings doc) {
		var result contract.PersonSettings
		e.opInto(t, "person_settings_set", doc{"telegramNotify": settings}, e.ownerHeaders(), &result)
	}
	read := func(expected map[string]int64) {
		t.Helper()
		err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			for range 2 {
				if err := telegramPrivateDecisions(q, time.Now()); err != nil {
					return err
				}
			}
			for _, id := range []string{"inherited", "unscoped", "director", "unclassified", "addressed", "legacy-project", "protected", "recovery", "bot", "room"} {
				card, err := q.db().TelegramOutboxGet(q.ctx(), "qp:"+id)
				chat := expected[id]
				if chat == 0 && errors.Is(err, pgx.ErrNoRows) {
					continue
				}
				if err != nil || card.ChatID != chat || !strings.Contains(string(card.Payload), "qp:"+id+":0") {
					t.Fatalf("%s: want eligible=%t and private, got chat=%d, error=%v", id, chat != 0, card.ChatID, err)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	setOwner(doc{"choice": "off"})
	read(map[string]int64{"legacy-project": memberChat})
	setOwner(doc{"choice": "instant", "projects": []string{"-"}})
	read(map[string]int64{"unscoped": ownerChat, "director": ownerChat, "legacy-project": memberChat})
	setOwner(doc{"projects": []string{}})
	read(map[string]int64{"unscoped": ownerChat, "director": ownerChat, "inherited": ownerChat, "legacy-project": memberChat})

	lifecycleSQL(t, e, `UPDATE question SET asked_at=now()-interval '10 minutes' WHERE id='room'`)
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		if err := telegramCheckDecisionDelivery(q, time.Now()); err != nil {
			return err
		}
		if _, err := q.db().TelegramOutboxGet(q.ctx(), "qp:room:resend"); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal("overdue room question was retried in the private chat")
		}
		// A room can be bound between queueing a private card and sending it.
		if err := telegramOutbox(q, db.TelegramOutboxAddParams{ID: "qp:room", ChatID: ownerChat, Kind: "text", Text: "Stale private card"}); err != nil {
			return err
		}
		claim := &kitClaim{Key: "qp:room"}
		if err := telegramSendStep(q, time.Now(), claim); err != nil {
			return err
		}
		if _, err := q.db().TelegramOutboxGet(q.ctx(), claim.Key); !errors.Is(err, pgx.ErrNoRows) || claim.Call != nil {
			t.Fatal("private dispatch did not defer to the room route")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	memberHeaders := e.ownerHeaders()
	memberHeaders["X-Fleet-Person"] = member
	var legacyAnswer contract.QuestionRow
	e.opInto(t, "question_answer", doc{"questionId": "legacy-project", "answer": "A"}, memberHeaders, &legacyAnswer)
	if deref(legacyAnswer.AnsweredBy) != member {
		t.Fatalf("legacy linked question did not inherit project authority: %+v", legacyAnswer)
	}
	var linked contract.QuestionsListReply
	e.opInto(t, "questions_list", doc{"questionId": "addressed"}, memberHeaders, &linked)
	if len(linked.Questions) != 1 || linked.Questions[0].Id != "addressed" || deref(linked.Questions[0].AnswerEligibility) != "read-only" {
		t.Fatal("the routed recipient should be able to read the ungranted projectless question")
	}
	e.opInto(t, "questions_list", doc{"questionId": "inherited"}, memberHeaders, &linked)
	if len(linked.Questions) != 0 {
		t.Fatal("an unrelated member could read the projectless decision")
	}
	lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,kind,state,text,telegram_message_id,sent_at)
		VALUES ('qp:addressed',$1,'text','sent','Earlier projectless card',990,now())`, memberChat)
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		_, err := q.db().TelegramUpdateAdd(q.ctx(), db.TelegramUpdateAddParams{ID: "tg:990", UpdateID: 990, Payload: jsonBytes(tgUpdate{
			CallbackQuery: &tgCallback{ID: "invented-projectless-tap", From: tgUser{ID: memberChat}, Data: "qp:addressed:1",
				Message: &tgMessage{MessageID: 990, Chat: tgChat{ID: memberChat, Type: "private"}}},
		})})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	e.telegramPass(t, "telegram-intake")
	var state string
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM question WHERE id='addressed'`).Scan(&state)
	if err != nil || state != "open" {
		t.Fatalf("Telegram routing granted a projectless answer: state=%s, error=%v", state, err)
	}

}

func TestTelegramActionDecisionContextAndHistory(t *testing.T) {
	e := openTestCoordinator(t, false)
	const chat int64 = 918011 // invented
	lifecycleSQL(t, e, `INSERT INTO telegram_person(email,telegram_user_id,language) VALUES ($1,$2,'ru')`, testOwnerEmail, chat)
	lifecycleSQL(t, e, `INSERT INTO telegram_room(id,chat_id,kind) VALUES ($1,$2,'private')`, telegramRoomID(chat, 0), chat)
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,directed_by) VALUES ('action-session','hello-world','site-agents')`)
	lifecycleSQL(t, e, `INSERT INTO question(id,project_id,kind,text,session_id,addressed_to,asked_by,data,options) VALUES
		('outside',NULL,'operator_decision','Approve restoring the billing connection.','action-session',NULL,'fleet','{"escalation":"only-you"}','[]'),
		('taskless','hello-world','operator_decision','Confirm the rollout for billing.','action-session',NULL,'fleet','{"escalation":"only-you"}','[]'),
		('directed','hello-world','operator_decision','Choose the rollout.','action-session',$1,'fleet','{"escalation":"product"}','["A","B"]'),
		('unclassified','hello-world','operator_decision','Technical status.','action-session',NULL,'fleet','{}','[]'),
		('rotate','hello-world','secret','Add a gitlab key for connection sample-gitlab: private reason',NULL,NULL,'fleet','{}','{"connection":"sample-gitlab"}')`, testOwnerEmail)

	push := func() {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			return telegramPrivateDecisions(q, time.Now())
		}); err != nil {
			t.Fatal(err)
		}
	}
	push()
	readCard := func(id string) db.TelegramOutbox {
		t.Helper()
		card, err := db.New(e.ownerStore.pool).TelegramOutboxGet(e.ctx, id)
		if err != nil {
			t.Errorf("%s: %v", id, err)
		}
		return card
	}
	for id, context := range map[string]string{
		"outside":  "Approve restoring the billing connection.",
		"taskless": "Confirm the rollout for billing.",
		"directed": "Choose the rollout.",
		"rotate":   "sample-gitlab",
	} {
		card := readCard("qp:" + id)
		if card.ChatID != chat || !strings.Contains(card.Text, context) || strings.Contains(card.Text, "private reason") {
			t.Errorf("%s: expected action context in the linked chat, got %q in %d", id, card.Text, card.ChatID)
		}
	}
	var unexpected bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM telegram_outbox WHERE id='qp:unclassified')`).Scan(&unexpected); err != nil || unexpected {
		t.Fatalf("unclassified machine decision routed to a person: %t, %v", unexpected, err)
	}
	lifecycleSQL(t, e, `UPDATE telegram_outbox SET state='sent',telegram_message_id=99,sent_at=now(),
		text='Можете выполнить запрошенное действие в Fleet?' WHERE id='qp:taskless'`)
	push()
	upgraded := readCard("qcopy:taskless:action-context")
	if upgraded.EditMessageID == nil || *upgraded.EditMessageID != 99 ||
		!strings.Contains(upgraded.Text, "Confirm the rollout") ||
		!strings.Contains(upgraded.Text, " · hello-world") {
		t.Errorf("open card was not updated in place with action and project context: %q", upgraded.Text)
	}

	// An existing closed card is repaired on its original message. A newly
	// closed card uses the same output boundary as the history repair.
	lifecycleSQL(t, e, `UPDATE telegram_outbox SET state='sent',telegram_message_id=100,sent_at=now() WHERE id='qp:outside';
		UPDATE telegram_outbox SET state='sent',telegram_message_id=101,sent_at=now() WHERE id='qp:rotate';
		UPDATE telegram_outbox SET state='sent',telegram_message_id=102,sent_at=now() WHERE id='qp:directed'`)
	receipt := keyAnswer("sample-gitlab", "aabbccddeeff", "active")
	lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,kind,state,telegram_message_id,edit_message_id,text,sent_at)
		VALUES ('qlog:outside',$1,'edit','sent',100,100,'Можете выполнить запрошенное действие в Fleet?' || chr(10) || '✓ Ответ: Done · Автор неизвестен',now()),
		       ('qlog:rotate',$1,'edit','sent',101,101,'✓ Ответ: ' || $2,now())`, chat, receipt)
	lifecycleSQL(t, e, `UPDATE question SET state='answered',answer='Done',answered_by=$1,answered_at=now() WHERE id='outside'`, deliveryActor)
	lifecycleSQL(t, e, `UPDATE question SET state='answered',answer=$1,answered_by=$2,answered_at=now() WHERE id='rotate'`, receipt, testOwnerEmail)
	lifecycleSQL(t, e, `UPDATE question SET state='answered',answer='{"token":"invented-value"}',answered_by=$1,answered_at=now() WHERE id='directed'`, testOwnerEmail)

	for range 2 {
		if err := e.app.store.Write(e.ctx, nil, nil, telegramCloseDecisions); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		id      string
		message int64
		want    string
	}{
		{"qlog:outside:context", 100, "✓ Выбрано: Done · Fleet,"},
		{"qlog:rotate:context", 101, "✓ Выбрано: Ключ для подключения sample-gitlab активен · Owner,"},
		{"qlog:directed", 102, "✓ Выбрано: Подробности ответа в Fleet · Owner,"},
	} {
		edit := readCard(tc.id)
		if edit.EditMessageID == nil || *edit.EditMessageID != tc.message || !strings.Contains(edit.Text, "\n\n"+tc.want) ||
			strings.Contains(edit.Text, `"connection"`) || strings.Contains(edit.Text, "Автор неизвестен") ||
			strings.Contains(edit.Text, "invented-value") || strings.Contains(edit.Text, "private reason") {
			t.Errorf("%s: incorrect history edit: %q", tc.id, edit.Text)
		}
		rich := tgRichFormatted(edit, time.Now())
		if rich == nil || !strings.Contains(rich.Markdown, "\n\u00a0  \n✓ Выбрано:") {
			t.Errorf("%s: rich answer has no visible blank line: %+v", tc.id, rich)
		}
	}
}
