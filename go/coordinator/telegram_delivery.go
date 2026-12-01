package main

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func telegramCheckDecisionDelivery(q *Request, now time.Time) error {
	rows, err := q.db().TelegramPrivateDecisions(q.ctx(), db.TelegramPrivateDecisionsParams{
		DeliveryCheck: true, CheckBefore: tsOf(new(now.Add(-5 * time.Minute))),
	})
	if err != nil {
		return err
	}
	for _, row := range rows {
		var data telegramDecisionData
		if err := json.Unmarshal(row.Data, &data); err != nil {
			return err
		}
		person := telegramDecisionPerson(q, row, data)
		if person == nil {
			continue
		}
		tp, err := q.db().TelegramPersonGet(q.ctx(), person.Email)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && tp.TelegramUserID == 0 {
			continue
		}
		if err != nil {
			return err
		}
		room, err := q.db().TelegramRoomGet(q.ctx(), telegramRoomID(tp.TelegramUserID, 0))
		if errors.Is(err, pgx.ErrNoRows) || err == nil && room.Kind != "private" {
			continue
		}
		if err != nil {
			return err
		}
		kind := telegramDecisionKind(row, data)
		settings, err := personSettings(q, person.Email)
		if err != nil {
			return err
		}
		if !telegramDecisionEnabled(settings.TelegramNotify, kind, row.Project, now) {
			continue
		}
		if err := telegramRecoverDecisionDelivery(q, row, data, kind, tp, person); err != nil {
			return err
		}
	}
	return nil
}

func telegramRecoverDecisionDelivery(q *Request, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, kind string, tp db.TelegramPerson, person *Person) error {
	cards, err := telegramWatchOutboxRead(q, q.db().TelegramCardDeliveries, db.TelegramCardDeliveriesParams{QuestionID: row.ID, ChatID: tp.TelegramUserID})
	if err != nil {
		return err
	}
	choices, _, numbered := telegramDecisionChoices(row, data, tp.Language, kind)
	var collapsed, pending, unknown, failed bool
	for _, card := range cards {
		switch card.State {
		case "sent":
			if card.TelegramMessageID == nil {
				unknown = true
				continue
			}
			if telegramActionableCard(card, row.ID, kind, tp.Language, len(choices)) ||
				len(numbered.options) > 0 && telegramActionableCard(card, row.ID, kind, tp.Language, 0) {
				return nil
			}
			collapsed = true
		case "pending":
			pending = true
		case "unknown":
			unknown = true
		case "failed":
			failed = true
		}
	}
	if !row.DeliveryOverdue {
		return nil
	}
	if !row.DeliveryReported {
		reason := "not enqueued"
		switch {
		case pending:
			reason = "send failed to acknowledge (pending)"
		case unknown:
			reason = "send failed to acknowledge (outcome unknown)"
		case collapsed:
			reason = "card collapsed"
		case failed:
			reason = "send failed"
		}
		code := deref(row.Code)
		if err := problemRaise(q, "telegram-delivery", Problem{
			Cause: "telegram-card:" + code, ProjectID: row.Project, Text: code + " Telegram delivery: " + reason,
		}); err != nil {
			return err
		}
		afterCommit(q, q.app.wakeBots)
	}
	// Let an in-flight send or legacy repair finish. A send with an unknown outcome may already exist.
	if unknown || row.ResendQueued {
		return nil
	}
	if collapsed && !pending {
		repair, err := telegramWatchOutboxRead(q, q.db().TelegramOutboxGet, "qrepair:"+row.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		pending = repair.State == "pending" && repair.ChatID == tp.TelegramUserID
	}
	if pending {
		if !row.DeliveryReported {
			return telegramWakePendingOutbox(q)
		}
		return nil
	}
	waiting, err := telegramDecisionWaiting(row, person)
	if err != nil {
		return err
	}
	return telegramPrivateDecisionCard(q, "qp:"+row.ID+":resend", row, data, kind, tp.TelegramUserID, tp.Language, waiting)
}

func telegramActionableCard(card db.TelegramCardDeliveriesRow, id, kind, lang string, choices int) bool {
	if strings.TrimSpace(card.Text) == "" || strings.HasPrefix(card.VisibleID, "qclear:") ||
		strings.HasPrefix(card.VisibleID, "qend:") || strings.HasPrefix(card.VisibleID, "qlog:") ||
		card.Text == say(lang, "decisionArchive", "") {
		return false
	}
	var keys tgMarkup
	if json.Unmarshal(card.Payload, &keys) != nil {
		return false
	}
	prefix := "q:" + id + ":"
	if telegramPrivateCardID(card.ID) {
		prefix = "qp:" + id + ":"
	}
	answers := make(map[int]bool)
	link := false
	for _, row := range keys.InlineKeyboard {
		for _, button := range row {
			if strings.TrimSpace(button["text"]) == "" {
				continue
			}
			link = link || button["url"] != ""
			if suffix, ok := strings.CutPrefix(button["callback_data"], prefix); ok {
				if n, err := strconv.Atoi(suffix); err == nil && n >= 0 && n < choices {
					answers[n] = true
				}
			}
		}
	}
	switch {
	case kind == "act":
		return link
	case choices == 0:
		return link && strings.Contains(card.Text, say(lang, "replyToAnswer", ""))
	default:
		return len(answers) == choices
	}
}
