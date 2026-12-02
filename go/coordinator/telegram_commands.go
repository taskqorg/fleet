// The Telegram channel's commands (docs/designs/fleet-telegram.md, Commands): one registry, telegramCommands, is the
// only source of what a command is called, where it works, what it does and how it reads in each language. Dispatch
// (telegramCommand), /help and the bot's command menu (setMyCommands, per language and chat kind) are all built from
// it, so help never drifts from what the channel does; TestTelegramCommandRegistry checks every command has every
// language. PilotQ built /help from such a catalogue (catalog.rs); Fleet adds the menu.
package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

// tgCommand: one command of the channel.
type tgCommand struct {
	name   string
	where  string // "any", "private" or "group": the chats it works in and is offered in
	hidden bool   // works, but neither /help nor the menu lists it
	words  map[string]tgCommandWords
	run    func(x *tgCommandCall) error
}

// tgCommandWords: a command in one language: its argument hint and what it does, for /help and the menu.
type tgCommandWords struct{ args, does string }

// tgCommandCall: one command a person sent.
type tgCommandCall struct {
	q     *Request
	now   time.Time
	c     *kitClaim
	row   *db.TelegramUpdate
	room  db.TelegramRoom
	m     *tgMessage
	tp    db.TelegramPerson
	p     *Person
	args  []string
	lang  string
	reply func(body string) error
}

var telegramCommands []tgCommand

func init() {
	telegramCommands = []tgCommand{
		{name: "help", where: "any", run: func(x *tgCommandCall) error { return x.reply(telegramHelp(x.lang, x.room.Kind)) },
			words: map[string]tgCommandWords{"en": {"", "what works here"}, "ru": {"", "что здесь работает"}}},
		{name: "start", where: "any", hidden: true, run: func(x *tgCommandCall) error { return x.reply(telegramHelp(x.lang, x.room.Kind)) },
			words: map[string]tgCommandWords{"en": {"", "what works here"}, "ru": {"", "что здесь работает"}}},
		{name: "now", where: "any", run: func(x *tgCommandCall) error {
			body, err := telegramGlance(x.q, x.now, x.room, x.tp)
			if err != nil {
				return err
			}
			return x.reply(body)
		}, words: map[string]tgCommandWords{"en": {"", "where the work here stands"}, "ru": {"", "как дела у работы здесь"}}},
		{name: "needs", where: "any", run: func(x *tgCommandCall) error {
			n, err := telegramNeeds(x.q, x.row, x.room, x.tp)
			if err != nil || n > 0 {
				return err
			}
			return x.reply(say(x.lang, "noNeeds", ""))
		}, words: map[string]tgCommandWords{"en": {"", "open questions, with buttons"}, "ru": {"", "открытые вопросы с кнопками"}}},
		{name: "status", where: "any", run: func(x *tgCommandCall) error {
			if len(x.args) > 0 {
				body, err := telegramTaskStatus(x.q, x.tp, x.args[0])
				if err != nil {
					return err
				}
				return x.reply(body)
			}
			return telegramStatusAnswer(x.q, x.now, x.row, x.room, x.m, x.tp, nil)
		}, words: map[string]tgCommandWords{"en": {"[task]", "where a task or the work here stands"}, "ru": {"[задача]", "как дела у задачи или у работы здесь"}}},
		{name: "stop", where: "any", run: telegramStop,
			words: map[string]tgCommandWords{"en": {"", "stop the runs answering this chat"}, "ru": {"", "остановить запуски, которые отвечают в этот чат"}}},
		{name: "new", where: "private", run: func(x *tgCommandCall) error {
			// The private room's current conversation closes; the next message starts a new one (telegramDeliver).
			if err := x.q.db().TelegramRoomCloseWork(x.q.ctx(), x.room.ID); err != nil {
				return err
			}
			return x.reply(say(x.lang, "newHome", ""))
		}, words: map[string]tgCommandWords{"en": {"", "start a new conversation"}, "ru": {"", "начать новый разговор"}}},
		{name: "notify", where: "private", run: telegramNotifyCommand,
			words: map[string]tgCommandWords{"en": {"", "settings for private decision cards"}, "ru": {"", "настройки уведомлений о решениях"}}},
		{name: "version", where: "any", run: func(x *tgCommandCall) error { return x.reply(say(x.lang, "version", version)) },
			words: map[string]tgCommandWords{"en": {"", "the running Fleet version"}, "ru": {"", "запущенная версия Fleet"}}},
	}
	for lang, words := range map[string]map[string]string{
		"en": {
			"helpIntro":       "Write as usual: each message goes to its piece of work, and an agent answers here.",
			"helpTail":        "So? or ?? answers from Fleet without waking anyone. Reply to a question to answer it.",
			"version":         "Fleet `%s`",
			"noRun":           "Nothing is running for this chat.",
			"stopped":         "Stop requested.",
			"runStoppedReply": "Stopped.",
			"statusStopped":   "■ Stopped",
		},
		"ru": {
			"helpIntro":       "Пишите как обычно: каждое сообщение попадает в свою работу, агент отвечает здесь.",
			"helpTail":        "«Ну?» или «??» отвечаются из Fleet, никого не будя. Ответьте на вопрос реплаем, чтобы ответить.",
			"version":         "Fleet `%s`",
			"noRun":           "Для этого чата ничего не запущено.",
			"stopped":         "Остановка запрошена.",
			"runStoppedReply": "Остановлено.",
			"statusStopped":   "■ Остановлено",
		},
	} {
		for k, v := range words {
			telegramWords[lang][k] = v
		}
	}
}

