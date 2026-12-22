package main

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"fleet/coordinator/db"
)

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

// The text cues of a Telegram message: a status ping, an approval, a cue for new work, a back reference and a forced
// new task each read the phrases they name and no others.
func TestTelegramTextCues(t *testing.T) {
	lower := func(re interface{ MatchString(string) bool }) func(string) bool {
		return func(s string) bool { return re.MatchString(strings.ToLower(s)) }
	}
	for _, c := range []struct {
		name  string
		match func(string) bool
		cases map[string]bool
	}{
		{"status ping", isStatusPing, map[string]bool{"So?": true, "??": true, "sooo?": true, "ну?": true, "Что там?": true, "is it live?": true,
			"so all is live?": true, "make mockup": false, "show mobile also": false, "so ull do it or?": false, "ok": false}},
		{"approval", isApprovalText, map[string]bool{"good u can live": true, "Go live": true, "live it, works": true, "use it i allow": true, "давай": true,
			"выкатывай": true, "not now": false, "don't release it yet": false, "не выкатывай": false, "make mockup": false, "show mobile also": false}},
		{"new work cue", lower(newWorkCue), map[string]bool{"Новая задача: сколько вопросов": true, "Другой вопрос: сколько всего": true, "new task: x": true,
			"Another thing": true, "А какая из этих трёх самая старая?": false, "show mobile also": false, "newsletter draft": false}},
		{"back reference", lower(backReference), map[string]bool{"А какая из этих трёх самая старая?": true, "а его когда закрыли?": true, "which of them is oldest?": true,
			"Сколько хостов онлайн?": false, "how many hosts are online?": false, "этаж": false}},
		{"force new work", lower(forceNewWork), map[string]bool{"Новая задача: какие варианты приёма платежей": true, "Другой вопрос: сколько всего": true,
			"New task: list hosts": true, "новый дизайн шапки": false, "А какая из этих новая?": false}},
	} {
		for text, want := range c.cases {
			if c.match(text) != want {
				t.Errorf("%s %q: %v", c.name, text, !want)
			}
		}
	}
	if got := workTitle(forceNewWork.ReplaceAllString("Новая задача: какие варианты оплаты", "")); got != "какие варианты оплаты" {
		t.Errorf("title %q", got)
	}
}

func TestTelegramPlainHasNoMarks(t *testing.T) {
	if got := tgPlain("**1.261125.63** see [PR](https://x/1) and `code`"); got != "1.261125.63 see PR (https://x/1) and code" {
		t.Fatal(got)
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
