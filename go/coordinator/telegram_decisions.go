package main

import (
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type telegramDecisionData struct {
	RecommendationBot   string                           `json:"recommendationBot"`
	InboxRecommendation *contract.QuestionRecommendation `json:"inboxRecommendation"`
	DesignOffer         *designSeal                      `json:"designOffer"`
	ProductChoice       *contract.ProductChoice          `json:"productChoice"`
	Approval            *approvalScope                   `json:"approval"`
	DeliveryAuthority   json.RawMessage                  `json:"deliveryAuthority"`
	Access              json.RawMessage                  `json:"access"`
	BudgetAsk           json.RawMessage                  `json:"budgetAsk"`
	Escalation          string                           `json:"escalation"`
	ArtifactIDs         []string                         `json:"artifactIds"`
	Delivery            *deliveryMergedPR                `json:"delivery"`
}

func telegramDecisionKind(row db.TelegramPrivateDecisionsRow, data telegramDecisionData) string {
	switch {
	case data.Approval != nil || data.DeliveryAuthority != nil:
		return "authority"
	case telegramOnlyAct(row.Kind, data):
		return "act"
	case row.Kind == "acceptance":
		return "acceptance"
	default:
		return "choice"
	}
}

func telegramOnlyAct(kind string, data telegramDecisionData) bool {
	return kind == "secret" || data.Approval == nil && (data.Access != nil || data.BudgetAsk != nil || data.Escalation == "only-you")
}

func telegramDecisionPerson(q *Request, row db.TelegramPrivateDecisionsRow, data telegramDecisionData) *Person {
	p := q.peopleSnapshot().person(firstString(row.Holder, ownerEmail(q)))
	if row.Holder == "" && data.Approval != nil {
		people := approvers(q, row.Project, data.Approval.Action)
		if len(people) > 0 {
			p = people[0]
		}
	}
	if p == nil || p.machine() || !mayAccessProjectID(p, row.Project) {
		return nil
	}
	if data.Approval != nil && !slices.ContainsFunc(approvers(q, row.Project, data.Approval.Action), func(a *Person) bool {
		return a.Email == p.Email
	}) {
		return nil
	}
	return p
}

func telegramCheckLinkedPerson(q *Request, email string, chat int64) error {
	if q.person == nil || q.person.Email != email || q.person.machine() {
		return fail(403, "The linked Fleet person is unavailable")
	}
	tp, err := q.db().TelegramPersonGet(q.ctx(), email)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && tp.TelegramUserID != chat {
		return fail(403, "This Telegram chat is no longer linked to the Fleet person")
	}
	return err
}

func telegramDecisionEnabled(n *contract.TelegramNotify, kind, project string, now time.Time) bool {
	return deref(*telegramModeField(n, kind)) == "instant" && !telegramQuiet(n.QuietHours, now) &&
		(len(n.Projects) == 0 || slices.Contains(n.Projects, firstString(project, "-")))
}

func telegramPrivateDecisions(q *Request, now time.Time) error {
	rows, err := q.db().TelegramPrivateDecisions(q.ctx(), db.TelegramPrivateDecisionsParams{})
	if err != nil {
		return err
	}
	settings := map[string]*contract.TelegramNotify{}
	type decisionCard struct {
		row        db.TelegramPrivateDecisionsRow
		data       telegramDecisionData
		kind, lang string
		waiting    []string
	}
	batches := map[int64][]decisionCard{}
	var chats []int64
	for _, row := range rows {
		if row.Pushed != "" && (row.Pushed != "sent" || row.SentAt == nil) {
			continue
		}
		var data telegramDecisionData
		if err := json.Unmarshal(row.Data, &data); err != nil {
			return err
		}
		p := telegramDecisionPerson(q, row, data)
		if p == nil {
			continue
		}
		tp, err := q.db().TelegramPersonGet(q.ctx(), p.Email)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && tp.TelegramUserID == 0 {
			continue
		}
		if err != nil {
			return err
		}
		chat := tp.TelegramUserID
		room, err := q.db().TelegramRoomGet(q.ctx(), telegramRoomID(chat, 0))
		if errors.Is(err, pgx.ErrNoRows) || err == nil && room.Kind != "private" {
			continue
		}
		if err != nil {
			return err
		}
		n := settings[p.Email]
		if n == nil {
			ps, err := personSettings(q, p.Email)
			if err != nil {
				return err
			}
			n = ps.TelegramNotify
			settings[p.Email] = n
		}
		kind := telegramDecisionKind(row, data)
		if !telegramDecisionEnabled(n, kind, row.Project, now) {
			continue
		}
		waiting, err := telegramDecisionWaiting(row, p)
		if err != nil {
			return err
		}
		id := "qp:" + row.ID
		if row.Pushed == "sent" {
			seconds := *n.ReminderSeconds
			if len(waiting) == 0 || seconds == 0 || now.Unix()-row.SentAt.Unix() < seconds {
				continue
			}
			original, err := q.db().TelegramOutboxGet(q.ctx(), id)
			if err != nil {
				return err
			}
			if original.ChatID != chat || original.TelegramMessageID == nil {
				continue
			}
			id = "qr:" + row.ID
			if err := telegramOutbox(q, db.TelegramOutboxAddParams{ID: id, ChatID: chat, Kind: "text",
				ReplyTo: original.TelegramMessageID, Text: say(tp.Language, "decisionReminder", strings.Join(waiting, ", "))}); err != nil {
				return err
			}
			continue
		}
		if kind != "act" && data.RecommendationBot == "" && data.DeliveryAuthority == nil && decisionRecommendation(data) == nil {
			deferred, err := askDecisionRecommendation(q, row)
			if err != nil {
				return err
			}
			if deferred {
				continue
			}
		}
		if len(batches[chat]) == 0 {
			chats = append(chats, chat)
		}
		batches[chat] = append(batches[chat], decisionCard{row, data, kind, tp.Language, waiting})
	}
	for _, chat := range chats {
		batch := batches[chat]
		slices.SortStableFunc(batch, func(a, b decisionCard) int { return len(b.waiting) - len(a.waiting) })
		if len(batch) > 1 {
			first := batch[0]
			if err := telegramOutbox(q, db.TelegramOutboxAddParams{ID: "qb:" + first.row.ID, ChatID: chat, Kind: "text",
				Text: say(first.lang, "decisionBatch", strconv.Itoa(len(batch)))}); err != nil {
				return err
			}
		}
		for _, card := range batch {
			if err := telegramPrivateDecisionCard(q, card.row, card.data, card.kind, chat, card.lang, card.waiting); err != nil {
				return err
			}
		}
	}
	return nil
}

func telegramPrivateDecisionCard(q *Request, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, kind string, chat int64, lang string, waiting []string) error {
	id := "qp:" + row.ID
	text := telegramFirstLine(row.Text)
	rows := [][]map[string]string{}
	link := telegramDecisionLink(row, data)
	choices, labels := telegramDecisionChoices(row.Options, data, lang)
	switch kind {
	case "act":
		text = say(lang, "decisionAct", "")
	case "authority":
		body, err := telegramQuestionBody(q, row.ID, row.Text, lang)
		if err != nil {
			return err
		}
		text = body
	case "acceptance":
		offered, err := q.db().TaskAcceptanceContext(q.ctx(), []string{row.ID})
		if err != nil {
			return err
		}
		if len(offered) > 0 {
			var delivery deliveryMergedPR
			if data.Delivery != nil {
				delivery = *data.Delivery
			}
			context := acceptanceContext(offered[0], delivery, contract.PublishingHostRecord{})
			text = firstString(deref(context.Summary), text)
		}
		evidence := link
		if browserOrigin != "" && len(data.ArtifactIDs) > 0 {
			evidence = telegramFleetLink("/results/", data.ArtifactIDs[0])
		} else if data.Delivery != nil && data.Delivery.URL != "" {
			evidence = data.Delivery.URL
		}
		if evidence != "" {
			rows = append(rows, []map[string]string{{"text": say(lang, "decisionEvidence", ""), "url": evidence}})
		}
	case "choice":
		if data.DesignOffer != nil {
			text = say(lang, "decisionDesign", "")
		}
		if data.DesignOffer != nil || data.ProductChoice != nil {
			text += "\n" + say(lang, "decisionReply", "")
		} else {
			text = row.Text + "\n" + say(lang, "replyToAnswer", "")
		}
	}
	if rec := decisionRecommendation(data); rec != nil {
		text += "\n" + say(lang, "decisionRecommended", rec.Option+" · "+telegramFirstLine(rec.Reason))
	}
	if kind != "act" {
		for i := range choices {
			rows = append(rows, []map[string]string{{
				"text": labels[i], "callback_data": "qp:" + row.ID + ":" + strconv.Itoa(i),
			}})
		}
	}
	if len(waiting) > 0 && kind == "choice" {
		text += "\n" + say(lang, "decisionWaiting", strings.Join(waiting, ", "))
	}
	if link != "" {
		rows = append(rows, []map[string]string{{"text": say(lang, "open", ""), "url": link}})
	}
	return telegramOutbox(q, db.TelegramOutboxAddParams{ID: id, ChatID: chat, Kind: "text", Text: text, SessionID: row.SessionID,
		Payload: jsonBytes(tgMarkup{InlineKeyboard: rows})})
}

func telegramDecisionChoices(raw []byte, data telegramDecisionData, lang string) (choices, labels []string) {
	choices = tgChoices(raw)
	for _, choice := range choices {
		label := choice
		switch choice {
		case "accepted", "rejected", designRework:
			label = say(lang, "decision"+choice, "")
		case approvalYes, approvalNo:
			label = say(lang, "btn"+strings.ReplaceAll(choice, " ", ""), "")
		default:
			if data.DesignOffer != nil {
				for _, option := range data.DesignOffer.Request.Options {
					if option.Key == choice {
						label = choice + " · " + option.Label
					}
				}
			}
		}
		labels = append(labels, label)
	}
	return choices, labels
}

func telegramFirstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return line
}