// telegramCommandFor: the registry entry a chat kind may use, or nil.
func telegramCommandFor(name, kind string) *tgCommand {
	for i := range telegramCommands {
		c := &telegramCommands[i]
		if c.name == name && tgCommandIn(c, kind) {
			return c
		}
	}
	return nil
}

func tgCommandIn(c *tgCommand, kind string) bool {
	switch c.where {
	case "private":
		return kind == "private"
	case "group":
		return kind != "private"
	}
	return true
}

// tgWordsOf: a command's words in a language, English when it has none.
func tgWordsOf(c *tgCommand, lang string) tgCommandWords {
	if w, ok := c.words[lang]; ok {
		return w
	}
	return c.words["en"]
}

// telegramHelp renders /help for a language and chat kind from the registry.
func telegramHelp(lang, kind string) string {
	lines := []string{say(lang, "helpIntro", ""), ""}
	for i := range telegramCommands {
		c := &telegramCommands[i]
		if c.hidden || !tgCommandIn(c, kind) {
			continue
		}
		w := tgWordsOf(c, lang)
		head := "/" + c.name
		if w.args != "" {
			head += " " + w.args
		}
		lines = append(lines, "- "+head+": "+w.does)
	}
	return strings.Join(append(lines, "", say(lang, "helpTail", "")), "\n")
}

// telegramCommand runs a command of the registry; false when the text is no command of the channel (it then goes to
// the work as any message).
func telegramCommand(q *Request, now time.Time, c *kitClaim, row *db.TelegramUpdate, room db.TelegramRoom, m *tgMessage, tp db.TelegramPerson, p *Person, text string) (bool, error) {
	fields := strings.Fields(text)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return false, nil
	}
	name, bot, _ := strings.Cut(strings.TrimPrefix(fields[0], "/"), "@")
	telegramHealth.Lock()
	me := telegramHealth.botUsername
	telegramHealth.Unlock()
	if bot != "" && !strings.EqualFold(bot, me) {
		return false, nil
	}
	cmd := telegramCommandFor(strings.ToLower(name), room.Kind)
	if cmd == nil {
		return false, nil
	}
	x := &tgCommandCall{q: q, now: now, c: c, row: row, room: room, m: m, tp: tp, p: p, args: fields[1:], lang: tp.Language}
	x.reply = func(body string) error {
		return telegramOutbox(q, db.TelegramOutboxAddParams{ID: "cmd:" + row.ID, ChatID: room.ChatID, ThreadID: room.ThreadID, Kind: "text", ReplyTo: &m.MessageID, Text: body})
	}
	return true, cmd.run(x)
}

