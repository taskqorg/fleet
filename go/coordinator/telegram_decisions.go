package main

import (
	"encoding/json"
	"errors"
	"maps"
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
	InboxRussianRequested bool                                   `json:"inboxRussianRequested"`
	RecommendationBot     string                                 `json:"recommendationBot"`
	InboxPresentation     *contract.TelegramDecisionPresentation `json:"inboxPresentation"`
	InboxRecommendation   *contract.QuestionRecommendation       `json:"inboxRecommendation"`
	DesignOffer           *designSeal                            `json:"designOffer"`
	ProductChoice         *contract.ProductChoice                `json:"productChoice"`
	Approval              *approvalScope                         `json:"approval"`
	DeliveryAuthority     *contract.DeliveryAuthorityDecision    `json:"deliveryAuthority"`
	Access                json.RawMessage                        `json:"access"`
	BudgetAsk             json.RawMessage                        `json:"budgetAsk"`
	Escalation            string                                 `json:"escalation"`
	ArtifactIDs           []string                               `json:"artifactIds"`
	Delivery              *deliveryMergedPR                      `json:"delivery"`
}

func telegramDecisionKind(row db.TelegramPrivateDecisionsRow, data telegramDecisionData) string {
	switch {
	case data.Approval != nil || data.DeliveryAuthority != nil || data.Escalation == "authority":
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
		if kind != "act" && (kind != "choice" || len(tgChoices(row.Options)) > 0) && (tp.Language == "ru" && data.InboxPresentation == nil && !data.InboxRussianRequested ||
			tp.Language != "ru" && data.RecommendationBot == "" && data.DeliveryAuthority == nil && decisionRecommendation(data) == nil) {
			deferred, err := askDecisionRecommendation(q, row, tp.Language, false)
			if err != nil {
				return err
			}
			if deferred && row.Pushed == "" {
				continue
			}
		}
		if row.Pushed == "sent" {
			if err := telegramRefreshPrivateDecision(q, row, data, kind, tp.Language, chat, waiting, n, now); err != nil {
				return err
			}
			continue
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
				Text: say(first.lang, "decisionBatch", ""), Payload: jsonBytes(tgMarkup{InlineKeyboard: [][]map[string]string{}})}); err != nil {
				return err
			}
		}
		for _, card := range batch {
			if err := telegramPrivateDecisionCard(q, "qp:"+card.row.ID, card.row, card.data, card.kind, chat, card.lang, card.waiting); err != nil {
				return err
			}
		}
	}
	return nil
}

func telegramRefreshPrivateDecision(q *Request, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, kind, lang string, chat int64,
	waiting []string, n *contract.TelegramNotify, now time.Time,
) error {
	seconds := *n.ReminderSeconds
	remind := !row.ReminderEdit && !row.LegacyReminder && len(waiting) > 0 && seconds > 0 && now.Unix()-row.SentAt.Unix() >= seconds
	copyDue := !row.CopyQueued && (data.InboxPresentation != nil || data.InboxRecommendation != nil)
	if !remind && !copyDue {
		return nil
	}
	original, err := q.db().TelegramOutboxGet(q.ctx(), row.CardID)
	if err != nil || original.ChatID != chat || original.TelegramMessageID == nil {
		return err
	}
	body, keys, err := telegramDecisionContent(q, row, data, kind, lang, waiting, true)
	if err != nil {
		return err
	}
	if remind || row.ReminderEdit && len(waiting) > 0 {
		body += "\n\n" + say(lang, "decisionReminder", strings.Join(waiting, ", "))
	}
	id := "qcopy:" + row.ID
	if data.InboxPresentation != nil {
		id += ":ru"
	}
	if remind {
		id = "qrem:" + row.ID
	}
	return telegramOutbox(q, db.TelegramOutboxAddParams{ID: id, ChatID: chat, Kind: "edit",
		EditMessageID: original.TelegramMessageID, Text: body, Payload: jsonBytes(keys)})
}