func telegramFleetLink(path, id string) string {
	if browserOrigin == "" {
		return ""
	}
	return strings.TrimRight(browserOrigin, "/") + path + url.PathEscape(id)
}

func telegramDecisionLink(row db.TelegramPrivateDecisionsRow, data telegramDecisionData) string {
	switch {
	case data.BudgetAsk != nil:
		return telegramFleetLink("/system/spend", "")
	case row.Kind == "secret" || data.Access != nil && data.Approval == nil:
		return telegramFleetLink("/system/access", "")
	case row.TaskID != nil:
		return telegramFleetLink("/tasks/", *row.TaskID)
	case row.SessionID != nil:
		return conversationLink(*row.SessionID)
	default:
		return telegramFleetLink("/live", "")
	}
}

func telegramPrivateDecision(q *Request, id string, includeClosed bool) (db.TelegramPrivateDecisionsRow, telegramDecisionData, *Person, error) {
	var data telegramDecisionData
	rows, err := q.db().TelegramPrivateDecisions(q.ctx(), db.TelegramPrivateDecisionsParams{QuestionID: &id, IncludeClosed: includeClosed})
	if err != nil {
		return db.TelegramPrivateDecisionsRow{}, data, nil, err
	}
	if len(rows) == 0 {
		return db.TelegramPrivateDecisionsRow{}, data, nil, nil
	}
	row := rows[0]
	if err := json.Unmarshal(row.Data, &data); err != nil {
		return row, data, nil, err
	}
	return row, data, telegramDecisionPerson(q, row, data), nil
}

