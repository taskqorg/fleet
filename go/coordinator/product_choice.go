package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type productChoiceData struct {
	Choice         *contract.ProductChoice `json:"productChoice"`
	SamePicturesAs string                  `json:"samePicturesAs,omitempty"`
}

var legacyManualDraftSelection = regexp.MustCompile(`(?i)To select the draft, use the signed-in owner operation \x60?design_unsealed_select\x60? with taskId \S+ and artifactIds \[[^\]]*\]\.\s*`)
var draftSelectionToolName = regexp.MustCompile(`(?i)\x60?\bdesign_unsealed_select\b\x60?`)
var legacyFleetReference = strings.NewReplacer("[ссылка в Fleet](", "[Открыть в Fleet](", "[Fleet reference](", "[Open in Fleet](",
	"[ссылка в Fleet]", "", "[Fleet reference]", "")

func decisionCardCopy(s string) string {
	s = legacyManualDraftSelection.ReplaceAllString(s, "")
	s = draftSelectionToolName.ReplaceAllString(s, "draft approval")
	return legacyFleetReference.Replace(s)
}

func standaloneUnsealedChoice(c *contract.ProductChoice) bool {
	return c != nil && len(c.Options) == 1 && len(c.UnsealedArtifacts) != 0
}

func checkQuestionRecommendation(rec *contract.QuestionRecommendation, options []string) error {
	if rec != nil && (!slices.Contains(options, rec.Option) || strings.TrimSpace(rec.Reason) == "") {
		return fail(400, "Set recommendation.option to an offered value and give a recommendation.reason")
	}
	return nil
}

