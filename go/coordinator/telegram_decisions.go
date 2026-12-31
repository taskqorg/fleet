package main

import (
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type telegramDecisionData struct {
	SamePicturesAs         string `json:"samePicturesAs"`
	answerEligibility      string
	blockedAnswers         []string
	TaskFailureTriage      *taskFailureTriage                     `json:"taskFailureTriage"`
	HumanOnly              bool                                   `json:"humanOnly"`
	CoverageSignInPath     string                                 `json:"coverageSignInPath"`
	CoverageResetAt        int64                                  `json:"coverageResetAt"`
	StallEscalation        bool                                   `json:"stallEscalation"`
	StallActions           []string                               `json:"stallActions"`
	StallTaskCode          string                                 `json:"stallTaskCode"`
	StallCardEvidence      []string                               `json:"stallCardEvidence"`
	InboxRussianRequested  bool                                   `json:"inboxRussianRequested"`
	RecommendationBot      string                                 `json:"recommendationBot"`
	InboxPresentation      *contract.TelegramDecisionPresentation `json:"inboxPresentation"`
	InboxRecommendation    *contract.QuestionRecommendation       `json:"inboxRecommendation"`
	DesignOffer            *designSeal                            `json:"designOffer"`
	ProductChoice          *contract.ProductChoice                `json:"productChoice"`
	Approval               *approvalScope                         `json:"approval"`
	DeliveryAuthority      *contract.DeliveryAuthorityDecision    `json:"deliveryAuthority"`
	Access                 json.RawMessage                        `json:"access"`
	SiteAccessKeys         []string                               `json:"siteAccessKeys"`
	BudgetAsk              json.RawMessage                        `json:"budgetAsk"`
	ProblemDecision        *contract.ProblemDecision              `json:"problemDecision"`
	Escalation             string                                 `json:"escalation"`
	SuppressTelegram       bool                                   `json:"suppressTelegram,omitempty"`
	ArtifactIDs            []string                               `json:"artifactIds"`
	Delivery               *deliveryMergedPR                      `json:"delivery"`
	FailedCheckExecutionID string                                 `json:"failedCheckExecutionId"`
	FailedCheckSummary     string                                 `json:"failedCheckSummary"`
}

func telegramDecisionKind(row db.TelegramPrivateDecisionsRow, data telegramDecisionData) string {
	var access accessCardData
	_ = json.Unmarshal(data.Access, &access)
	switch {
	case len(access.Grants) > 0: // its lines are shown only in Fleet
		return "act"
	case data.Approval != nil || data.DeliveryAuthority != nil || data.Escalation == "authority":
		return "authority"
	case telegramOnlyAct(row.Kind, row.Options, data):
		return "act"
	case row.Kind == "acceptance":
		return "acceptance"
	default:
		return "choice"
	}
}

func telegramOnlyAct(kind string, options []byte, data telegramDecisionData) bool {
	return kind == "secret" || data.Approval == nil &&
		(data.Access != nil || len(data.SiteAccessKeys) > 0 || data.BudgetAsk != nil || data.Escalation == "only-you" && len(tgChoices(options)) == 0)
}

func telegramDecisionPerson(q *Request, row db.TelegramPrivateDecisionsRow, data telegramDecisionData) *Person {
	people := q.peopleSnapshot()
	p := people.person(firstString(row.Holder, ownerEmail(q)))
	if deref(row.AddressedTo) == "" && row.TaskDirector != "" && row.Holder == row.TaskDirector &&
		p != nil && p.machine() && data.Approval == nil {
		p = people.person(ownerEmail(q))
	} else if (row.OutsideProject || row.TaskID == nil) && deref(row.AddressedTo) == "" && data.Approval == nil && data.DeliveryAuthority == nil {
		p = nil
		for _, director := range []string{row.TaskDirector, row.SessionDirector} {
			if candidate := people.person(director); candidate != nil && !candidate.machine() {
				p = candidate
				break
			}
		}
		if p == nil && (row.Kind != "operator_decision" || data.ProductChoice != nil || data.DesignOffer != nil ||
			data.TaskFailureTriage != nil || data.HumanOnly || data.Escalation == "only-you" || telegramOnlyAct(row.Kind, row.Options, data) ||
			data.Escalation == "product" || data.Escalation == "authority") {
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

func (d *telegramDecisionData) readAnswerEligibility(q *Request, id string, p *Person) error {
	recipient := *q
	recipient.person = p
	state, err := exactQuestionEligibility(&recipient, id, &d.blockedAnswers)
	d.answerEligibility = state
	return err
}

func (d telegramDecisionData) answerButtons() bool {
	return d.ProblemDecision == nil && (d.answerEligibility == "" || d.answerEligibility == "eligible" || d.answerEligibility == "rework-only")
}

func (d telegramDecisionData) blocksAnswer(kind, answer string) bool {
	if !d.answerButtons() || slices.Contains(d.blockedAnswers, answer) {
		return true
	}
	if d.answerEligibility != "rework-only" {
		return false
	}
	if kind == "acceptance" {
		return answer != "rejected"
	}
	return answer != designRework
}

func telegramPrivateRoute(row db.TelegramPrivateDecisionsRow, data telegramDecisionData) bool {
	return !row.RoomBound || data.DeliveryAuthority != nil || data.StallEscalation
}

func telegramDecisionAccess(p *Person, row db.TelegramPrivateDecisionsRow) bool {
	if p == nil || isViewer(p) {
		return false
	}
	if scope := databaseScopeOf(p); row.OutsideProject && scope != nil && scope.ProjectIDs != "*" &&
		!slices.Contains(strings.Split(scope.ProjectIDs, ","), "") && deref(row.AddressedTo) != p.Email {
		return false // The question row itself is outside the person's project grant.
	}
	return mayAccessProjectID(p, row.Project)
}

func telegramCheckLinkedPerson(q *Request, email string, chat int64) error {
	if q.person == nil || q.person.Email != email {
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
		if row.Pushed == "" && data.SuppressTelegram {
			continue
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
		if kind != "act" {
			if err := data.readAnswerEligibility(q, row.ID, p); err != nil {
				return err
			}
		}
		if !telegramDecisionEnabled(n, kind, row.Project, now) {
			continue
		}
		if data.TaskFailureTriage != nil {
			if row.Pushed == "" {
				if err := telegramPrivateDecisionCard(q, "qp:"+row.ID, row, data, kind, chat, tp.Language, nil); err != nil {
					return err
				}
			}
			continue
		}
		waiting, err := telegramDecisionWaiting(row, p)
		if err != nil {
			return err
		}
		if data.Escalation != "work-stall" && !data.ownerMerge() && kind != "act" && (kind != "choice" || len(tgChoices(row.Options)) > 0) && (tp.Language == "ru" && data.InboxPresentation == nil && !data.InboxRussianRequested ||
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
	frames, err := telegramCardFrames(q, row, data, lang)
	if err != nil {
		return err
	}
	entry := db.TelegramOutboxAddParams{ID: id, ChatID: chat, Kind: "text", Text: body, SessionID: row.SessionID, Payload: jsonBytes(keys)}
	if len(frames) > 0 {
		entry.Kind = "photo"
		entry.Payload = jsonBytes(telegramPhotoCardPayload{tgMarkup: keys, Frames: frames})
	}
	return telegramOutbox(q, entry)
}

func telegramDecisionContent(q *Request, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, kind, lang string, waiting []string, open bool) (_ string, _ tgMarkup, err error) {
	if stage := telegramWatchStageOf(q, telegramWatchRender); stage != nil {
		start := time.Now()
		defer func() { stage.record(start, err) }()
	}
	return telegramDecisionBody(q, row, data, kind, lang, waiting, open)
}

func telegramDecisionBody(q *Request, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, kind, lang string, waiting []string, open bool) (string, tgMarkup, error) {
	spec, err := telegramDecisionSpec(q, row, data, kind, lang, waiting, "qp:", open)
	if err != nil {
		return "", tgMarkup{}, err
	}
	body, keys := renderTelegramCard(spec)
	return body, keys, nil
}

func telegramDecisionSpec(q *Request, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, kind, lang string, waiting []string, route string, open bool) (telegramCardSpec, error) {
	if triage := data.TaskFailureTriage; triage != nil {
		spec := telegramTaskFailureCard(row, triage, lang, route, open && data.answerButtons())
		spec.QuestionVersion = telegramQuestionRevision(row.UpdatedAt)
		return spec, nil
	}
	if data.StallEscalation && len(data.StallCardEvidence) > 0 {
		row.Text = strings.TrimSuffix(row.Text, "\n\n"+strings.Join(data.StallCardEvidence, "\n\n"))
	}
	row.Text = decisionCardCopy(row.Text)
	task := firstString(deref(row.TaskCode), data.StallTaskCode)
	project := row.Project
	if project == "fleet" {
		project = "Fleet"
	}
	spec := telegramCardSpec{
		Code: deref(row.Code), Context: firstString(task, project, "Fleet"), Language: lang,
		QuestionVersion: telegramQuestionRevision(row.UpdatedAt),
		CallbackPrefix:  route + row.ID + ":", Open: open && data.answerButtons(), FleetURL: telegramDecisionLink(row, data),
		Warning: data.StallEscalation || data.Escalation == "work-stall" || kind == "authority",
	}
	choices, labels, numbered := telegramDecisionChoices(row, data, lang, kind)
	presentation := data.presentation(lang)
	var card *contract.ProductChoiceCard
	if kind == "choice" {
		card = data.productChoiceCard(lang)
	}
	wait := telegramWaitingCopy(waiting, task, lang)
	question, details := telegramDecisionCopy(telegramCardContext(row.Text))
	if data.StallTaskCode != "" {
		question = strings.TrimPrefix(question, data.StallTaskCode+" ")
	}
	switch {
	case card != nil:
		question, details = card.Decision, ""
		if card.Unsealed != nil && *card.Unsealed {
			details = say(lang, "decisionUnsealed", "")
		}
		if card.SamePicturesAs != nil {
			details += "\n" + say(lang, "decisionSamePictures", *card.SamePicturesAs)
		}
		silence := telegramMaterialWait(card.OnSilence, lang)
		if silence != "" {
			if wait == say(lang, "decisionCurrentTaskWaiting", "") {
				wait = ""
			}
			wait = strings.TrimSpace(silence + "\n" + wait)
		}
	case kind == "act":
		question, details = telegramCardSummary(telegramCardText(row.Text, lang), data.StallEscalation), ""
		if row.Kind == "secret" {
			question = telegramKeyRequestCopy(row.Options, lang)
		}
		question = firstString(question, say(lang, "decisionAct", ""))
		wait = say(lang, "decisionWaitAct", "")
	case kind == "authority":
		if data.Approval != nil {
			question, details = telegramApprovalCopy(q, row.Project, *data.Approval, lang)
		}
		wait = say(lang, "decisionWaitAuthority", "")
	case kind == "acceptance":
		details = ""
		var err error
		question, err = telegramAcceptanceSummary(q, row, data, lang)
		if err != nil {
			return telegramCardSpec{}, err
		}
		if data.Delivery != nil {
			spec.ResultURL = data.Delivery.URL
		}
		if len(data.ArtifactIDs) > 0 {
			spec.ResultURL = firstString(telegramFleetLink("/results/", data.ArtifactIDs[0]), spec.ResultURL)
		}
	}
	if presentation != nil && card == nil && kind != "acceptance" && row.Kind != "secret" {
		question = presentation.Summary
		if kind != "authority" {
			details = ""
		}
	}
	if len(numbered.options) > 0 {
		question, details = firstString(numbered.summary, say(lang, "decisionChoose", "")), ""
	} else if kind == "choice" && len(choices) == 0 && presentation == nil && open {
		question, details = row.Text, ""
	}
	if lang == "ru" && presentation == nil && (kind == "choice" || kind == "act" && row.Kind != "secret") &&
		!data.StallEscalation && data.Escalation != "work-stall" {
		question = say(lang, "decisionSource", question)
	}
	spec.Summary = telegramCardContext(telegramCardText(question, lang))
	spec.Details = telegramCardText(details, lang)
	if data.Approval == nil {
		if kind != "acceptance" && (!open || len(choices) > 0) {
			spec.Summary = telegramCardSummary(spec.Summary, data.StallEscalation)
		}
		if data.StallEscalation && len(data.StallCardEvidence) > 0 {
			// Excerpt each source so long worker prose cannot hide the duty note.
			sections := []string{}
			if strings.TrimSpace(spec.Details) != "" {
				sections = append(sections, spec.Details)
			}
			for _, evidence := range data.StallCardEvidence {
				sections = append(sections, telegramCardText(evidence, lang))
			}
			for i, section := range sections {
				sections[i] = telegramCardExcerpt(section, 600/len(sections))
			}
			spec.Details = strings.Join(sections, "\n\n")
		} else {
			spec.Details = telegramCardExcerpt(spec.Details, 600)
		}
	}
	if open {
		if data.ProblemDecision != nil {
			wait = say(lang, "decisionWaitAct", "")
		}
		spec.Wait = telegramCardText(wait, lang)
		switch {
		case spec.Open && card != nil && route == "q:":
			spec.Reply = say(lang, "decisionReply", "")
		case spec.Open && kind != "act" && (len(choices) == 0 || route == "q:" && card == nil):
			spec.Reply = say(lang, "replyToAnswer", "")
		}
	}
	if kind == "act" {
		return spec, nil
	}

	rec := decisionRecommendation(data)
	switch {
	case card != nil:
		rec = card.Recommendation
	case rec == nil && data.DeliveryAuthority != nil:
		rec = &contract.QuestionRecommendation{Option: data.DeliveryAuthority.Recommendation}
	}
	if rec == nil || !slices.Contains(choices, rec.Option) {
		rec = numbered.recommendation
	}
	var frames map[string][]telegramDecisionFrame
	if open {
		var err error
		if route == "qp:" {
			frames, err = telegramDecisionFallbackFrames(q, row, data, lang)
		} else {
			frames, err = telegramDecisionFrames(q, row, data, lang)
		}
		if err != nil {
			return telegramCardSpec{}, err
		}
	}
	for i, value := range choices {
		option := telegramCardOption{
			Value: value, Label: labels[i], Effect: telegramOptionEffect(data, card, value, kind, lang, i),
			Frames: frames[value], Blocked: data.blocksAnswer(kind, value),
		}
		if len(numbered.options) > 0 {
			label, effect, ok := strings.Cut(value, " — ")
			option.Label, option.Effect = "", value
			if ok {
				option.Label, option.Effect = label, effect
			}
		}
		if rec != nil && value == rec.Option {
			option.Recommended, option.Reason = true, rec.Reason
			if presentation != nil && presentation.Reason != nil {
				option.Reason = *presentation.Reason
			} else if option.Reason != "" && lang == "ru" {
				option.Reason = say(lang, "decisionSource", option.Reason)
			}
		}
		spec.Options = append(spec.Options, option)
	}
	return spec, nil
}

func telegramOptionEffect(data telegramDecisionData, card *contract.ProductChoiceCard, value, kind, lang string, index int) string {
	if card != nil {
		for _, option := range card.Options {
			if option.Value == value {
				return option.Effect
			}
		}
		if value == designRework && standaloneUnsealedChoice(data.ProductChoice) {
			return standaloneDraftRework(lang).Effect
		}
	}
	if p := data.presentation(lang); p != nil && p.Options[value].Effect != "" {
		return p.Options[value].Effect
	}
	if a := data.DeliveryAuthority; a != nil {
		for _, option := range a.Choices {
			if option.Label == value {
				return option.Consequence
			}
		}
	}
	if data.StallEscalation || data.Escalation == "work-stall" {
		for _, action := range []string{"retry", "diagnose", "master", "recheck", "cancel"} {
			if index < len(data.StallActions) && action == data.StallActions[index] ||
				value == say("en", "stall_"+action, "") || value == say("ru", "stall_"+action, "") {
				return say(lang, "effectStall_"+action, "")
			}
		}
	}
	if data.DesignOffer != nil && value != designRework {
		return say(lang, "effectDesign", "")
	}
	if data.ownerMerge() && value == data.Approval.mergeYes() {
		return data.Approval.mergeEffect(lang)
	}
	return telegramDecisionEffect(value, kind, lang)
}

func (d telegramDecisionData) decisionPreviewIDs(value string) []string {
	if d.ProductChoice != nil {
		return d.ProductChoice.OptionDetails[value].ImageArtifactIds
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

// ownerMerge: the card shows Fleet's own words only, and no bot is asked for others.
func (d telegramDecisionData) ownerMerge() bool {
	return d.Approval != nil && d.Approval.Action == ownerMergeApproval
}

func (d telegramDecisionData) presentation(lang string) *contract.TelegramDecisionPresentation {
	if d.InboxPresentation != nil && d.InboxPresentation.Language == lang && !d.ownerMerge() {
		return d.InboxPresentation
	}
	return nil
}

func telegramDecisionChoices(row db.TelegramPrivateDecisionsRow, data telegramDecisionData, lang, kind string) (choices, labels []string, numbered telegramNumberedChoice) {
	choices = coverageQuestionChoices(row.Options, data.CoverageResetAt)
	if kind == "choice" && data.DesignOffer == nil && data.ProductChoice == nil {
		numbered = telegramNumberedQuestion(row.Kind, decisionCardCopy(row.Text), choices)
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
		case ownerMergeYes:
			label = say(lang, "btnMerge", "")
		case ownerMergeOnlyYes:
			label = say(lang, "btnMergeOnly", "")
		case approvalYes, approvalNo:
			label = say(lang, "btn"+strings.ReplaceAll(choice, " ", ""), "")
		default:
			if data.DesignOffer != nil {
				for _, option := range data.DesignOffer.Request.Options {
					if option.Key == choice {
						label = option.Label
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

func telegramFleetLink(path, id string) string {
	if browserOrigin == "" {
		return ""
	}
	return strings.TrimRight(browserOrigin, "/") + path + url.PathEscape(id)
}

func telegramDecisionLink(row db.TelegramPrivateDecisionsRow, data telegramDecisionData) string {
	switch {
	case strings.HasPrefix(data.CoverageSignInPath, "/system/accounts/") || strings.HasPrefix(data.CoverageSignInPath, "/system/access?host="):
		return telegramFleetLink(data.CoverageSignInPath, "")
	case len(data.SiteAccessKeys) > 0:
		return telegramFleetLink("/questions/", row.ID)
	case data.StallTaskCode != "":
		return telegramFleetLink("/tasks/", data.StallTaskCode)
	case data.BudgetAsk != nil:
		return telegramFleetLink("/system/spend", "")
	case row.Kind == "secret" || data.Access != nil && data.Approval == nil:
		return telegramFleetLink("/system/access", "")
	case data.ProductChoice != nil || data.DesignOffer != nil ||
		row.OutsideProject && row.Kind == "operator_decision" && data.Approval == nil && data.DeliveryAuthority == nil:
		return telegramFleetLink("/questions/", row.ID)
	case row.TaskID != nil:
		return telegramFleetLink("/tasks/", *row.TaskID)
	case row.SessionID != nil:
		return conversationLink(*row.SessionID)
	default:
		return telegramFleetLink("/questions/", row.ID)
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
	row, data, _, err := telegramPrivateDecision(q, x.ID, true)
	if err != nil {
		return "", empty, err
	}
	if row.ID == "" {
		return say(lang, "decisionClosed", ""), empty, nil
	}
	// The closing edit belongs to the original delivery in this linked chat.
	person, err := resolveAccessTx(q.ctx(), q.tx, tp.Email)
	if err != nil {
		return "", empty, err
	}
	if !telegramDecisionAccess(person, row) {
		return say(lang, "decisionClosed", ""), empty, nil
	}
	spec, err := telegramDecisionSpec(q, row, data, telegramDecisionKind(row, data), lang, nil, "qp:", false)
	if err != nil {
		return "", empty, err
	}
	if err := telegramCloseCard(q, &spec, x, tp.Email); err != nil {
		return "", empty, err
	}
	body, keys := renderTelegramCard(spec)
	return body, keys, nil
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
		if kind != "act" {
			if err := data.readAnswerEligibility(q, row.ID, holder); err != nil {
				return err
			}
		}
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
	kind := telegramDecisionKind(row, data)
	choices, _, _ := telegramDecisionChoices(row, data, lang, kind)
	// Current cards carry the question code. Older cards need their original question text.
	code := deref(row.Code)
	current := code != "" && strings.HasPrefix(o.Text, code+" · ")
	copy := decisionCardCopy(row.Text)
	if card := data.productChoiceCard(lang); card != nil {
		copy = telegramCardExcerpt(telegramCardText(card.Decision, lang), 400)
	}
	if !current && (strings.TrimSpace(copy) == "" || !strings.Contains(o.Text, copy)) {
		return false
	}
	return telegramActionableCard(db.TelegramCardDeliveriesRow{ID: o.ID, Text: o.Text, Payload: o.Payload},
		row.ID, kind, lang, len(choices))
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
	row, data, p, err := telegramPrivateDecision(q, id, o.Kind == "photo" && !telegramPrivateCardID(o.ID))
	if err != nil || p == nil {
		return false, err
	}
	if (o.Kind == "text" || telegramPrivateCardID(o.ID) || strings.HasPrefix(o.ID, "qalbum:")) && !telegramPrivateRoute(row, data) {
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
	if strings.HasPrefix(o.ID, "qrepair:") || strings.HasPrefix(o.ID, "qframe:") {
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

// Recheck callback-bearing payloads just before sending, preserving non-answer controls and photo metadata.
func telegramCurrentPrivateMarkup(q *Request, id string, chat int64, payload json.RawMessage) (json.RawMessage, error) {
	fields := recOf(payload)
	var keys tgMarkup
	if !jsonGiven(fields["inline_keyboard"]) || json.Unmarshal(payload, &keys) != nil {
		return payload, nil
	}
	prefix := "qp:" + id + ":"
	if !strings.Contains(string(fields["inline_keyboard"]), prefix) {
		return payload, nil
	}
	row, data, _, err := telegramPrivateDecision(q, id, true)
	if err != nil {
		return nil, err
	}
	linked, err := q.db().TelegramPersonByUser(q.ctx(), chat)
	if err != nil {
		return nil, err
	}
	person, err := resolveAccessTx(q.ctx(), q.tx, linked.Email)
	if err != nil {
		return nil, err
	}
	if err := data.readAnswerEligibility(q, id, person); err != nil {
		return nil, err
	}
	kind := telegramDecisionKind(row, data)
	choices, _, _ := telegramDecisionChoices(row, data, linked.Language, kind)
	for i, buttons := range keys.InlineKeyboard {
		keys.InlineKeyboard[i] = slices.DeleteFunc(buttons, func(button map[string]string) bool {
			suffix, answer := strings.CutPrefix(button["callback_data"], prefix)
			if !answer {
				return false
			}
			index, _, err := telegramQuestionOption(suffix)
			return err != nil || index < 0 || index >= len(choices) || data.blocksAnswer(kind, choices[index])
		})
	}
	keys.InlineKeyboard = slices.DeleteFunc(keys.InlineKeyboard, func(buttons []map[string]string) bool { return len(buttons) == 0 })
	fields["inline_keyboard"] = jsonBytes(keys.InlineKeyboard)
	return jsonBytes(fields), nil
}

func init() {
	for key, words := range map[string][2]string{
		"decisionPhotosInReplies":    {"See the photos in the replies to the decision card.", "Кадры в ответах к карточке решения."},
		"decisionBatch":              {"Fleet decision cards", "Карточки решений Fleet"},
		"decisionReminder":           {"Still waiting for your decision · %s", "Вашего решения всё ещё ждут · %s"},
		"decisionClosed":             {"Decision closed in Fleet.", "Решение закрыто в Fleet."},
		"decisionArchive":            {"See the decision cards in this chat.", "См. карточки решений в этом чате."},
		"decisionAct":                {"Can you complete the requested action in Fleet?", "Можете выполнить запрошенное действие в Fleet?"},
		"decisionAddKey":             {"Add a key for connection %s in Fleet.", "Добавьте ключ для подключения %s в Fleet."},
		"decisionKeyActive":          {"The key for connection %s is active", "Ключ для подключения %s активен"},
		"decisionKeyDeclined":        {"Key request declined", "Запрос ключа отклонён"},
		"decisionAnswerDetails":      {"Answer details in Fleet", "Подробности ответа в Fleet"},
		"decisionSource":             {"Source: %s", "Исходный текст: %s"},
		"decisionExpected":           {"Expected outcome: %s", "Ожидаемый результат: %s"},
		"decisionSourceLanguage":     {"Source wording", "На языке источника"},
		"decisionReply":              {"Reply to send a rework note.", "Ответьте на сообщение, чтобы отправить замечания."},
		"decisionFrame":              {"Frame", "Кадр"},
		"decisionCurrentTaskWaiting": {"The task is waiting for this decision.", "Задача ждёт этого решения."},
		"decisionNoOutcome":          {"The result has no summary in Fleet.", "Краткое описание результата отсутствует в Fleet."},
		"decisionChoose":             {"Choose one option", "Выберите один вариант"},
		"decisionWaiting":            {"Waiting: %s", "Ожидают: %s"},
		"decisionWait":               {"Without an answer, this decision stays open.", "Без ответа решение останется открытым."},
		"decisionWaitAct":            {"The request stays open until the action is completed in Fleet.", "Запрос останется открытым до выполнения действия в Fleet."},
		"decisionWaitAuthority":      {"Without an answer, the requested action remains unauthorized.", "Без ответа разрешение на действие не будет выдано."},
		"decisionEvidence":           {"Result ↗", "Результат ↗"},
		"decisionOpen":               {"Open in Fleet ↗", "Открыть в Fleet ↗"},
		"decisionaccepted":           {"Accept", "Принять"},
		"decisionrejected":           {"Reject", "Отклонить"},
		"decision" + designRework:    {"Rework", "На доработку"},
		"decisionAnswered":           {"Selected: %s", "Выбрано: %s"},
		"decisionUnknownTime":        {"Time unavailable", "Время неизвестно"},
		"decisionUnknownActor":       {"Author unavailable", "Автор неизвестен"},
		"effectaccepted":             {"Complete the task with the offered result.", "Задача завершится приёмкой предложенного результата."},
		"effectrejected":             {"Leave the task without an accepted result.", "Задача останется без принятого результата."},
		"effect" + designRework:      {"Return the proposal for changes.", "Предложение вернётся на доработку."},
		"effectApprove":              {"The requested action can proceed.", "Запрошенное действие можно будет выполнить."},
		"approvalStop":               {"This ends an earlier stop: %s", "Это снимет прежнюю остановку: %s"},
		"btnMerge":                   {"Merge and deploy", "Влить и выложить"},
		"effectMerge":                {"Merges this commit into the default branch. This deploys to production.", "Вольёт этот коммит в основную ветку. Это выложит изменения в продакшен."},
		"btnMergeOnly":               {"Merge this commit", "Влить этот коммит"},
		"effectMergeOnly":            {"Merges this commit into %s. Fleet has no deployment on record for this branch, so it does not know whether this deploys.", "Вольёт этот коммит в ветку %s. Выкладка для этой ветки в Fleet не записана, поэтому Fleet не знает, выложит ли это изменения."},
		"effectDecline":              {"Authorization for the action is declined.", "Действие останется без разрешения."},
		"effectAuthority":            {"record this authority decision in Fleet", "зафиксировать это решение о полномочиях в Fleet"},
		"decisionUnsealed":           {"Pictures taken by the designer", "Картинки снял дизайнер"},
		"decisionAcceptDraft":        {"Accept draft", "Принять черновик"},
		"decisionSamePictures":       {"Same pictures as %s (changes requested)", "Те же изображения, что в %s (запрошена доработка)"},
		"decisionRecorded":           {"decision recorded", "решение записано"},
		"decisionNoNote":             {"no note", "без комментария"},
		"decisionOnBehalf":           {"on behalf of %s", "поручитель %s"},
		"decisionAgentUnconfirmed":   {"agent unconfirmed", "агент не подтверждён"},
		"decisionUnknownChannel":     {"channel unknown", "канал неизвестен"},
		"decisionTransferred":        {"Delivered · %s", "Доставлено · %s"},
		"decisionRead":               {"Read by asking session", "Прочитано в разговоре"},
		"decisionAwaitingDelivery":   {"Awaiting delivery", "Ожидает доставки"},
		"decisionNoRecipient":        {"No receiving conversation", "Нет разговора для доставки"},
		"decisionUndelivered":        {"Not delivered", "Не доставлено"},
		"decisionDeliveryUnknown":    {"Delivery unconfirmed", "Доставка не подтверждена"},
		"decisionRemark":             {"Remark", "Замечание"},
		"decisionRemarkShortened":    {"shortened", "сокращено"},
		"decisionDraftRework":        {"Request changes", "Запросить доработку"},
		"effectDraftRework":          {"Keep implementation waiting for a revised draft.", "Реализация будет ждать обновлённого черновика."},
		"decisionQuestion":           {"Question", "Вопрос"},
		"decisionOption":             {"Option", "Вариант"},
		"decisionEffectDetails":      {"Open Fleet for details on this option.", "Подробности этого варианта доступны в Fleet."},
		"effectDesign":               {"This design goes into implementation.", "Этот дизайн пойдёт в реализацию."},
		"designOfferOneDraft":        {"One draft. Accept it or ask for a change.", "Один эскиз. Примите его или попросите изменить."},
		"designOfferSeveralDrafts":   {"Choose a draft or ask for a change.", "Выберите эскиз или попросите внести изменения."},
		"designOfferChooseEffect":    {"The build starts from this draft.", "Начнётся реализация выбранного эскиза."},
		"designOfferReworkEffect":    {"The designer makes another round with your note.", "Дизайнер подготовит новый вариант с учётом вашего комментария."},
		"designOfferWaiting":         {"The task waits until you answer.", "До ответа задача ждёт."},
		"effectStall_retry":          {"Start a new worker attempt on this task.", "Исполнитель запустится повторно."},
		"effectStall_master":         {"Send the stall to the task's master as an addressed item.", "Мастер задачи получит остановку адресным сообщением."},
		"effectStall_diagnose":       {"Send the stall to the duty bot for diagnosis and repair.", "Дежурный бот получит задачу найти и устранить причину остановки."},
		"effectStall_recheck":        {"Ask the duty bot to recheck the problem.", "Дежурный бот повторно проверит проблему."},
		"effectStall_cancel":         {"Stop work and close the task as canceled.", "Работа остановится, задача будет отменена."},
		"effectChoice":               {"record this choice in Fleet", "зафиксировать этот выбор в Fleet"},
	} {
		telegramWords["en"][key], telegramWords["ru"][key] = words[0], words[1]
	}
}