func telegramPrivateCardID(id string) bool {
	return strings.HasPrefix(id, "qp:") || strings.HasPrefix(id, "qr:")
}

func telegramPrivateDecisionEnd(q *Request, x db.TelegramQuestionsEndedRow) (string, error) {
	lang := ""
	tp, err := q.db().TelegramPersonByUser(q.ctx(), x.ChatID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if err == nil {
		lang = tp.Language
	}
	if x.State == "withdrawn" {
		return "— " + say(lang, "withdrawn", ""), nil
	}
	row, _, holder, err := telegramPrivateDecision(q, x.ID, true)
	if err != nil {
		return "", err
	}
	if holder == nil || holder.Email != tp.Email {
		return say(lang, "decisionClosed", ""), nil
	}
	person, err := resolveAccessTx(q.ctx(), q.tx, holder.Email)
	if err != nil {
		return "", err
	}
	if !mayAccessProjectID(person, row.Project) {
		return say(lang, "decisionClosed", ""), nil
	}
	answer := x.Answer
	if answer == approvalYes || answer == approvalNo {
		answer = say(lang, "btn"+strings.ReplaceAll(answer, " ", ""), "")
	} else if answer == designRework {
		answer = say(lang, "decision"+designRework, "")
	}
	return "✓ " + clip(answer, 300), nil
}

func telegramDecisionWaiting(row db.TelegramPrivateDecisionsRow, person *Person) ([]string, error) {
	var tasks []struct{ Code, Project string }
	if err := json.Unmarshal(row.Waiting, &tasks); err != nil {
		return nil, err
	}
	var codes []string
	for _, task := range tasks {
		if mayAccessProjectID(person, task.Project) {
			codes = append(codes, task.Code)
		}
	}
	return codes, nil
}

func telegramPrivateSendAllowed(q *Request, o db.TelegramOutbox, id string, now time.Time) (bool, error) {
	row, data, p, err := telegramPrivateDecision(q, id, false)
	if err != nil || p == nil {
		return false, err
	}
	p, err = resolveAccessTx(q.ctx(), q.tx, p.Email)
	if err != nil || p == nil || !mayAccessProjectID(p, row.Project) || p.machine() {
		return false, err
	}
	tp, err := q.db().TelegramPersonGet(q.ctx(), p.Email)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && tp.TelegramUserID != o.ChatID {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	settings, err := personSettings(q, p.Email)
	if err != nil {
		return false, err
	}
	n := settings.TelegramNotify
	if strings.HasPrefix(o.ID, "qr:") {
		waiting, err := telegramDecisionWaiting(row, p)
		if err != nil {
			return false, err
		}
		seconds := *n.ReminderSeconds
		if len(waiting) == 0 || seconds == 0 || row.SentAt == nil || now.Unix()-row.SentAt.Unix() < seconds {
			return false, nil
		}
	}
	return telegramDecisionEnabled(n, telegramDecisionKind(row, data), row.Project, now), nil
}

func init() {
	keys := []string{"Batch", "Reminder", "Closed", "Act", "Design", "Recommended", "Reply", "Waiting", "Evidence", "accepted", "rejected", designRework}
	for lang, words := range map[string][]string{
		"en": {"Decisions waiting in Fleet: %s", "Still waiting for your decision · %s", "Decision closed in Fleet.", "Open Fleet to complete this action.", "Which design should Fleet implement?", "Recommended: %s", "Reply to request rework with a note.", "Waiting: %s", "Evidence", "Accept", "Reject", "Rework"},
		"ru": {"Решения, которые ждут в Fleet: %s", "Ваше решение всё ещё ждут · %s", "Решение закрыто во Fleet.", "Выполните действие во Fleet.", "Какой вариант дизайна реализовать?", "Рекомендация: %s", "Ответьте на сообщение, чтобы отправить замечания.", "Ожидают: %s", "Результат", "Принять", "Отклонить", "На доработку"},
	} {
		for i, key := range keys {
			telegramWords[lang]["decision"+key] = words[i]
		}
	}
}