func telegramPrivateDecisionCard(q *Request, id string, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, kind string, chat int64, lang string, waiting []string) error {
	body, keys, err := telegramDecisionContent(q, row, data, kind, lang, waiting, true)
	if err != nil {
		return err
	}
	return telegramOutbox(q, db.TelegramOutboxAddParams{ID: id, ChatID: chat, Kind: "text", Text: body,
		SessionID: row.SessionID, Payload: jsonBytes(keys)})
}

func telegramDecisionContent(q *Request, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, kind, lang string, waiting []string, open bool) (string, tgMarkup, error) {
	task := deref(row.TaskCode)
	if row.TaskID != nil {
		task = taskRef(row.TaskCode, *row.TaskID)
	}
	if card := data.productChoiceCard(lang); kind == "choice" && card != nil {
		lines := []string{card.Decision}
		var rows [][]map[string]string
		if open {
			var body string
			body, rows = telegramStructuredChoice(card, tgChoices(row.Options), lang, "qp:"+row.ID+":")
			lines = []string{body}
			if len(waiting) > 0 {
				lines = append(lines, say(lang, "decisionWaiting", strings.Join(waiting, ", ")))
			}
		}
		if ref := strings.Join(unique([]string{deref(row.Code), task}), " · "); strings.Trim(ref, " ·") != "" {
			lines = append(lines, strings.Trim(ref, " ·"))
		}
		if link := telegramDecisionLink(row, data); link != "" {
			rows = append(rows, []map[string]string{{"text": say(lang, "decisionOpen", ""), "url": link}})
		}
		return strings.Join(lines, "\n"), tgMarkup{InlineKeyboard: rows}, nil
	}
	question, details := telegramDecisionCopy(row.Text)
	rows := [][]map[string]string{}
	link := telegramDecisionLink(row, data)
	var evidence string
	presentation := data.presentation(lang)
	switch kind {
	case "act":
		// Secret and account specifics stay in Fleet.
		question, details = say(lang, "decisionAct", ""), ""
	case "authority":
		if data.Approval != nil {
			body, err := telegramQuestionBody(q, row.ID, row.Text, lang)
			if err != nil {
				return "", tgMarkup{}, err
			}
			question, details = telegramDecisionCopy(body)
		}
	case "acceptance":
		question = say(lang, "decisionAcceptQuestion", "")
		offered, err := q.db().TaskAcceptanceContext(q.ctx(), []string{row.ID})
		if err != nil {
			return "", tgMarkup{}, err
		}
		var summary string
		if len(offered) > 0 {
			o := offered[0]
			// Older reports sometimes start with only the task code. Read the following outcome.
			report := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(o.Report), task))
			report = strings.TrimLeft(report, ".: \t\r\n")
			summary, _ = acceptanceReport(report)
			summary = firstString(summary, acceptanceExcerpt(o.ArtifactSummary))
		}
		if data.Delivery != nil {
			summary = firstString(summary, data.Delivery.Title)
			evidence = data.Delivery.URL
		}
		if browserOrigin != "" && len(data.ArtifactIDs) > 0 {
			evidence = telegramFleetLink("/results/", data.ArtifactIDs[0])
		}
		switch {
		case summary != "":
			label := "decisionOutcome"
			if lang == "ru" && presentation == nil {
				label = "decisionSourceOutcome"
			}
			details = say(lang, label, clip(summary, 420))
		case !strings.HasPrefix(row.Text, "Accept the result of: ") && strings.Trim(row.Text, " .:\t\r\n") != task:
			details = acceptanceExcerpt(row.Text)
		case row.TaskOutcome != "":
			details = say(lang, "decisionExpected", clip(row.TaskOutcome, 420))
		default:
			details = say(lang, "decisionNoOutcome", "")
		}
	case "choice":
		if data.DesignOffer != nil {
			question = say(lang, "decisionDesign", "")
		}
	}

	if presentation != nil {
		if kind == "acceptance" {
			details = say(lang, "decisionOutcome", presentation.Summary)
		} else {
			question = presentation.Summary
			if kind != "authority" {
				details = ""
			}
		}
	}
	lines := []string{clip(question, 400)}
	ref := strings.Join(unique([]string{deref(row.Code), task}), " · ")
	ref = strings.Trim(ref, " ·")
	if ref != "" {
		lines = append(lines, ref)
	}
	if row.TaskTitle != "" && presentation == nil {
		lines = append(lines, clip(row.TaskTitle, 240))
	}
	choices, labels := telegramDecisionChoices(row.Options, data, lang)
	if open && kind == "choice" && len(choices) == 0 {
		lines[0] = row.Text
	} else if details != "" {
		lines = append(lines, clip(details, 600))
	}
	if open {
		order := make([]int, len(choices))
		for i := range choices {
			order[i] = i
		}
		rec := decisionRecommendation(data)
		if rec == nil && data.DeliveryAuthority != nil {
			rec = &contract.QuestionRecommendation{Option: data.DeliveryAuthority.Recommendation}
		}
		if rec != nil {
			if i := slices.Index(choices, rec.Option); i >= 0 {
				copy(order[1:i+1], order[:i])
				order[0] = i
				reason := rec.Reason
				if presentation != nil && presentation.Reason != nil {
					reason = *presentation.Reason
				}
				recommended := labels[i]
				if reason != "" {
					recommended += " · " + clip(telegramFirstLine(reason), 250)
				}
				lines = append(lines, say(lang, "decisionRecommended", recommended))
			}
		} else if kind != "act" && len(choices) > 1 {
			lines = append(lines, say(lang, "decisionNoRecommendation", ""))
		}
		if kind != "act" {
			for _, i := range order {
				rows = append(rows, []map[string]string{{
					"text": labels[i], "callback_data": "qp:" + row.ID + ":" + strconv.Itoa(i),
				}})
				effect := telegramDecisionEffect(choices[i], kind, lang)
				if a := data.DeliveryAuthority; a != nil {
					for _, choice := range a.Choices {
						if choice.Label == choices[i] {
							effect = choice.Consequence
							break
						}
					}
				}
				if presentation != nil {
					effect = firstString(presentation.Options[choices[i]].Effect, effect)
				}
				lines = append(lines, "• "+clip(labels[i], 95)+" — "+effect)
			}
		}
		switch {
		case kind == "act":
			lines = append(lines, say(lang, "decisionWaitAct", ""))
		case kind == "authority":
			lines = append(lines, say(lang, "decisionWaitAuthority", ""))
		default:
			lines = append(lines, say(lang, "decisionWait", ""))
		}
		if len(waiting) > 0 {
			lines = append(lines, say(lang, "decisionWaiting", strings.Join(waiting, ", ")))
		}
		if kind == "choice" && (data.DesignOffer != nil || data.ProductChoice != nil) {
			lines = append(lines, say(lang, "decisionReply", ""))
		} else if kind == "choice" && len(choices) == 0 {
			lines = append(lines, say(lang, "replyToAnswer", ""))
		}
	}
	if evidence != "" && evidence != link {
		rows = append(rows, []map[string]string{{"text": say(lang, "decisionEvidence", ""), "url": evidence}})
	}
	if link != "" {
		rows = append(rows, []map[string]string{{"text": say(lang, "decisionOpen", ""), "url": link}})
	}
	return strings.Join(lines, "\n"), tgMarkup{InlineKeyboard: rows}, nil
}

