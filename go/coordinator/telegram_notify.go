package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const telegramReminderSeconds = 2 * 60 * 60

var telegramNotifyKinds = []string{"acceptance", "choice", "act", "authority"}

func defaultTelegramNotify() contract.TelegramNotify {
	return contract.TelegramNotify{
		Acceptance: new("instant"), Choice: new("instant"), Act: new("instant"), Authority: new("instant"),
		ReminderSeconds: new(int64(telegramReminderSeconds)),
	}
}

func telegramModeField(n *contract.TelegramNotify, kind string) **string {
	switch kind {
	case "acceptance":
		return &n.Acceptance
	case "choice":
		return &n.Choice
	case "act":
		return &n.Act
	case "authority":
		return &n.Authority
	}
	return nil
}

func applyTelegramNotify(dst, patch *contract.TelegramNotify) {
	for _, kind := range telegramNotifyKinds {
		if mode := *telegramModeField(patch, kind); mode != nil {
			*telegramModeField(dst, kind) = mode
		}
	}
	if patch.Projects != nil {
		dst.Projects = unique(patch.Projects)
	}
	if patch.QuietHours != nil {
		dst.QuietHours = patch.QuietHours
		if patch.QuietHours.Start == "" {
			dst.QuietHours = nil
		}
	}
	if patch.ReminderSeconds != nil {
		dst.ReminderSeconds = patch.ReminderSeconds
	}
}

func checkTelegramNotify(q *Request, prev, patch *contract.TelegramNotify) error {
	for _, kind := range telegramNotifyKinds {
		mode := *telegramModeField(patch, kind)
		if mode != nil && *mode != "instant" && *mode != "off" {
			return fail(400, fmt.Sprintf("Telegram %s mode must be instant or off", kind))
		}
	}
	if patch.ReminderSeconds != nil && *patch.ReminderSeconds < 0 {
		return fail(400, "Telegram reminder seconds must be zero or positive")
	}
	if h := patch.QuietHours; h != nil && (h.Start != "" || h.End != "" || h.Timezone != "") {
		start, end := telegramClock(h.Start), telegramClock(h.End)
		_, err := time.LoadLocation(h.Timezone)
		if h.Timezone == "" || h.Timezone == "Local" || err != nil || start < 0 || end < 0 || start == end {
			return fail(400, "Telegram quiet hours need distinct HH:MM times and an IANA time zone")
		}
	}
	for _, project := range patch.Projects {
		if project != "-" && !slices.Contains(prev.Projects, project) &&
			(projectSettingsOf(q, project) == nil || q.person != nil && !mayAccessProjectID(q.person, project)) {
			return fail(400, "Unknown or unavailable project "+project)
		}
	}
	return nil
}

func telegramClock(s string) int {
	t, err := time.Parse("15:04", s)
	if err != nil || len(s) != 5 {
		return -1
	}
	return t.Hour()*60 + t.Minute()
}

func telegramQuiet(h *contract.TelegramQuietHours, now time.Time) bool {
	if h == nil {
		return false
	}
	loc, err := time.LoadLocation(h.Timezone)
	if err != nil {
		return false
	}
	local := now.In(loc)
	minute := local.Hour()*60 + local.Minute()
	start, end := telegramClock(h.Start), telegramClock(h.End)
	if start < end {
		return minute >= start && minute < end
	}
	return minute >= start || minute < end
}

func telegramNotifyCommand(x *tgCommandCall) error {
	if len(x.args) == 0 {
		settings, err := personSettings(x.q, x.tp.Email)
		if err != nil {
			return err
		}
		return telegramNotifyMessage(x.q, x.row.ID, x.room.ChatID, &x.m.MessageID, nil, x.lang, settings.TelegramNotify)
	}
	patch, ok := telegramNotifyPatch(x.args)
	if !ok {
		return x.reply(say(x.lang, "notifyUsage", ""))
	}
	return telegramSetNotify(x.q, x.c, x.p, x.room.ChatID, patch)
}

func telegramNotifyPatch(args []string) (contract.TelegramNotify, bool) {
	var patch contract.TelegramNotify
	switch args[0] {
	case "quiet":
		switch {
		case len(args) == 2 && args[1] == "off":
			patch.QuietHours = &contract.TelegramQuietHours{}
		case len(args) == 4:
			patch.QuietHours = &contract.TelegramQuietHours{Start: args[1], End: args[2], Timezone: args[3]}
		default:
			return patch, false
		}
	case "projects":
		if len(args) == 1 {
			return patch, false
		}
		patch.Projects = args[1:]
		if len(args) == 2 && args[1] == "all" {
			patch.Projects = []string{}
		}
	case "reminder":
		if len(args) != 2 {
			return patch, false
		}
		seconds, err := strconv.ParseInt(args[1], 10, 64)
		if err != nil {
			return patch, false
		}
		patch.ReminderSeconds = &seconds
	default:
		field := telegramModeField(&patch, args[0])
		if field == nil || len(args) != 2 {
			return patch, false
		}
		*field = &args[1]
	}
	return patch, true
}

type tgNotifySaved struct {
	settings *contract.TelegramNotify
	err      error
}

