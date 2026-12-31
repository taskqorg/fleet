package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func telegramCheckDecisionDelivery(q *Request, now time.Time) error {
	// The rows below are open questions: one answered or withdrawn since needs no card, so its problem is over.
	ended, err := q.db().TelegramCardProblemsEnded(q.ctx())
	if err != nil {
		return err
	}
	if err := problemsClose(q, ended); err != nil {
		return err
	}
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
		if data.TaskFailureTriage != nil || data.SuppressTelegram || !telegramPrivateRoute(row, data) {
			continue
		}
		person := telegramDecisionPerson(q, row, data)
		if person == nil {
			continue
		}
		tp, err := q.db().TelegramPersonGet(q.ctx(), person.Email)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && tp.TelegramUserID == 0 {
			if data.StallEscalation && row.DeliveryOverdue {
				if err := telegramStallDeliveryProblem(q, row, "the owner has no linked Telegram account"); err != nil {
					return err
				}
			}
			continue
		}
		if err != nil {
			return err
		}
		room, err := q.db().TelegramRoomGet(q.ctx(), telegramRoomID(tp.TelegramUserID, 0))
		if errors.Is(err, pgx.ErrNoRows) || err == nil && room.Kind != "private" {
			if data.StallEscalation && row.DeliveryOverdue {
				if err := telegramStallDeliveryProblem(q, row, "the owner has no verified private chat"); err != nil {
					return err
				}
			}
			continue
		}
		if err != nil {
			return err
		}
		kind := telegramDecisionKind(row, data)
		if kind != "act" {
			if err := data.readAnswerEligibility(q, row.ID, person); err != nil {
				return err
			}
		}
		settings, err := personSettings(q, person.Email)
		if err != nil {
			return err
		}
		if !telegramDecisionEnabled(settings.TelegramNotify, kind, row.Project, now) {
			if data.StallEscalation && row.DeliveryOverdue && (row.Pushed != "sent" || row.SentAt == nil) {
				if err := telegramStallDeliveryProblem(q, row, "instant notifications are unavailable under the owner's current settings"); err != nil {
					return err
				}
			}
			continue
		}
		if err := telegramRecoverDecisionDelivery(q, row, data, kind, tp, person); err != nil {
			return err
		}
	}
	return nil
}

func telegramWatchStallsUnavailable(q *Request, now time.Time) error {
	rows, err := q.db().TelegramPrivateDecisions(q.ctx(), db.TelegramPrivateDecisionsParams{
		StallsOnly: true, DeliveryCheck: true, CheckBefore: tsOf(new(now.Add(-5 * time.Minute))),
	})
	if err != nil {
		return err
	}
	for _, row := range rows {
		var data telegramDecisionData
		if json.Unmarshal(row.Data, &data) == nil && data.SuppressTelegram {
			continue
		}
		if row.DeliveryOverdue && (row.Pushed != "sent" || row.SentAt == nil) {
			if err := telegramStallDeliveryProblem(q, row, "the Telegram connection is unavailable"); err != nil {
				return err
			}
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
	var blocked []int
	for i, answer := range choices {
		if data.blocksAnswer(kind, answer) {
			blocked = append(blocked, i)
		}
	}
	deliveryKind := kind
	if !data.answerButtons() || len(choices) > 0 && len(blocked) == len(choices) {
		deliveryKind = "act"
	}
	var collapsed, pending, unknown, failed bool
	for _, card := range cards {
		switch card.State {
		case "sent":
			if card.TelegramMessageID == nil {
				unknown = true
				continue
			}
			if telegramActionableCard(card, row.ID, deliveryKind, tp.Language, len(choices), blocked...) ||
				len(numbered.options) > 0 && len(blocked) == 0 && data.answerButtons() && telegramActionableCard(card, row.ID, kind, tp.Language, 0) {
				if row.DeliveryReported {
					return problemClose(q, "telegram-card:"+deref(row.Code))
				}
				return nil
			}
			// An acknowledged original can be refreshed in place as eligibility changes in either direction.
			if telegramPrivateCardID(card.ID) && strings.HasPrefix(card.Text, deref(row.Code)+" · ") {
				waiting, err := telegramDecisionWaiting(row, person)
				if err != nil {
					return err
				}
				body, keys, err := telegramDecisionContent(q, row, data, kind, tp.Language, waiting, true)
				if err != nil {
					return err
				}
				payload := jsonBytes(keys)
				id := "qcopy:" + row.ID + ":eligibility:" + frameHash([]string{card.VisibleID, string(payload)})
				repair, err := telegramWatchOutboxRead(q, q.db().TelegramOutboxGet, id)
				switch {
				case errors.Is(err, pgx.ErrNoRows):
					return telegramOutbox(q, db.TelegramOutboxAddParams{ID: id, ChatID: tp.TelegramUserID,
						Kind: "edit", EditMessageID: card.TelegramMessageID, Text: body, Payload: payload})
				case err != nil:
					return err
				case repair.State == "pending":
					pending = true
				case repair.State == "unknown":
					unknown = true
				case repair.State == "failed":
					failed = true
					continue
				}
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
		if data.StallEscalation {
			if err := telegramStallDeliveryProblem(q, row, reason); err != nil {
				return err
			}
		} else {
			if err := problemRaise(q, "telegram-delivery", Problem{
				Cause: "telegram-card:" + code, ProjectID: row.Project, Text: code + " Telegram delivery: " + reason,
			}); err != nil {
				return err
			}
			afterCommit(q, q.app.wakeBots)
		}
	}
	// Let an in-flight send or legacy repair finish. A send with an unknown outcome may already exist.
	if unknown {
		return nil
	}
	if row.ResendQueued {
		if data.StallEscalation && failed && !pending {
			return telegramRetryStallCard(q, "qp:"+row.ID+":resend", tp.TelegramUserID)
		}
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

func telegramStallDeliveryProblem(q *Request, row db.TelegramPrivateDecisionsRow, reason string) error {
	code := deref(row.Code)
	cause := "telegram-card:" + code
	open, err := q.db().ProblemIsOpen(q.ctx(), cause)
	if err != nil || open {
		return err
	}
	bot, err := newProblemOwner(q, "")
	if err != nil {
		return err
	}
	if err := problemRaise(q, "telegram-delivery", Problem{
		Cause: cause, Text: code + " Telegram delivery: " + reason + ". The escalation is in Needs you.",
		Owner: deref(bot), Unowned: bot == nil,
	}); err != nil {
		return err
	}
	if q.app != nil {
		afterCommit(q, q.app.wakeBots)
	}
	return nil
}

func telegramActionableCard(card db.TelegramCardDeliveriesRow, id, kind, lang string, choices int, blocked ...int) bool {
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
				n, _, err := telegramQuestionOption(suffix)
				if err != nil || n < 0 || n >= choices || slices.Contains(blocked, n) {
					return false
				}
				answers[n] = true
			}
		}
	}
	replyPrompt := strings.Contains(card.Text, say("en", "replyToAnswer", "")) ||
		strings.Contains(card.Text, say("ru", "replyToAnswer", ""))
	switch {
	case kind == "act":
		return link && len(answers) == 0 && !replyPrompt
	case choices == 0:
		return link && replyPrompt
	default:
		return len(answers) == choices-len(blocked)
	}
}