func telegramStructuredChoice(card *contract.ProductChoiceCard, choices []string, lang, callbackPrefix string) (string, [][]map[string]string) {
	lines := []string{card.Decision}
	if card.Recommendation != nil {
		for _, option := range card.Options {
			if option.Value == card.Recommendation.Option {
				lines = append(lines, say(lang, "decisionRecommended", option.Label+" · "+card.Recommendation.Reason))
				break
			}
		}
	}
	if card.Unsealed != nil && *card.Unsealed {
		lines = append(lines, say(lang, "decisionUnsealed", ""))
	}
	buttons := make([]map[string]string, 0, len(card.Options))
	for _, option := range card.Options {
		lines = append(lines, "• "+option.Label+" — "+option.Effect)
		for _, id := range option.ImageArtifactIds {
			if url := telegramFleetLink("/results/", id); url != "" {
				lines = append(lines, "["+say(lang, "decisionImage", "")+"]("+url+")")
			}
		}
		for _, id := range option.DraftArtifactIds {
			if url := telegramFleetLink("/results/", id); url != "" && !slices.Contains(option.ImageArtifactIds, id) {
				lines = append(lines, "["+say(lang, "decisionDraft", "")+"]("+url+")")
			}
		}
		if i := slices.Index(choices, option.Value); i >= 0 {
			buttons = append(buttons, map[string]string{"text": option.Label, "callback_data": callbackPrefix + strconv.Itoa(i)})
		}
	}
	lines = append(lines, card.OnSilence, say(lang, "decisionReply", ""))
	rows := [][]map[string]string{buttons}
	if i := slices.Index(choices, designRework); i >= 0 {
		rows = append(rows, []map[string]string{{"text": say(lang, "decision"+designRework, ""), "callback_data": callbackPrefix + strconv.Itoa(i)}})
	}
	return strings.Join(lines, "\n"), rows
}