// telegramStop (/stop): a stop request, as the person, for each unfinished run answering a message of this chat (a
// group room's topic, or the private chat). The confirmation follows the stops (telegramIntakeStep, tgDelivered.notice).
func telegramStop(x *tgCommandCall) error {
	turns, err := x.q.db().TelegramTurnsInRoom(x.q.ctx(), db.TelegramTurnsInRoomParams{ChatID: x.room.ChatID, ThreadID: x.room.ThreadID})
	if err != nil {
		return err
	}
	runs := map[string]bool{}
	for _, t := range turns {
		ms, err := messagesBySession(x.q, t.SessionID, &t.RequestID)
		if err != nil {
			return err
		}
		if len(ms) == 0 || ms[0].ExecutionID == "" {
			continue
		}
		e, err := getExecution(x.q, ms[0].ExecutionID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && e.terminal() {
			continue
		} else if err != nil {
			return err
		}
		runs[e.ID] = true
	}
	if len(runs) == 0 {
		return x.reply(say(x.lang, "noRun", ""))
	}
	ids := make([]string, 0, len(runs))
	for id := range runs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	a, p := x.q.app, x.p
	x.c.Call = func(ctx context.Context) any {
		out := tgDelivered{notice: "stopped"}
		pq := scopedRequest(ctx, a, p)
		out.err = a.store.Write(ctx, pq, []string{GLOBAL}, func(pq *Request) error {
			if err := refreshRequestAccess(pq); err != nil {
				return err
			}
			for _, id := range ids {
				pq.body = jsonBytes(contract.ExecutionStopRequest{ExecutionId: id})
				if _, err := operations["execution_stop"].h(pq); err != nil {
					return fmt.Errorf("%s: %w", id, err)
				}
			}
			return nil
		})
		return out
	}
	return nil
}

// A binding or language change keeps the existing immediate refresh. Chat activity
// makes a recovered target eligible without advancing a refusal's retry.
func telegramMenuStale(resetRetry bool) {
	telegramHealth.Lock()
	telegramHealth.menuSet = false
	if resetRetry {
		telegramHealth.menuRetryAt = time.Time{}
	}
	telegramHealth.menuRevision++
	telegramHealth.Unlock()
}

// Recover from committed activity independently of the update journal transaction.
func telegramMenuRecover(ctx context.Context, a *App, botID int64) error {
	if botID == 0 {
		return nil
	}
	return a.store.Write(ctx, nil, nil, func(q *Request) error {
		cleared, err := q.db().TelegramMenuMissingRecover(q.ctx(), botID)
		if err == nil && cleared > 0 {
			afterCommit(q, func() { telegramMenuStale(false) })
		}
		return err
	})
}

// tgMenuCommands: the menu of a chat kind in a language.
func tgMenuCommands(kind, lang string) []map[string]string {
	commands := []map[string]string{}
	for i := range telegramCommands {
		c := &telegramCommands[i]
		if c.hidden || !tgCommandIn(c, kind) {
			continue
		}
		commands = append(commands, map[string]string{"command": c.name, "description": tgWordsOf(c, lang).does})
	}
	return commands
}

type tgMenuBot struct {
	id  int64
	key string
}

// telegramMenu sets the bot's command menu from the registry: for private chats and for groups, in each language
// Fleet speaks (English also as the default for other languages). Telegram picks those by the app's language, so each
// linked person also gets their Fleet language's menu in their private chat and, as a member, in every group room
// Fleet knows (owner-tester: a Russian person with an English app saw English). Once per coordinator start, after
// getMe, and again after a link or language change.
func telegramMenu(ctx context.Context, a *App, bot tgMenuBot) error {
	var people []db.TelegramPerson
	var rooms []db.TelegramRoom
	var missingRows []db.TelegramMenuMissing
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		if people, err = q.db().TelegramPersonList(q.ctx()); err != nil {
			return err
		}
		if rooms, err = q.db().TelegramRoomList(q.ctx()); err != nil {
			return err
		}
		missingRows, err = q.db().TelegramMenuMissingList(q.ctx(), bot.id)
		return err
	}); err != nil {
		return err
	}
	missing := make(map[int64]db.TelegramMenuMissing, len(missingRows))
	for _, row := range missingRows {
		missing[row.ChatID] = row
	}

	groups := map[int64]struct{}{}
	skippedPrivate, skippedGroups := 0, 0
	defer func() {
		if span := obs.From(ctx); span != nil && span.Name == "pass.telegram-poll" {
			span.Set("fleet.telegram_menu.skipped_private_chats", fmt.Sprint(skippedPrivate))
			span.Set("fleet.telegram_menu.skipped_groups", fmt.Sprint(skippedGroups))
		}
	}()
	for _, r := range rooms {
		if telegramGroup(r.Kind) {
			groups[r.ChatID] = struct{}{}
		}
	}
	var failures []error
	for _, p := range people {
		if p.TelegramUserID == 0 {
			continue
		}
		lang := or(p.Language, "en")
		// A person who never opened the bot's private chat has no chat for the scope: Telegram answers "chat not
		// found". The defaults below still give them a menu.
		private := missing[p.TelegramUserID]
		if private.Confirmed && private.LinkedAt != nil && private.LinkedAt.Equal(p.LinkedAt) {
			skippedPrivate++
		} else if _, err := telegramSetChatMenu(ctx, a, bot, private, &p.LinkedAt, "private", lang, tgScope{Type: "chat", ChatID: p.TelegramUserID}); err != nil {
			failures = append(failures, err)
			var deferred *providerPollDeferred
			if !errors.As(err, &deferred) {
				return errors.Join(failures...)
			}
		}
		for g := range groups {
			if missing[g].Confirmed {
				skippedGroups++
				delete(groups, g)
				continue
			}
			result, err := telegramSetChatMenu(ctx, a, bot, missing[g], nil, "group", lang, tgScope{Type: "chat_member", ChatID: g, UserID: p.TelegramUserID})
			if result.available {
				delete(missing, g)
			}
			if result.missingChat {
				delete(groups, g)
			}
			if err != nil {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(append(failures, telegramMenuDefaults(ctx, a))...)
}

// Only the exact chat-not-found reply contributes durable evidence. A first miss
// leaves the chat eligible. Another missing member never confirms a missing chat.
func telegramSetChatMenu(ctx context.Context, a *App, bot tgMenuBot, previous db.TelegramMenuMissing, linkedAt *time.Time, kind, lang string, scope tgScope) (tgMenuResult, error) {
	result, callErr := telegramSetMenu(ctx, a, kind, lang, scope, "")
	if bot.id == 0 || bot.key != result.key {
		return result, callErr
	}
	if result.notFoundAt.IsZero() && (!result.available || previous.ChatID == 0) {
		return result, callErr
	}
	err := a.store.Write(ctx, nil, nil, func(q *Request) error {
		if result.available {
			_, err := q.db().TelegramMenuMissingClear(q.ctx(), db.TelegramMenuMissingClearParams{
				BotID: bot.id, ChatID: scope.ChatID, BeforeAt: time.Now(),
			})
			return err
		}
		return q.db().TelegramMenuMissingRecord(q.ctx(), db.TelegramMenuMissingRecordParams{
			BotID: bot.id, ChatID: scope.ChatID, LinkedAt: linkedAt, RejectedAt: result.notFoundAt,
		})
	})
	if err != nil {
		return result, errors.Join(callErr, errors.New("telegram: could not record command menu availability"))
	}
	return result, callErr
}

type tgMenuResult struct {
	missingChat bool
	available   bool
	notFoundAt  time.Time
	key         string
}

func telegramMenuTarget(scope tgScope, code string) providerPollTarget {
	return providerPollTarget{
		provider: "telegram", resource: fmt.Sprintf("command menu scope %s (language %q)", scope.Type, code),
		route: telegramConn, endpoint: "set_my_commands", selector: string(jsonBytes(scope)),
	}
}

// telegramSetMenu treats only Telegram's explicit missing-target replies as skips. A missing member
// leaves other members of the group eligible, while a missing chat can be skipped for the whole pass.
func telegramSetMenu(ctx context.Context, a *App, kind, lang string, scope tgScope, code string) (tgMenuResult, error) {
	args := tgArgs{Commands: tgMenuCommands(kind, lang), Scope: scope, LanguageCode: code}
	target := telegramMenuTarget(scope, code)
	return providerPoll(ctx, a, target, func() (tgMenuResult, providerPollReply, error) {
		startedAt := time.Now()
		line := telegramCall(ctx, a, target.endpoint, args)
		reply, err := tgParse(line)
		observation := providerGatewayReply(line)
		if err == nil {
			return tgMenuResult{available: true, key: deref(line.KeyFingerprint)}, observation, nil
		}
		if observation.status < 400 || observation.status >= 600 {
			return tgMenuResult{}, observation, errors.New("telegram: command menu call failed")
		}
		reason := "unknown"
		if !reply.OK {
			reason = telegramMenuReason(observation.status, reply.Description)
			observation.skipReason = telegramMenuSkip(scope.Type, reason)
		}
		telegramMenuRejection(ctx, startedAt, scope.Type, observation.status, reason)
		if observation.skipReason != "" {
			result := tgMenuResult{missingChat: observation.skipReason == "missing-chat", key: deref(line.KeyFingerprint)}
			if result.missingChat && reason == "chat-not-found" {
				result.notFoundAt = startedAt
			}
			return result, observation, nil
		}
		return tgMenuResult{}, observation, fmt.Errorf("telegram: command menu rejected (HTTP %d, %s)", observation.status, reason)
	})
}

// Match exact Telegram replies and emit fixed values. The reply description can contain private data.
func telegramMenuReason(status int16, description string) string {
	switch status {
	case 400:
		switch description {
		case "Bad Request: chat not found":
			return "chat-not-found"
		case "Bad Request: private chat not found":
			return "private-chat-not-found"
		case "Bad Request: group chat was upgraded to a supergroup chat":
			return "group-upgraded"
		case "Bad Request: PEER_ID_INVALID":
			return "peer-id-invalid"
		case "Bad Request: member not found":
			return "member-not-found"
		case "Bad Request: user not found":
			return "user-not-found"
		case "Bad Request: USER_ID_INVALID":
			return "user-id-invalid"
		case "Bad Request: BOT_COMMAND_INVALID":
			return "command-invalid"
		case "Bad Request: BOT_COMMAND_DESCRIPTION_INVALID":
			return "command-description-invalid"
		case "Bad Request: LANG_CODE_INVALID":
			return "language-code-invalid"
		case "Bad Request: USER_BOT_REQUIRED":
			return "bot-required"
		}
	case 403:
		switch description {
		case "Forbidden: the group chat was deleted":
			return "group-deleted"
		case "Forbidden: bot was kicked from the group chat", "Forbidden: bot was kicked from the supergroup chat":
			return "bot-kicked"
		case "Forbidden: bot is not a member of the group chat",
			"Forbidden: bot is not a member of the supergroup chat":
			return "bot-not-member"
		case "Forbidden: user is deactivated":
			return "user-deactivated"
		}
	}
	return "unknown"
}

func telegramMenuSkip(scope, reason string) string {
	switch reason {
	case "chat-not-found", "private-chat-not-found", "group-upgraded", "peer-id-invalid":
		if scope == "chat" || scope == "chat_member" {
			return "missing-chat"
		}
	case "member-not-found", "user-not-found", "user-id-invalid":
		if scope == "chat_member" {
			return "missing-member"
		}
	case "group-deleted", "bot-kicked", "bot-not-member":
		if scope == "chat_member" {
			return "missing-chat"
		}
	case "user-deactivated":
		if scope == "chat" {
			return "missing-chat"
		}
	}
	return ""
}

func telegramMenuRejection(ctx context.Context, at time.Time, scope string, status int16, reason string) {
	switch scope {
	case "chat", "chat_member", "all_private_chats", "all_group_chats":
	default:
		scope = "unknown"
	}
	_, span := obs.StartAt(ctx, "telegram.poll.menu-rejection", obs.KindCheck, at)
	span.Set("http.status_code", fmt.Sprint(status))
	span.Set("fleet.telegram_menu.scope", scope)
	span.Set("fleet.telegram_menu.reason", reason)
	span.End(nil)
}

// tgScope: a BotCommandScope.
type tgScope struct {
	Type   string `json:"type"`
	ChatID int64  `json:"chat_id,omitempty"`
	UserID int64  `json:"user_id,omitempty"`
}

// telegramMenuDefaults: the menus by chat kind and app language.
func telegramMenuDefaults(ctx context.Context, a *App) error {
	var failures []error
	langs := make([]string, 0, len(telegramWords))
	for lang := range telegramWords {
		langs = append(langs, lang)
	}
	sort.Strings(langs)
	for _, kind := range []string{"private", "group"} {
		scope := tgScope{Type: "all_private_chats"}
		if kind == "group" {
			scope.Type = "all_group_chats"
		}
		for _, lang := range append([]string{""}, langs...) {
			if _, err := telegramSetMenu(ctx, a, kind, or(lang, "en"), scope, lang); err != nil {
				failures = append(failures, err)
				var deferred *providerPollDeferred
				if !errors.As(err, &deferred) {
					return errors.Join(failures...)
				}
			}
		}
	}
	return errors.Join(failures...)
}