func configureProductChoice(q *Request, r *contract.QuestionAskRequest, ask *questionAsk, amendment bool) (string, error) {
	choice := r.Choice
	if choice == nil {
		if r.AddressedTo != nil || r.TaskId != nil {
			return "", fail(400, "A task or addressee requires a product choice")
		}
		return "", nil
	}
	if r.TaskId != nil {
		if ask.TaskID != "" && ask.TaskID != *r.TaskId {
			return "", fail(400, "The choice must use the asking execution's task. Omit taskId to use that task. For a decision on another task, use its authorized task handoff.")
		}
		ask.TaskID = *r.TaskId
	}
	var task db.Task
	var samePicturesAs string
	if ask.TaskID != "" {
		if len(choice.UnsealedArtifacts) > 0 {
			if err := q.db().TaskLifecycleLock(q.ctx(), ask.TaskID); err != nil {
				return "", err
			}
		}
		var err error
		task, err = taskLoad(q, ask.TaskID)
		if err != nil {
			return "", err
		}
		if deref(task.ProjectID) != ask.ProjectID || !(openTask[string(task.State)] || amendment && task.State == db.TaskStateCompleted) {
			return "", fail(409, "The task must be open in the choice's project")
		}
	}
	if len(choice.Options) == 0 || len(unique(choice.Options)) != len(choice.Options) ||
		slices.ContainsFunc(choice.Options, func(o string) bool { return strings.TrimSpace(o) == "" || o == designRework }) {
		return "", fail(400, "Set choice.options to distinct, nonempty answer values; omit Request changes from choice.options and choice.optionDetails, because Fleet adds it automatically")
	}
	if err := checkQuestionRecommendation(choice.Recommendation, choice.Options); err != nil {
		return "", err
	}
	if standaloneUnsealedChoice(choice) && !hasProductChoiceDetails(choice) {
		return "", fail(400, "Set the standalone draft's decision, option details and consequence of waiting")
	}
	if err := validateProductChoiceDetails(q, ask.ProjectID, choice); err != nil {
		return "", err
	}
	ask.Options, ask.Data = jsonBytes(append(slices.Clone(choice.Options), designRework)), jsonBytes(productChoiceData{Choice: choice})
	if choice.Need == nil && len(choice.UnsealedArtifacts) == 0 {
		return "", nil // nothing only the owner can give: a bot or the coordinator answers (classify_question)
	}
	holder := firstString(strings.ToLower(deref(r.AddressedTo)), deref(task.DirectedBy), ownerEmail(q))
	if len(choice.UnsealedArtifacts) > 0 {
		if r.AddressedTo == nil {
			holder = ownerEmail(q)
		}
		if ask.ProjectID != "fleet" || !needsDesignSelection(task) || len(choice.UnsealedArtifacts) != len(choice.Options) {
			return "", fail(400, "An unsealed offer needs a visual Fleet task and draft evidence for every option")
		}
		var pictures []contract.DesignUnsealedArtifact
		for _, option := range choice.Options {
			ids := choice.UnsealedArtifacts[option]
			artifacts, ok, err := unsealedDesignArtifacts(q, ask.ProjectID, ask.TaskID, ids)
			if err != nil {
				return "", err
			}
			if !ok || len(ids) == 0 || len(ids) != len(unique(ids)) {
				return "", fail(409, "Each unsealed option needs distinct stored draft artifacts from this task")
			}
			for _, artifact := range artifacts {
				if slices.Contains(designPictureIDs(choice, option), artifact.ArtifactId) {
					pictures = append(pictures, artifact)
				}
			}
		}
		var err error
		samePicturesAs, err = sameDesignPictures(q, task, pictures)
		if err != nil {
			return "", err
		}
	}
	person, err := resolvePersonLive(q, holder)
	if err != nil {
		return "", err
	}
	if r.AddressedTo == nil && len(choice.UnsealedArtifacts) == 0 {
		person, err = productChoiceDefaultRecipient(q, task, holder, person)
		if err != nil {
			return "", err
		}
	}
	if person == nil || person.machine() || !mayAccessProjectID(person, ask.ProjectID) ||
		len(choice.UnsealedArtifacts) > 0 && !person.Owner {
		return "", fail(400, "Set addressedTo to the email of an authorized Fleet person with access to this project. Omit it to use the default decision routing. Unsealed design choices always require and default to the Fleet owner.")
	}
	if person.Owner && !hasProductChoiceDetails(choice) {
		return "", fail(400, "Set choice.decision, choice.onSilence and each option's consequence before asking the Fleet owner")
	}
	if len(choice.UnsealedArtifacts) > 0 {
		// The designer's card has arrived: the problem of its absence closes with the card's transaction.
		if err := problemClose(q, designPicturesCause(task.ID)); err != nil {
			return "", err
		}
	}
	ask.Data = jsonBytes(productChoiceData{Choice: choice, SamePicturesAs: samePicturesAs})
	return person.Email, nil
}