func telegramDecisionCopy(text string) (string, string) {
	line, rest, hasRest := strings.Cut(strings.TrimSpace(text), "\n")
	if at := strings.Index(line, "?"); at >= 0 {
		return line[:at+1], strings.TrimSpace(line[at+1:] + "\n" + rest)
	}
	if hasRest {
		return strings.TrimSpace(line), strings.TrimSpace(rest)
	}
	return strings.TrimSpace(line), ""
}

func telegramDecisionEffect(choice, kind, lang string) string {
	switch choice {
	case "accepted", "rejected", designRework:
		return say(lang, "effect"+choice, "")
	case approvalYes:
		return say(lang, "effectApprove", "")
	case approvalNo:
		return say(lang, "effectDecline", "")
	default:
		if kind == "authority" {
			return say(lang, "effectAuthority", "")
		}
		return say(lang, "effectChoice", "")
	}
}

func (d telegramDecisionData) presentation(lang string) *contract.TelegramDecisionPresentation {
	if d.InboxPresentation != nil && d.InboxPresentation.Language == lang {
		return d.InboxPresentation
	}
	return nil
}

func telegramDecisionChoices(raw []byte, data telegramDecisionData, lang string) (choices, labels []string) {
	choices = tgChoices(raw)
	card := data.productChoiceCard(lang)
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
		if p := data.presentation(lang); p != nil {
			label = firstString(p.Options[choice].Label, label)
		}
		if card != nil {
			if i := slices.IndexFunc(card.Options, func(o contract.ProductChoiceCardOption) bool { return o.Value == choice }); i >= 0 {
				label = card.Options[i].Label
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

func telegramPrivateDecisionEnd(q *Request, x db.TelegramQuestionsEndedRow) (string, tgMarkup, error) {
	empty := tgMarkup{InlineKeyboard: [][]map[string]string{}}
	tp, err := q.db().TelegramPersonByUser(q.ctx(), x.ChatID)
	if errors.Is(err, pgx.ErrNoRows) {
		return say("", "decisionClosed", ""), empty, nil
	}
	if err != nil {
		return "", empty, err
	}
	lang := tp.Language
	row, data, holder, err := telegramPrivateDecision(q, x.ID, true)
	if err != nil {
		return "", empty, err
	}
	if holder == nil || holder.Email != tp.Email {
		return say(lang, "decisionClosed", ""), empty, nil
	}
	person, err := resolveAccessTx(q.ctx(), q.tx, holder.Email)
	if err != nil {
		return "", empty, err
	}
	if person == nil || person.machine() || !mayAccessProjectID(person, row.Project) {
		return say(lang, "decisionClosed", ""), empty, nil
	}
	body, keys, err := telegramDecisionContent(q, row, data, telegramDecisionKind(row, data), lang, nil, false)
	if err != nil {
		return "", empty, err
	}
	if x.State != "answered" {
		return body + "\n\n— " + say(lang, "withdrawn", ""), keys, nil
	}
	answer := x.Answer
	choices, labels := telegramDecisionChoices(row.Options, data, lang)
	if i := slices.Index(choices, answer); i >= 0 {
		answer = labels[i]
	}
	who, _, _ := strings.Cut(x.AnsweredBy, "@")
	if p := q.peopleSnapshot().person(x.AnsweredBy); p != nil && p.Name != "" {
		who = p.Name
	}
	at := say(lang, "decisionUnknownTime", "")
	if x.AnsweredAt != nil {
		at = x.AnsweredAt.UTC().Format(time.RFC3339)
	}
	return body + "\n\n✓ " + say(lang, "decisionAnswered", strings.Join([]string{
		clip(answer, 300), firstString(who, say(lang, "decisionUnknownActor", "")), at,
	}, " · ")), keys, nil
}

func telegramRepairCollapsedCards(q *Request) error {
	cards, err := q.db().TelegramCollapsedOpenCards(q.ctx())
	if err != nil {
		return err
	}
	for _, card := range cards {
		row, data, holder, err := telegramPrivateDecision(q, card.ID, false)
		if err != nil {
			return err
		}
		if holder == nil {
			continue
		}
		tp, err := q.db().TelegramPersonGet(q.ctx(), holder.Email)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && tp.TelegramUserID != card.ChatID {
			continue
		}
		if err != nil {
			return err
		}
		replacement, err := q.db().TelegramOutboxGet(q.ctx(), "q:"+row.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && replacement.ChatID == card.ChatID && replacement.ThreadID == 0 &&
			deref64(replacement.TelegramMessageID) != deref64(card.TelegramMessageID) &&
			telegramUsableRoomCard(replacement, row, data, tp.Language) {
			_, ended := q.db().TelegramOutboxGet(q.ctx(), "qend:"+row.ID)
			if errors.Is(ended, pgx.ErrNoRows) {
				continue
			}
			if ended != nil {
				return ended
			}
		}
		kind := telegramDecisionKind(row, data)
		waiting, err := telegramDecisionWaiting(row, holder)
		if err != nil {
			return err
		}
		body, keys, err := telegramDecisionContent(q, row, data, kind, tp.Language, waiting, true)
		if err != nil {
			return err
		}
		if err := telegramOutbox(q, db.TelegramOutboxAddParams{ID: "qrepair:" + row.ID, ChatID: card.ChatID,
			Kind: "edit", EditMessageID: card.TelegramMessageID, Text: body, Payload: jsonBytes(keys)}); err != nil {
			return err
		}
	}
	return nil
}

func telegramUsableRoomCard(o db.TelegramOutbox, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, lang string) bool {
	if o.State != "sent" || o.TelegramMessageID == nil || o.Kind != "text" {
		return false
	}
	if card := data.productChoiceCard(lang); card != nil {
		body, buttons := telegramStructuredChoice(card, tgChoices(row.Options), lang, "q:"+row.ID+":")
		var keys tgMarkup
		return o.Text == body && json.Unmarshal(o.Payload, &keys) == nil &&
			len(keys.InlineKeyboard) >= len(buttons) && slices.EqualFunc(keys.InlineKeyboard[:len(buttons)], buttons,
			func(a, b []map[string]string) bool { return slices.EqualFunc(a, b, maps.Equal) })
	}
	if strings.TrimSpace(row.Text) == "" || !strings.Contains(o.Text, row.Text) {
		return false
	}
	choices := tgChoices(row.Options)
	if len(choices) == 0 {
		return row.Kind != "secret" && strings.Contains(o.Text, say(lang, "replyToAnswer", ""))
	}
	var keys tgMarkup
	if json.Unmarshal(o.Payload, &keys) != nil {
		return false
	}
	for i, choice := range choices {
		callback := "q:" + row.ID + ":" + strconv.Itoa(i)
		label := telegramRoomAnswerLabel(choice, lang)
		if !slices.ContainsFunc(keys.InlineKeyboard, func(buttons []map[string]string) bool {
			return slices.ContainsFunc(buttons, func(button map[string]string) bool {
				return button["callback_data"] == callback && button["text"] == label
			})
		}) {
			return false
		}
	}
	return true
}

func telegramClearLegacyDecisionNotices(q *Request) error {
	notices, err := q.db().TelegramLegacyDecisionNotices(q.ctx())
	if err != nil {
		return err
	}
	for _, notice := range notices {
		tp, err := q.db().TelegramPersonByUser(q.ctx(), notice.ChatID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := telegramOutbox(q, db.TelegramOutboxAddParams{ID: "qclear:" + notice.ID, ChatID: notice.ChatID,
			Kind: "edit", EditMessageID: notice.TelegramMessageID, Text: say(tp.Language, "decisionArchive", ""),
			Payload: jsonBytes(tgMarkup{InlineKeyboard: [][]map[string]string{}})}); err != nil {
			return err
		}
	}
	return nil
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
	if strings.HasPrefix(o.ID, "qrepair:") {
		return true, nil
	}
	settings, err := personSettings(q, p.Email)
	if err != nil {
		return false, err
	}
	n := settings.TelegramNotify
	if strings.HasPrefix(o.ID, "qrem:") {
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
	for key, words := range map[string][2]string{
		"decisionBatch":            {"Fleet decision cards", "Карточки решений Fleet"},
		"decisionReminder":         {"Still waiting for your decision · %s", "Вашего решения всё ещё ждут · %s"},
		"decisionClosed":           {"Decision closed in Fleet.", "Решение закрыто в Fleet."},
		"decisionArchive":          {"See the decision cards in this chat.", "См. карточки решений в этом чате."},
		"decisionAct":              {"Can you complete the requested action in Fleet?", "Можете выполнить запрошенное действие в Fleet?"},
		"decisionDesign":           {"Which design should Fleet implement?", "Какой вариант дизайна реализовать?"},
		"decisionAcceptQuestion":   {"Do you accept the delivered result?", "Принять результат работы?"},
		"decisionOutcome":          {"Delivered: %s", "Результат: %s"},
		"decisionSourceOutcome":    {"Source outcome: %s", "Исходное описание результата: %s"},
		"decisionExpected":         {"Expected outcome: %s", "Ожидаемый результат: %s"},
		"decisionNoOutcome":        {"The result has no summary in Fleet.", "Краткое описание результата отсутствует в Fleet."},
		"decisionRecommended":      {"Recommended: %s", "Рекомендация: %s"},
		"decisionNoRecommendation": {"No recommendation was recorded.", "Рекомендация пока не указана."},
		"decisionReply":            {"Reply to send a rework note.", "Ответьте на сообщение, чтобы отправить замечания."},
		"decisionWaiting":          {"Waiting: %s", "Ожидают: %s"},
		"decisionWait":             {"Without an answer, this decision stays open.", "Без ответа решение останется открытым."},
		"decisionWaitAct":          {"The request stays open until the action is completed in Fleet.", "Запрос останется открытым до выполнения действия в Fleet."},
		"decisionWaitAuthority":    {"Without an answer, the requested action remains unauthorized.", "Без ответа разрешение на действие не будет выдано."},
		"decisionEvidence":         {"Evidence", "Результат и проверки"},
		"decisionOpen":             {"Open in Fleet", "Открыть в Fleet"},
		"decisionaccepted":         {"Accept", "Принять"},
		"decisionrejected":         {"Reject", "Отклонить"},
		"decision" + designRework:  {"Rework", "На доработку"},
		"decisionAnswered":         {"Answered: %s", "Ответ: %s"},
		"decisionUnknownTime":      {"Time unavailable", "Время неизвестно"},
		"decisionUnknownActor":     {"Author unavailable", "Автор неизвестен"},
		"effectaccepted":           {"accept the offered result", "принять предложенный результат"},
		"effectrejected":           {"decline acceptance of the result", "отклонить предложенный результат"},
		"effect" + designRework:    {"return the proposal for changes", "вернуть предложение на доработку"},
		"effectApprove":            {"authorize the stated action", "разрешить указанное действие"},
		"effectDecline":            {"decline the requested authorization", "отказать в разрешении"},
		"effectAuthority":          {"record this authority decision in Fleet", "зафиксировать это решение о полномочиях в Fleet"},
		"decisionUnsealed":         {"Unsealed design draft", "Незапечатанный черновик дизайна"},
		"decisionDraft":            {"View draft in Fleet", "Открыть черновик во Fleet"},
		"decisionImage":            {"View image in Fleet", "Открыть изображение во Fleet"},
		"effectChoice":             {"record this choice in Fleet", "зафиксировать этот выбор в Fleet"},
	} {
		telegramWords["en"][key], telegramWords["ru"][key] = words[0], words[1]
	}
}