func telegramSetNotify(q *Request, c *kitClaim, p *Person, chat int64, patch contract.TelegramNotify) error {
	a := q.app
	c.Call = func(ctx context.Context) any {
		var out tgNotifySaved
		out.err = a.store.Write(ctx, scopedRequest(ctx, a, p), nil, func(pq *Request) error {
			if err := refreshRequestAccess(pq); err != nil {
				return err
			}
			if err := telegramCheckLinkedPerson(pq, p.Email, chat); err != nil {
				return err
			}
			settings, err := personSettingsSet(pq, &contract.PersonSettingsSetRequest{TelegramNotify: &patch})
			out.settings = settings.TelegramNotify
			return err
		})
		return out
	}
	return nil
}

func telegramNotifyMessage(q *Request, id string, chat int64, replyTo, edit *int64, lang string, n *contract.TelegramNotify) error {
	body := say(lang, "notifyTitle", "")
	if h := n.QuietHours; h != nil {
		body += "\n" + say(lang, "notifyQuiet", h.Start+"–"+h.End+" "+h.Timezone)
	} else {
		body += "\n" + say(lang, "notifyQuiet", say(lang, "notifyoff", ""))
	}
	projects := strings.Join(n.Projects, ", ")
	if projects == "" {
		projects = say(lang, "notifyAll", "")
	}
	body += "\n" + say(lang, "notifyProjects", projects)
	body += "\n" + say(lang, "notifyReminder", strconv.FormatInt(*n.ReminderSeconds, 10))
	body += "\n\n" + say(lang, "notifyUsage", "")
	rows := [][]map[string]string{}
	for _, kind := range telegramNotifyKinds {
		mode := deref(*telegramModeField(n, kind))
		target := "off"
		if mode == "off" {
			target = "instant"
		}
		rows = append(rows, []map[string]string{{
			"text":          say(lang, "notify"+kind, "") + " · " + say(lang, "notify"+mode, ""),
			"callback_data": "notify:" + kind + ":" + target,
		}})
	}
	o := db.TelegramOutboxAddParams{ID: "notify:" + id, ChatID: chat, Kind: "text", ReplyTo: replyTo, Text: body,
		Payload: jsonBytes(tgMarkup{InlineKeyboard: rows})}
	if edit != nil {
		o.Kind, o.EditMessageID = "edit", edit
	}
	return telegramOutbox(q, o)
}

func telegramNotifyResult(q *Request, row *db.TelegramUpdate, message *tgMessage, lang string, edit bool, res tgNotifySaved) error {
	chat := db.TelegramRoom{ChatID: message.Chat.ID}
	if res.err != nil {
		if err := telegramNotice(q, chat, message.MessageID, "notify-error:"+row.ID, lang, "notDelivered", plainError(res.err)); err != nil {
			return err
		}
		return telegramDone(q, row.ID, "failed", "")
	}
	replyTo, editMessage := &message.MessageID, (*int64)(nil)
	if edit {
		replyTo, editMessage = nil, replyTo
	}
	if err := telegramNotifyMessage(q, row.ID, message.Chat.ID, replyTo, editMessage, lang, res.settings); err != nil {
		return err
	}
	return telegramDone(q, row.ID, "command", "")
}

func telegramNotifyTap(q *Request, c *kitClaim, row *db.TelegramUpdate, cb *tgCallback, args []string) error {
	m := cb.Message
	if m == nil || m.Chat.Type != "private" || m.Chat.ID != cb.From.ID {
		return telegramDone(q, row.ID, "tap-ignored", "")
	}
	tp, err := q.db().TelegramPersonByUser(q.ctx(), cb.From.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return telegramDone(q, row.ID, "tap-ignored", "")
	}
	if err != nil {
		return err
	}
	p := q.peopleSnapshot().person(tp.Email)
	if p == nil || p.machine() {
		return telegramDone(q, row.ID, "tap-ignored", "")
	}
	if res, ok := c.Result.(tgNotifySaved); ok {
		return telegramNotifyResult(q, row, m, tp.Language, true, res)
	}
	patch, ok := telegramNotifyPatch(args)
	if !ok {
		return telegramDone(q, row.ID, "tap-ignored", "")
	}
	return telegramSetNotify(q, c, p, m.Chat.ID, patch)
}

func init() {
	for lang, words := range map[string][]string{
		"en": {"Decision notifications", "Quiet hours: %s", "Projects: %s", "Reminder in seconds: %s", "All", "Off", "Instant", "Acceptance", "Choice", "Owner-only acts", "Authority"},
		"ru": {"Уведомления о решениях", "Тихие часы: %s", "Проекты: %s", "Напоминание в секундах: %s", "Все", "Выкл.", "Сразу", "Приёмка", "Выбор", "Действия владельца", "Разрешения"},
	} {
		for i, key := range []string{"Title", "Quiet", "Projects", "Reminder", "All", "off", "instant", "acceptance", "choice", "act", "authority"} {
			telegramWords[lang]["notify"+key] = words[i]
		}
		telegramWords[lang]["notifyUsage"] = "`/notify quiet HH:MM HH:MM Area/City` · `/notify quiet off`\n" +
			"`/notify projects project-id …` · `/notify projects all`\n`/notify reminder 7200` · `/notify reminder 0`"
	}
}