func productChoiceDefaultRecipient(q *Request, task db.Task, holder string, person *Person) (*Person, error) {
	botID, botHolder := strings.CutPrefix(holder, "bot:")
	if !botHolder {
		if person == nil || !person.machine() {
			return q.peopleSnapshot().person(ownerEmail(q)), nil
		}
		var err error
		botID, err = q.db().TaskManagingBot(q.ctx(), task.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	if botID != "" {
		bot, err := readBotFull(q, botID)
		if err != nil && !errors.Is(err, errNotFound) {
			return nil, err
		}
		if err == nil {
			person, err := resolvePersonLive(q, bot.Director)
			if err != nil {
				return nil, err
			}
			if mayWriteIn(person, deref(task.ProjectID)) && !person.machine() {
				return person, nil
			}
		}
	}
	return q.peopleSnapshot().person(ownerEmail(q)), nil
}

func designPictureIDs(choice *contract.ProductChoice, option string) []string {
	if images := choice.OptionDetails[option].ImageArtifactIds; len(images) > 0 {
		return images
	}
	return choice.UnsealedArtifacts[option]
}

// sameDesignPictures compares the retained draft bytes, including newly uploaded copies of an earlier picture.
func sameDesignPictures(q *Request, task db.Task, current []contract.DesignUnsealedArtifact) (string, error) {
	previous, err := q.db().TaskLatestReworkedDesign(q.ctx(), db.TaskLatestReworkedDesignParams{TaskID: &task.ID, Rework: ptr(designRework)})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var data productChoiceData
	if err := json.Unmarshal(previous.Data, &data); err != nil || data.Choice == nil {
		return "", err
	}
	var oldIDs []string
	for option := range data.Choice.UnsealedArtifacts {
		oldIDs = append(oldIDs, designPictureIDs(data.Choice, option)...)
	}
	previousPictures, ok, err := readUnsealedDesignArtifacts(q, deref(task.ProjectID), task.ID, oldIDs, false)
	if err != nil || !ok {
		return "", err
	}
	hashes := func(pictures []contract.DesignUnsealedArtifact) []string {
		out := make([]string, 0, len(pictures))
		for _, picture := range pictures {
			out = append(out, picture.Sha256)
		}
		slices.Sort(out)
		return out
	}
	if slices.Equal(hashes(current), hashes(previousPictures)) {
		return deref(previous.Code), nil
	}
	return "", nil
}

func samePicturesHint(code string, fallback *string) *string {
	if code == "" {
		return fallback
	}
	return ptr("Same pictures as " + code + " (changes requested). Explain in one line why the pictures were kept.")
}

func productChoiceMayAnswer(q *Request, question db.Question, answer string) error {
	var data productChoiceData
	if json.Unmarshal(question.Data, &data) != nil || data.Choice == nil {
		return nil
	}
	if answer != designRework && !slices.Contains(data.Choice.Options, answer) {
		return fail(400, "Choose an offered option or request rework")
	}
	if answer == designRework || len(data.Choice.UnsealedArtifacts) == 0 || question.State != db.QuestionStateOpen {
		return nil
	}
	_, err := selectUnsealedDesign(q, &contract.DesignUnsealedSelectRequest{
		TaskId: deref(question.TaskID), ArtifactIds: data.Choice.UnsealedArtifacts[answer],
	})
	return err
}

func questionAnswerWithReworkNote(row db.Question) string {
	var data struct {
		Note string `json:"reworkNote"`
	}
	answer := deref(row.Answer)
	if answer == designRework && json.Unmarshal(row.Data, &data) == nil && data.Note != "" {
		return answer + "\n" + data.Note
	}
	return answer
}

var proseChoiceItem = regexp.MustCompile(`(?m)^[\t ]*([0-9]+)[.)][\t ]+\S`)

func productChoiceHint(r *contract.QuestionAskRequest) *string {
	if r.Choice != nil {
		pictures := func(option string) bool { return len(r.Choice.OptionDetails[option].ImageArtifactIds) > 0 }
		if r.Choice.Need == nil && len(r.Choice.UnsealedArtifacts) == 0 && slices.ContainsFunc(r.Choice.Options, pictures) {
			return ptr("A bot or the coordinator answers this choice. A design choice with pictures is the owner's only with choice.need design or with choice.unsealedArtifacts.")
		}
		if !hasProductChoiceDetails(r.Choice) {
			return ptr("Put each option's actual consequence in choice.optionDetails, with choice.decision and choice.onSilence. For drafts, attach retained preview images to each option. Use choice.unsealedArtifacts for drafts the owner can select. Fleet adds Rework, so omit a separate rework option.")
		}
		return nil
	}
	if len(r.Options) != 0 {
		return nil
	}
	previous := 0
	for _, item := range proseChoiceItem.FindAllStringSubmatch(r.Text, -1) {
		n, err := strconv.Atoi(item[1])
		if err == nil && n == 2 && previous == 1 {
			return ptr(`When asking a choice, fill choice. Example: {"choice":{"decision":"Which digest should Fleet send?","onSilence":"The digest stays paused.","options":["compact","full"],"optionDetails":{"compact":{"label":"Compact digest","effect":"Send blockers and decisions."},"full":{"label":"Full digest","effect":"Send all updates."}},"recommendation":{"option":"compact","reason":"Routine updates remain in Fleet."}}}`)
		}
		previous = n
	}
	return nil
}

func hasProductChoiceDetails(c *contract.ProductChoice) bool {
	return c != nil && (c.Decision != nil || c.OnSilence != nil || c.OptionDetails != nil)
}

func choiceCopyKey(s string) string {
	return strings.ToLower(strings.TrimRight(strings.Join(strings.Fields(s), " "), ".!?。"))
}

func choiceReworkLabel(s string) bool {
	switch choiceCopyKey(s) {
	case "rework", "request changes", "request a revised draft", "на доработку", "запросить изменения", "запросить новый макет", "запросить доработку":
		return true
	}
	return false
}

func choiceEffect(effect, label string) bool {
	key := choiceCopyKey(effect)
	return key != choiceCopyKey(label) && key != choiceCopyKey(say("en", "effectChoice", "")) &&
		key != choiceCopyKey(say("ru", "effectChoice", ""))
}

func validateProductChoiceDetails(q *Request, project string, c *contract.ProductChoice) error {
	if !hasProductChoiceDetails(c) {
		return nil
	}
	if !deliveryDecisionLine(deref(c.Decision), 400) {
		return fail(400, "Set choice.decision to one plain line of up to 400 characters")
	}
	if !deliveryDecisionLine(deref(c.OnSilence), 240) {
		return fail(400, "Set choice.onSilence to one plain line of up to 240 characters")
	}
	if len(c.Options) > 5 || len(c.Options) < 2 && !standaloneUnsealedChoice(c) {
		return fail(400, "Give a structured choice two to five values, or one for a standalone unsealed design")
	}
	if c.Recommendation != nil && !deliveryDecisionLine(c.Recommendation.Reason, 240) {
		return fail(400, "Set choice.recommendation.reason to one plain line of up to 240 characters")
	}
	labels := map[string]bool{}
	for _, value := range c.Options {
		option, ok := c.OptionDetails[value]
		field := fmt.Sprintf("choice.optionDetails[%q]", value)
		if choiceReworkLabel(value) {
			return fail(400, "Omit "+field+" and the option value "+strconv.Quote(value)+" from choice.options and choice.optionDetails: it is reserved, and Fleet adds Request changes automatically")
		}
		if !ok {
			return fail(400, "Set "+field+".label and "+field+".effect")
		}
		label := choiceCopyKey(deref(option.Label))
		if !deliveryDecisionLine(deref(option.Label), 64) || labels[label] || choiceReworkLabel(label) {
			return fail(400, "Set "+field+".label to a unique short label of up to 64 characters, distinct from Rework")
		}
		labels[label] = true
		if !deliveryDecisionLine(deref(option.Effect), 240) || !choiceEffect(deref(option.Effect), label) {
			return fail(400, "Set "+field+".effect to the actual consequence in one plain line of up to 240 characters")
		}
		if len(option.ImageArtifactIds) != len(unique(option.ImageArtifactIds)) {
			return fail(400, "Name each image once in "+field+".imageArtifactIds")
		}
		if standaloneUnsealedChoice(c) && len(option.ImageArtifactIds) == 0 {
			return fail(400, "Attach the standalone draft previews in "+field+".imageArtifactIds")
		}
		for i, id := range option.ImageArtifactIds {
			if err := validateChoiceArtifact(q, project, id, fmt.Sprintf("%s.imageArtifactIds[%d]", field, i), true); err != nil {
				return err
			}
		}
		if cmp := option.Comparison; cmp != nil {
			if err := validateDesignComparison(q, project, c.UnsealedArtifacts[value], option.ImageArtifactIds, cmp, field+".comparison"); err != nil {
				return err
			}
		}
	}
	if len(c.OptionDetails) != len(c.Options) {
		return fail(400, "Remove choice.optionDetails entries that are not in choice.options")
	}
	return nil
}

func validateChoiceArtifact(q *Request, project, id, field string, image bool) error {
	a, err := q.db().DesignOfferArtifact(q.ctx(), id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err != nil || deref(a.ProjectID) != project || a.DeletedAt != nil || a.Size <= 0 || image && !strings.HasPrefix(strings.ToLower(a.MediaType), "image/") {
		kind := "artifact"
		if image {
			kind = "image artifact"
		}
		return fail(400, "Set "+field+" to a stored "+kind+" ID in this project")
	}
	return nil
}

func validateDesignComparison(q *Request, project string, drafts, pictures []string, cmp *contract.DesignOptionComparison, field string) error {
	if len(drafts) == 0 {
		return fail(400, field+" requires an unsealed design option")
	}
	if !deliveryDecisionLine(cmp.Version, 64) || !deliveryDecisionLine(cmp.Scene, 120) ||
		!deliveryDecisionLine(cmp.Context, 240) || !deliveryDecisionLine(cmp.Reference.Label, 64) ||
		!deliveryDecisionLine(cmp.Candidate.Label, 64) || choiceCopyKey(cmp.Reference.Label) == choiceCopyKey(cmp.Candidate.Label) ||
		cmp.Reference.ArtifactId == cmp.Candidate.ArtifactId {
		return fail(400, field+" needs a version, scene, shared context, and two distinct labeled frames")
	}
	if cmp.Interval != nil && !deliveryDecisionLine(*cmp.Interval, 120) {
		return fail(400, field+".interval must be one line with the exact time interval")
	}
	if deref64(cmp.EventCount) < 0 || deref64(cmp.ErrorCount) < 0 {
		return fail(400, field+" counts must be nonnegative")
	}
	if cmp.ControlNote == nil {
		if !slices.Contains(pictures, cmp.Candidate.ArtifactId) || !slices.Contains(drafts, cmp.Candidate.ArtifactId) {
			return fail(400, field+".candidate must be one of this option's offered pictures")
		}
	} else if !deliveryDecisionLine(*cmp.ControlNote, 240) {
		return fail(400, "Describe the comparison's control frames in "+field+".controlNote")
	}
	if err := validateChoiceArtifact(q, project, cmp.Reference.ArtifactId, field+".reference.artifactId", true); err != nil {
		return err
	}
	if cmp.ControlNote != nil {
		if err := validateChoiceArtifact(q, project, cmp.Candidate.ArtifactId, field+".candidate.artifactId", true); err != nil {
			return err
		}
	}
	if cmp.Behavior != nil {
		if !deliveryDecisionLine(cmp.Behavior.Instruction, 240) || !slices.Contains(drafts, cmp.Behavior.ArtifactId) {
			return fail(400, field+".behavior needs an action and a result from this option's draft")
		}
	}
	if cmp.HandoffArtifactId != nil && !slices.Contains(drafts, *cmp.HandoffArtifactId) {
		return fail(400, field+".handoffArtifactId must belong to this option's draft")
	}
	return nil
}

// Both renderers read the same order, visible copy and answer values. Presentation overlays only the copy.
func (d telegramDecisionData) productChoiceCard(lang string) *contract.ProductChoiceCard {
	c := d.ProductChoice
	if !hasProductChoiceDetails(c) {
		return nil
	}
	card := &contract.ProductChoiceCard{Decision: deref(c.Decision), OnSilence: deref(c.OnSilence), Recommendation: decisionRecommendation(d), SamePicturesAs: strPtr(d.SamePicturesAs)}
	if len(c.UnsealedArtifacts) > 0 {
		card.Unsealed = ptr(true)
	}
	presentation := d.presentation(lang)
	if presentation != nil {
		card.Decision = presentation.Summary
		card.OnSilence = firstString(deref(presentation.OnSilence), card.OnSilence)
		if card.Recommendation != nil && presentation.Reason != nil {
			rec := *card.Recommendation
			rec.Reason = *presentation.Reason
			card.Recommendation = &rec
		}
	}
	for _, value := range c.Options {
		option := c.OptionDetails[value]
		item := contract.ProductChoiceCardOption{Value: value, Label: deref(option.Label), Effect: deref(option.Effect), ImageArtifactIds: option.ImageArtifactIds,
			DraftArtifactIds: c.UnsealedArtifacts[value], Comparison: option.Comparison}
		if presentation != nil {
			copy := presentation.Options[value]
			item.Label = firstString(copy.Label, item.Label)
			item.Effect = firstString(copy.Effect, item.Effect)
		}
		if standaloneUnsealedChoice(c) {
			item.Label = say(lang, "decisionAcceptDraft", "")
		}
		item.Label = decisionCardCopy(item.Label)
		item.Effect = decisionCardCopy(item.Effect)
		card.Options = append(card.Options, item)
	}
	card.Decision = decisionCardCopy(card.Decision)
	card.OnSilence = decisionCardCopy(card.OnSilence)
	if card.Recommendation != nil {
		rec := *card.Recommendation
		rec.Reason = decisionCardCopy(rec.Reason)
		card.Recommendation = &rec
	}
	if card.Recommendation != nil {
		if i := slices.IndexFunc(card.Options, func(o contract.ProductChoiceCardOption) bool { return o.Value == card.Recommendation.Option }); i > 0 {
			recommended := card.Options[i]
			copy(card.Options[1:i+1], card.Options[:i])
			card.Options[0] = recommended
		}
	}
	return card
}

func productChoiceForWeb(q *Request, raw []byte) (*contract.ProductChoiceCard, error) {
	var data telegramDecisionData
	if json.Unmarshal(raw, &data) != nil {
		return nil, nil
	}
	if data.DesignOffer != nil {
		lang := ""
		if q.person != nil {
			person, err := q.db().TelegramPersonGet(q.ctx(), q.person.Email)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
			lang = person.Language
		}
		return designOfferCard(data, lang), nil
	}
	if !hasProductChoiceDetails(data.ProductChoice) {
		return nil, nil
	}
	lang := ""
	standalone := standaloneUnsealedChoice(data.ProductChoice)
	if q.person != nil && (data.InboxPresentation != nil || standalone) {
		person, err := q.db().TelegramPersonGet(q.ctx(), q.person.Email)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		lang = person.Language
	}
	card := data.productChoiceCard(lang)
	if standalone {
		card.Options = append(card.Options, standaloneDraftRework(lang))
	}
	return card, nil
}

func designOfferCard(data telegramDecisionData, lang string) *contract.ProductChoiceCard {
	r := data.DesignOffer.Request
	p := data.presentation(lang)
	decision := say(lang, "designOfferSeveralDrafts", "")
	if len(r.Options) == 1 {
		decision = say(lang, "designOfferOneDraft", "")
	}
	if p != nil && strings.TrimSpace(p.Summary) != "" {
		decision = p.Summary
	}
	options := make([]contract.ProductChoiceCardOption, 0, len(r.Options)+1)
	for _, o := range r.Options {
		label := fmt.Sprintf("%s: %s", o.Key, o.Label)
		if p != nil {
			if translated := strings.TrimSpace(p.Options[o.Key].Label); translated != "" {
				label = fmt.Sprintf("%s: %s", o.Key, translated)
			}
		}
		var frames []string
		for _, c := range o.Cases {
			for _, f := range c.Frames {
				frames = append(frames, f.ArtifactId)
			}
		}
		options = append(options, contract.ProductChoiceCardOption{
			Value:            o.Key,
			Label:            label,
			Effect:           say(lang, "designOfferChooseEffect", ""),
			ImageArtifactIds: frames,
		})
	}
	options = append(options, contract.ProductChoiceCardOption{
		Value:  designRework,
		Label:  say(lang, "decisionDraftRework", ""),
		Effect: say(lang, "designOfferReworkEffect", ""),
	})
	return &contract.ProductChoiceCard{
		Decision:  decision,
		OnSilence: say(lang, "designOfferWaiting", ""),
		Options:   options,
	}
}

func standaloneDraftRework(lang string) contract.ProductChoiceCardOption {
	return contract.ProductChoiceCardOption{Value: designRework, Label: say(lang, "decisionDraftRework", ""),
		Effect: say(lang, "effectDraftRework", "")}
}
