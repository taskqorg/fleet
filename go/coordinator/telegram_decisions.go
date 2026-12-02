package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type telegramDecisionData struct {
	StallEscalation       bool                                   `json:"stallEscalation"`
	StallTaskCode         string                                 `json:"stallTaskCode"`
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
	people := q.peopleSnapshot()
	p := people.person(firstString(row.Holder, ownerEmail(q)))
	if (row.OutsideProject || row.TaskID == nil) && deref(row.AddressedTo) == "" && data.Approval == nil && data.DeliveryAuthority == nil {
		p = nil
		for _, director := range []string{row.TaskDirector, row.SessionDirector} {
			if candidate := people.person(director); candidate != nil && !candidate.machine() {
				p = candidate
				break
			}
		}
		if p == nil && (row.Kind != "operator_decision" || data.ProductChoice != nil || data.DesignOffer != nil ||
			telegramOnlyAct(row.Kind, data) || data.Escalation == "product" || data.Escalation == "authority") {
			p = people.person(ownerEmail(q))
		}
	}
	if row.Holder == "" && data.Approval != nil {
		people := approvers(q, row.Project, data.Approval.Action)
		if len(people) > 0 {
			p = people[0]
		}
	}
	if !telegramDecisionAccess(p, row) {
		return nil
	}
	if data.Approval != nil && (!mayAccessProjectID(p, row.Project) || !slices.ContainsFunc(approvers(q, row.Project, data.Approval.Action), func(a *Person) bool {
		return a.Email == p.Email
	})) {
		return nil
	}
	return p
}

func telegramPrivateRoute(row db.TelegramPrivateDecisionsRow, data telegramDecisionData) bool {
	return !row.RoomBound || data.DeliveryAuthority != nil || data.StallEscalation
}

func telegramDecisionAccess(p *Person, row db.TelegramPrivateDecisionsRow) bool {
	if p == nil || p.machine() {
		return false
	}
	if scope := databaseScopeOf(p); row.OutsideProject && scope != nil && scope.ProjectIDs != "*" &&
		!slices.Contains(strings.Split(scope.ProjectIDs, ","), "") && deref(row.AddressedTo) != p.Email {
		return false // The question row itself is outside the person's project grant.
	}
	return mayAccessProjectID(p, row.Project) || row.Project == "" && deref(row.AddressedTo) == p.Email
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
		if data.Escalation != "work-stall" && kind != "act" && (kind != "choice" || len(tgChoices(row.Options)) > 0) && (tp.Language == "ru" && data.InboxPresentation == nil && !data.InboxRussianRequested ||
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
	actionUpgrade := kind == "act" && row.ActionContextDue
	_, _, numbered := telegramDecisionChoices(row, data, lang, kind)
	if !remind && !copyDue && len(numbered.options) == 0 && !actionUpgrade {
		return nil
	}
	original, err := telegramWatchOutboxRead(q, q.db().TelegramOutboxGet, row.CardID)
	if err != nil || original.ChatID != chat || original.TelegramMessageID == nil {
		return err
	}
	numberedUpgrade := len(numbered.options) > 0 && strings.Contains(original.Text, say(lang, "replyToAnswer", ""))
	if !remind && !copyDue && !numberedUpgrade && !actionUpgrade {
		return nil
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
	if actionUpgrade {
		id = "qcopy:" + row.ID + ":action-context"
	} else if remind {
		id = "qrem:" + row.ID
	} else if !copyDue {
		id += ":numbered"
		if _, err := telegramWatchOutboxRead(q, q.db().TelegramOutboxGet, id); !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	return telegramOutbox(q, db.TelegramOutboxAddParams{ID: id, ChatID: chat, Kind: "edit",
		EditMessageID: original.TelegramMessageID, Text: body, Payload: jsonBytes(keys)})
}

func telegramPrivateDecisionCard(q *Request, id string, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, kind string, chat int64, lang string, waiting []string) error {
	body, keys, err := telegramDecisionContent(q, row, data, kind, lang, waiting, true)
	if err != nil {
		return err
	}
	if err := telegramQueueDecisionMedia(q, row, data, chat, lang); err != nil {
		return err
	}
	return telegramOutbox(q, db.TelegramOutboxAddParams{ID: id, ChatID: chat, Kind: "text", Text: body,
		SessionID: row.SessionID, Payload: jsonBytes(keys)})
}

func telegramDecisionContent(q *Request, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, kind, lang string, waiting []string, open bool) (_ string, _ tgMarkup, err error) {
	if stage := telegramWatchStageOf(q, telegramWatchRender); stage != nil {
		start := time.Now()
		defer func() { stage.record(start, err) }()
	}
	return telegramDecisionBody(q, row, data, kind, lang, waiting, open)
}

func telegramDecisionBody(q *Request, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, kind, lang string, waiting []string, open bool) (string, tgMarkup, error) {
	row.Text = decisionCardCopy(row.Text)
	task := deref(row.TaskCode)
	ref := strings.Trim(strings.Join(unique([]string{deref(row.Code), task}), " · "), " ·")
	if card := data.productChoiceCard(lang); kind == "choice" && card != nil {
		var frames map[string][]telegramDecisionFrame
		if open {
			var err error
			frames, err = telegramDecisionFallbackFrames(q, row, data, lang)
			if err != nil {
				return "", tgMarkup{}, err
			}
		}
		body, rows := telegramStructuredChoice(card, data.presentation(lang), tgChoices(row.Options), lang, "qp:"+row.ID+":", open, frames,
			telegramWaitingCopy(waiting, task, lang))
		if ref != "" {
			body = ref + "\n\n" + body
		}
		if link := telegramDecisionLink(row, data); link != "" {
			rows = append(rows, []map[string]string{{"text": say(lang, "decisionOpen", ""), "url": link}})
		}
		return body, tgMarkup{InlineKeyboard: rows}, nil
	}
	question, details := telegramDecisionCopy(row.Text)
	rows := [][]map[string]string{}
	link := telegramDecisionLink(row, data)
	var evidence string
	presentation := data.presentation(lang)
	switch kind {
	case "act":
		question, details = telegramCardSubstance(telegramCardText(row.Text, lang)), ""
		switch {
		case row.Kind == "secret":
			question = telegramKeyRequestCopy(row.Options, lang)
		case data.StallEscalation:
			question = row.Text
		case question != "" && lang == "ru":
			question = say(lang, "decisionSource", question)
		}
		question = firstString(question, say(lang, "decisionAct", ""))
		if row.Project != "" {
			ref = strings.Trim(strings.Join([]string{ref, say(lang, "decisionProject", row.Project)}, " · "), " ·")
		}
	case "authority":
		if data.Approval != nil {
			body, err := telegramQuestionBody(q, row.ID, row.Text, lang)
			if err != nil {
				return "", tgMarkup{}, err
			}
			question, details = telegramDecisionCopy(body)
		}
	case "acceptance":
		details = ""
		var err error
		question, err = telegramAcceptanceSummary(q, row, data, lang)
		if err != nil {
			return "", tgMarkup{}, err
		}
		if data.Delivery != nil {
			evidence = data.Delivery.URL
		}
		if browserOrigin != "" && len(data.ArtifactIDs) > 0 {
			evidence = telegramFleetLink("/results/", data.ArtifactIDs[0])
		}
	}

	if presentation != nil && kind != "acceptance" {
		question = presentation.Summary
		if kind != "authority" {
			details = ""
		}
	} else if kind == "choice" && lang == "ru" && data.Escalation != "work-stall" {
		question = say(lang, "decisionSource", question)
	}

	choices, labels, numbered := telegramDecisionChoices(row, data, lang, kind)
	if len(numbered.options) > 0 {
		question = firstString(numbered.summary, say(lang, "decisionChoose", ""))
		details = ""
	} else if kind == "choice" && len(choices) == 0 && presentation == nil {
		if open {
			// Keep the complete prompt available for a reply.
			question, details = row.Text, ""
			if lang == "ru" {
				question = say(lang, "decisionSource", question)
			}
		}
	}
	main := telegramCardText(question, lang)
	if kind != "acceptance" && (!open || len(choices) > 0) {
		main = telegramCardSubstance(main)
	}
	lines := []string{ref, main}
	if kind == "acceptance" {
		lines[1] = telegramCardSection(lang, "decisionHeadingSummary", main)
	} else if kind == "choice" && details == "" {
		lines[1] = telegramCardSummary(lang, main)
	}

	if details != "" {
		detail := telegramCardExcerpt(telegramCardText(details, lang), 600)
		section := telegramCardSection(lang, "decisionHeadingSummary", detail)
		if kind == "choice" {
			section = telegramCardSummary(lang, detail)
		}
		lines = append(lines, section)
	}
	rec := decisionRecommendation(data)
	if rec == nil && data.DeliveryAuthority != nil {
		rec = &contract.QuestionRecommendation{Option: data.DeliveryAuthority.Recommendation}
	}
	if rec == nil || !slices.Contains(choices, rec.Option) {
		rec = numbered.recommendation
	}
	recommended := -1
	if rec != nil {
		recommended = slices.Index(choices, rec.Option)
	}
	if kind != "act" && (open || kind == "choice" || kind == "acceptance") {
		var options []string
		var frames map[string][]telegramDecisionFrame
		if open {
			var err error
			frames, err = telegramDecisionFallbackFrames(q, row, data, lang)
			if err != nil {
				return "", tgMarkup{}, err
			}
		}
		for i, choice := range choices {
			label := telegramCardText(labels[i], lang)
			if len(numbered.options) > 0 {
				options = append(options, fmt.Sprintf("%d. %s", i+1, telegramCardText(choice, lang)))
				continue
			}
			effect := ""
			if data.Escalation != "work-stall" {
				effect = telegramDecisionEffect(choice, kind, lang)
			}
			if a := data.DeliveryAuthority; a != nil {
				for _, option := range a.Choices {
					if option.Label == choice {
						effect = option.Consequence
						break
					}
				}
			}
			if presentation != nil {
				effect = firstString(presentation.Options[choice].Effect, effect)
			}
			line := "• " + label
			if kind == "choice" && (data.ProductChoice != nil || data.DesignOffer != nil) && effect == say(lang, "effectChoice", "") {
				effect = ""
			}
			if effect != "" && choiceEffect(effect, labels[i]) {
				if kind == "acceptance" {
					// The button supplies the short action label.
					line = "• " + telegramCardText(effect, lang)
				} else {
					line += " — " + telegramCardText(effect, lang)
				}
			}
			line = strings.Join(appendDecisionArtifactLinks([]string{line}, frames[choice], lang), "\n")
			options = append(options, line)
		}
		lines = append(lines, telegramCardSection(lang, "decisionHeadingOptions", strings.Join(options, "\n\n")))
		if recommended >= 0 {
			reason := rec.Reason
			if presentation != nil && presentation.Reason != nil {
				reason = *presentation.Reason
			} else if reason != "" && lang == "ru" {
				reason = say(lang, "decisionSource", reason)
			}
			label := telegramCardText(labels[recommended], lang)
			if len(numbered.options) > 0 {
				label = say(lang, "decisionOptionNumber", strconv.Itoa(recommended+1))
			}
			line := "**" + say(lang, "decisionRecommended", label) + "**"
			if reason != "" {
				line += "\n" + telegramCardExcerpt(telegramCardText(reason, lang), 250)
			}
			lines = append(lines, line)
		}
	}
	if open {
		if kind != "act" {
			for _, i := range telegramChoiceOrder(len(choices), recommended) {
				label := telegramCardText(labels[i], lang)
				if len(numbered.options) > 0 {
					excerpt := telegramCardExcerpt(strings.Join(strings.Fields(label), " "), 56)
					label = say(lang, "decisionOptionNumber", strconv.Itoa(i+1))
					if excerpt != "…" {
						label = strconv.Itoa(i+1) + ". " + excerpt
					}
				}
				rows = append(rows, []map[string]string{{"text": label, "callback_data": "qp:" + row.ID + ":" + strconv.Itoa(i)}})
			}
		}
		wait := telegramWaitingCopy(waiting, task, lang)
		switch kind {
		case "act":
			wait = say(lang, "decisionWaitAct", "")
		case "authority":
			wait = say(lang, "decisionWaitAuthority", "")
		}
		lines = append(lines, telegramCardSection(lang, "decisionHeadingConsequences", wait))
		if kind == "choice" && len(choices) == 0 {
			lines = append(lines, say(lang, "replyToAnswer", ""))
		}
	}
	if evidence != "" && evidence != link {
		rows = append(rows, []map[string]string{{"text": say(lang, "decisionEvidence", ""), "url": evidence}})
	}
	if link != "" {
		rows = append(rows, []map[string]string{{"text": say(lang, "decisionOpen", ""), "url": link}})
	}
	return telegramCardParagraphs(lines), tgMarkup{InlineKeyboard: rows}, nil
}

func telegramChoiceOrder(count, recommended int) []int {
	order := make([]int, count)
	for i := range order {
		order[i] = i
	}
	if recommended >= 0 {
		copy(order[1:recommended+1], order[:recommended])
		order[0] = recommended
	}
	return order
}

func (d telegramDecisionData) decisionDrafts(value string) []string {
	if d.ProductChoice != nil {
		return d.ProductChoice.UnsealedArtifacts[value]
	}
	if d.DesignOffer != nil {
		for _, option := range d.DesignOffer.Request.Options {
			if option.Key != value {
				continue
			}
			var frames []string
			for _, c := range option.Cases {
				for _, f := range c.Frames {
					if len(frames) == 3 {
						return frames
					}
					frames = append(frames, f.ArtifactId)
				}
			}
			return frames
		}
	}
	return nil
}

func appendTelegramRoomArtifactLinks(lines, ids []string, label string) []string {
	for i, id := range ids {
		if url := telegramFleetLink("/results/", id); url != "" {
			text := label
			if len(ids) > 1 {
				text += " " + strconv.Itoa(i+1)
			}
			lines = append(lines, "["+text+"]("+url+")")
		}
	}
	return lines
}

func telegramStructuredChoice(card *contract.ProductChoiceCard, presentation *contract.TelegramDecisionPresentation, choices []string, lang, callbackPrefix string, open bool, frames map[string][]telegramDecisionFrame, waiting string) (string, [][]map[string]string) {
	private := strings.HasPrefix(callbackPrefix, "qp:")
	summary := telegramCardExcerpt(telegramCardText(card.Decision, lang), 400)
	if private {
		summary = telegramCardSubstance(summary)
	}
	if lang == "ru" && presentation == nil {
		summary = say(lang, "decisionSource", summary)
	}
	summarySection := telegramCardSection(lang, "decisionHeadingSummary", summary)
	if private {
		summarySection = telegramCardSummary(lang, summary)
	}
	lines := []string{summarySection}
	unsealed := card.Unsealed != nil && *card.Unsealed
	if unsealed {
		lines = append(lines, say(lang, "decisionUnsealed", ""))
	}
	options := slices.Clone(card.Options)
	if slices.Contains(choices, designRework) {
		label, effect := say(lang, "decision"+designRework, ""), say(lang, "effect"+designRework, "")
		if presentation != nil {
			label = firstString(presentation.Options[designRework].Label, label)
			effect = firstString(presentation.Options[designRework].Effect, effect)
		}
		rework := contract.ProductChoiceCardOption{Value: designRework, Label: label, Effect: effect}
		if unsealed && len(card.Options) == 1 {
			rework = standaloneDraftRework(lang)
		}
		options = append(options, rework)
	}
	var effects []string
	buttons := make([]map[string]string, 0, len(options))
	recommended := -1
	if card.Recommendation != nil {
		recommended = slices.IndexFunc(options, func(option contract.ProductChoiceCardOption) bool {
			return option.Value == card.Recommendation.Option
		})
	}
	var recommendation string
	for _, optionIndex := range telegramChoiceOrder(len(options), recommended) {
		option := options[optionIndex]
		label := telegramCardText(option.Label, lang)
		line := "• " + label
		defaultRework := option.Value == designRework && option.Effect == say(lang, "effect"+designRework, "")
		if option.Effect != "" && (!private || !defaultRework && choiceEffect(option.Effect, option.Label)) {
			line += " — " + telegramCardText(option.Effect, lang)
		}
		optionLines := []string{line}
		if private {
			optionLines = appendDecisionArtifactLinks(optionLines, frames[option.Value], lang)
		} else if open {
			optionLines = appendTelegramRoomArtifactLinks(optionLines, option.ImageArtifactIds, say(lang, "decisionImage", ""))
			drafts := slices.DeleteFunc(slices.Clone(option.DraftArtifactIds), func(id string) bool { return slices.Contains(option.ImageArtifactIds, id) })
			optionLines = appendTelegramRoomArtifactLinks(optionLines, drafts, say(lang, "decisionDraft", ""))
		}
		effects = append(effects, strings.Join(optionLines, "\n"))
		i := slices.Index(choices, option.Value)
		if i >= 0 && optionIndex == recommended {
			recommendation = "**" + say(lang, "decisionRecommended", label) + "**"
			if reason := telegramCardText(card.Recommendation.Reason, lang); reason != "" {
				recommendation += "\n" + reason
			}
		}
		if i >= 0 && open {
			buttons = append(buttons, map[string]string{"text": label, "callback_data": callbackPrefix + strconv.Itoa(i)})
		}
	}
	wait := telegramCardText(card.OnSilence, lang)
	if private {
		wait = telegramMaterialWait(wait, lang)
		if open && waiting != "" && (wait == "" || waiting != say(lang, "decisionCurrentTaskWaiting", "")) {
			wait = strings.TrimSpace(wait + "\n" + waiting)
		}
	}
	lines = append(lines, telegramCardSection(lang, "decisionHeadingOptions", strings.Join(effects, "\n\n")), recommendation,
		telegramCardSection(lang, "decisionHeadingConsequences", wait))
	if open && !private {
		lines = append(lines, say(lang, "decisionReply", ""))
	}
	return telegramCardParagraphs(lines), telegramChoiceButtonRows(buttons)
}

func telegramChoiceButtonRows(buttons []map[string]string) [][]map[string]string {
	if len(buttons) == 0 {
		return nil
	}
	longest := 0
	for _, button := range buttons {
		longest = max(longest, utf8.RuneCountInString(button["text"]))
	}
	// Allow room for the longest label in every column and for each button's padding.
	const maxLabelRunes, rowBudget, buttonPadding = 15, 42, 4
	if longest <= maxLabelRunes && (longest+buttonPadding)*len(buttons) <= rowBudget {
		return [][]map[string]string{buttons}
	}
	rows := make([][]map[string]string, 0, len(buttons))
	for i := range buttons {
		rows = append(rows, buttons[i:i+1:i+1])
	}
	return rows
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

func telegramDecisionChoices(row db.TelegramPrivateDecisionsRow, data telegramDecisionData, lang, kind string) (choices, labels []string, numbered telegramNumberedChoice) {
	choices = tgChoices(row.Options)
	if kind == "choice" && data.DesignOffer == nil && data.ProductChoice == nil {
		numbered = telegramNumberedQuestion(row.Kind, row.Text, choices)
		if len(numbered.options) > 0 {
			choices = numbered.options
		}
	}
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
			} else if choice == designRework && standaloneUnsealedChoice(data.ProductChoice) {
				label = standaloneDraftRework(lang).Label
			}
		}
		labels = append(labels, label)
	}
	return choices, labels, numbered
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
	case data.StallTaskCode != "":
		return telegramFleetLink("/tasks/", data.StallTaskCode)
	case data.BudgetAsk != nil:
		return telegramFleetLink("/system/spend", "")
	case row.Kind == "secret" || data.Access != nil && data.Approval == nil:
		return telegramFleetLink("/system/access", "")
	case data.ProductChoice != nil || data.DesignOffer != nil ||
		row.OutsideProject && row.Kind == "operator_decision" && data.Approval == nil && data.DeliveryAuthority == nil:
		return telegramFleetLink("/home?question=", row.ID)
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

func telegramPrivateDecisionEnd(q *Request, x db.TelegramQuestionsEndedRow) (_ string, _ tgMarkup, err error) {
	if stage := telegramWatchStageOf(q, telegramWatchRender); stage != nil {
		start := time.Now()
		defer func() { stage.record(start, err) }()
	}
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
	if !telegramDecisionAccess(person, row) {
		return say(lang, "decisionClosed", ""), empty, nil
	}
	body, keys, err := telegramDecisionBody(q, row, data, telegramDecisionKind(row, data), lang, nil, false)
	if err != nil {
		return "", empty, err
	}
	if x.State != "answered" {
		return body + "\n\n— " + say(lang, "withdrawn", ""), keys, nil
	}
	answer := x.Answer
	choices, labels, _ := telegramDecisionChoices(row, data, lang, telegramDecisionKind(row, data))
	if i := slices.Index(choices, answer); i >= 0 {
		answer = labels[i]
	}
	settings, err := personSettings(q, tp.Email)
	if err != nil {
		return "", empty, err
	}
	return body + "\n\n" + telegramAnswerHistory(q, row.Kind, answer, x.AnsweredBy, x.AnsweredAt, lang, settings.Timezone), keys, nil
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
		replacement, err := telegramWatchOutboxRead(q, q.db().TelegramOutboxGet, "q:"+row.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && replacement.ChatID == card.ChatID && replacement.ThreadID == 0 &&
			deref64(replacement.TelegramMessageID) != deref64(card.TelegramMessageID) &&
			telegramUsableRoomCard(replacement, row, data, tp.Language) {
			_, ended := telegramWatchOutboxRead(q, q.db().TelegramOutboxGet, "qend:"+row.ID)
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
		_, buttons := telegramStructuredChoice(card, data.presentation(lang), tgChoices(row.Options), lang, "q:"+row.ID+":", true, nil, "")
		var keys tgMarkup
		if !(strings.Contains(o.Text, card.Decision) ||
			strings.Contains(o.Text, telegramCardExcerpt(telegramCardText(card.Decision, lang), 400))) ||
			json.Unmarshal(o.Payload, &keys) != nil {
			return false
		}
		for _, group := range buttons {
			for _, expected := range group {
				if !slices.ContainsFunc(keys.InlineKeyboard, func(row []map[string]string) bool {
					return slices.ContainsFunc(row, func(actual map[string]string) bool {
						return actual["callback_data"] == expected["callback_data"] && strings.TrimSpace(actual["text"]) != ""
					})
				}) {
					return false
				}
			}
		}
		return len(buttons) > 0
	}
	if copy := decisionCardCopy(row.Text); strings.TrimSpace(copy) == "" || !strings.Contains(o.Text, copy) {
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
	row, data, p, err := telegramPrivateDecision(q, id, o.Kind == "photo" && !strings.HasPrefix(o.ID, "qalbum:"))
	if err != nil || p == nil {
		return false, err
	}
	if (o.Kind == "text" || strings.HasPrefix(o.ID, "qalbum:")) && !telegramPrivateRoute(row, data) {
		return false, nil
	}
	p, err = resolveAccessTx(q.ctx(), q.tx, p.Email)
	if err != nil || !telegramDecisionAccess(p, row) {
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
		"decisionPhotosInReplies":     {"See the photos in the replies to the decision card.", "Кадры в ответах к карточке решения."},
		"decisionBatch":               {"Fleet decision cards", "Карточки решений Fleet"},
		"decisionReminder":            {"Still waiting for your decision · %s", "Вашего решения всё ещё ждут · %s"},
		"decisionClosed":              {"Decision closed in Fleet.", "Решение закрыто в Fleet."},
		"decisionArchive":             {"See the decision cards in this chat.", "См. карточки решений в этом чате."},
		"decisionAct":                 {"Can you complete the requested action in Fleet?", "Можете выполнить запрошенное действие в Fleet?"},
		"decisionProject":             {"Project: %s", "Проект: %s"},
		"decisionAddKey":              {"Add a key for connection %s in Fleet.", "Добавьте ключ для подключения %s в Fleet."},
		"decisionKeyActive":           {"The key for connection %s is active", "Ключ для подключения %s активен"},
		"decisionKeyDeclined":         {"Key request declined", "Запрос ключа отклонён"},
		"decisionAnswerDetails":       {"Answer details in Fleet", "Подробности ответа в Fleet"},
		"decisionSource":              {"Source: %s", "Исходный текст: %s"},
		"decisionExpected":            {"Expected outcome: %s", "Ожидаемый результат: %s"},
		"decisionSourceLanguage":      {"Source wording", "На языке источника"},
		"decisionReply":               {"Reply to send a rework note.", "Ответьте на сообщение, чтобы отправить замечания."},
		"decisionDraft":               {"View draft in Fleet", "Открыть черновик в Fleet"},
		"decisionImage":               {"View image in Fleet", "Открыть изображение в Fleet"},
		"decisionFrame":               {"Frame", "Кадр"},
		"decisionCurrentTaskWaiting":  {"The task is waiting for this decision.", "Задача ждёт этого решения."},
		"decisionNoOutcome":           {"The result has no summary in Fleet.", "Краткое описание результата отсутствует в Fleet."},
		"decisionRecommended":         {"Recommended: %s", "Рекомендация: %s"},
		"decisionHeadingSummary":      {"Summary", "Суть"},
		"decisionHeadingOptions":      {"Options", "Варианты"},
		"decisionHeadingConsequences": {"Consequences", "Последствия"},
		"decisionChoose":              {"Choose one option", "Выберите один вариант"},
		"decisionOptionNumber":        {"Option %s", "Вариант %s"},
		"decisionPersonActor":         {"Fleet user", "Пользователь Fleet"},
		"decisionAgentActor":          {"Fleet agent", "Агент Fleet"},
		"decisionWaiting":             {"Waiting: %s", "Ожидают: %s"},
		"decisionWait":                {"Without an answer, this decision stays open.", "Без ответа решение останется открытым."},
		"decisionWaitAct":             {"The request stays open until the action is completed in Fleet.", "Запрос останется открытым до выполнения действия в Fleet."},
		"decisionWaitAuthority":       {"Without an answer, the requested action remains unauthorized.", "Без ответа разрешение на действие не будет выдано."},
		"decisionEvidence":            {"Evidence", "Результат и проверки"},
		"decisionOpen":                {"Open in Fleet", "Открыть в Fleet"},
		"decisionaccepted":            {"Accept", "Принять"},
		"decisionrejected":            {"Reject", "Отклонить"},
		"decision" + designRework:     {"Rework", "На доработку"},
		"decisionAnswered":            {"Answered: %s", "Ответ: %s"},
		"decisionUnknownTime":         {"Time unavailable", "Время неизвестно"},
		"decisionUnknownActor":        {"Author unavailable", "Автор неизвестен"},
		"effectaccepted":              {"Complete the task with the offered result.", "Задача завершится приёмкой предложенного результата."},
		"effectrejected":              {"Leave the task without an accepted result.", "Задача останется без принятого результата."},
		"effect" + designRework:       {"return the proposal for changes", "вернуть предложение на доработку"},
		"effectApprove":               {"authorize the stated action", "разрешить указанное действие"},
		"effectDecline":               {"decline the requested authorization", "отказать в разрешении"},
		"effectAuthority":             {"record this authority decision in Fleet", "зафиксировать это решение о полномочиях в Fleet"},
		"decisionUnsealed":            {"Unsealed design draft", "Незапечатанный черновик дизайна"},
		"decisionAcceptDraft":         {"Accept draft", "Принять черновик"},
		"decisionDraftRework":         {"Request changes", "Запросить доработку"},
		"effectDraftRework":           {"Keep implementation waiting for a revised draft.", "Реализация будет ждать обновлённого черновика."},
		"effectChoice":                {"record this choice in Fleet", "зафиксировать этот выбор в Fleet"},
	} {
		telegramWords["en"][key], telegramWords["ru"][key] = words[0], words[1]
	}
}
