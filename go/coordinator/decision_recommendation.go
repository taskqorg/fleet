package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() { op("question_recommend", recommendDecision) }

const (
	presentationSummaryLimit = 400
	presentationLabelLimit   = 64
	presentationDetailLimit  = 240
)

const localizedCopyReadback = "Read the question with questions_list for context and leave the stored copy in place."

func askDecisionRecommendation(q *Request, row db.TelegramPrivateDecisionsRow, lang string, answered bool) (bool, error) {
	if row.Code == nil || lang != "ru" && len(tgChoices(row.Options)) == 0 {
		return false, nil
	}
	botID, err := problemOwner(q, row.Project)
	if err != nil || botID == nil {
		return false, err
	}
	bot, err := readBotFull(q, *botID)
	if err != nil {
		return false, err
	}
	if !mayAccessProjectID(q.peopleSnapshot().person(bot.Director), row.Project) {
		return false, nil
	}
	marked, err := q.db().TelegramDecisionAskRecommendation(q.ctx(), db.TelegramDecisionAskRecommendationParams{ID: row.ID, BotID: bot.Id, Russian: lang == "ru"})
	if err != nil || marked == 0 {
		return false, err
	}
	a, ctx := q.app, q.ctx()
	code := *row.Code
	instruction := "Read Fleet question " + code + " and its evidence. Use question_history for the original structured choice. If no recommendation is recorded and the evidence supports an offered option, use question_recommend with its exact option and a one-line reason. Leave the choice to the addressee."
	if lang == "ru" {
		instruction += " Supply presentation in Russian, with any new recommendation in the same call. Summarize the real decision in one sentence (for acceptance, what was actually delivered) and supply the exact offered options as keys with a short Russian button label and actual consequence for each. Use one or two concise factual sentences, with no generic acceptance question or outcome prefix. Write option effects as the material differences and omit verbatim or rephrased repeats of the button label. For a product choice include Fleet's built-in 'Request changes' answer with its own Russian label and effect. Put consequences in presentation.options. Preserve answer values. Translate the recommendation's reason if present. For a structured choice, translate choice.onSilence into presentation.onSilence and use the structured option effects. For a legacy choice, take the effects from its original question and evidence. Do not invent evidence, choices, or consequences."
		instruction += fmt.Sprintf(" Use nonempty, trimmed lines without tabs or machine IDs. Limits in Unicode code points are %d for summary, %d for each option label, and %d each for an option effect, reason, or a structured choice's onSilence.", presentationSummaryLimit, presentationLabelLimit, presentationDetailLimit)
		instruction += " A 409 saying the decision already has localized copy confirms that a presentation is stored. " + localizedCopyReadback
	}
	dedupKey := "decision-recommendation:" + row.ID
	if lang == "ru" {
		dedupKey += ":ru"
	}
	if answered {
		instruction += " The question is already answered. Supply presentation only and keep the historical decision intact."
	}
	instruction += " Stop submitting after saved:true."
	afterCommit(q, func() {
		err := a.store.Write(ctx, nil, nil, func(bq *Request) error {
			current, err := readBotFull(bq, bot.Id)
			if err != nil {
				return err
			}
			if !mayAccessProjectID(bq.peopleSnapshot().person(current.Director), row.Project) {
				return nil
			}
			_, _, _, err = admitBotWake(bq, &current, botWakeReq{
				Cause: "decision-recommendation", DedupKey: dedupKey,
				Text:   instruction,
				SentBy: "Fleet", Source: "trigger", Thread: "decision-recommendations",
			})
			return err
		})
		if err != nil {
			slog.Warn("Telegram decision recommendation wake failed", "question", code)
		}
	})
	return true, nil
}

func telegramLocalizeAnsweredDecisions(q *Request) error {
	cards, err := q.db().TelegramAnsweredPrivateCardsToLocalize(q.ctx())
	if err != nil {
		return err
	}
	for _, card := range cards {
		row, data, holder, err := telegramPrivateDecision(q, card.ID, true)
		if err != nil {
			return err
		}
		if holder == nil || data.Escalation == "work-stall" {
			continue
		}
		tp, err := q.db().TelegramPersonByUser(q.ctx(), card.ChatID)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if tp.Email == holder.Email && tp.Language == "ru" {
			if _, err := askDecisionRecommendation(q, row, "ru", true); err != nil {
				return err
			}
		}
	}
	return nil
}

func recommendDecision(q *Request, r *contract.QuestionRecommendRequest) (contract.QuestionRecommendReply, error) {
	var out contract.QuestionRecommendReply
	execution, ok := strings.CutPrefix(q.agent, "execution:")
	if !ok || execution == "" {
		return out, fail(403, "Only the assigned duty bot can add the recommendation")
	}
	code := strings.ToUpper(strings.TrimSpace(r.QuestionCode))
	refs, err := resolveCodes(q, []string{code})
	if err != nil {
		return out, err
	}
	ref := refs[code]
	if ref.Type != "Q" {
		return out, errNotFound
	}
	row, err := q.db().TaskQuestionForAnswer(q.ctx(), ref.Id)
	if err != nil {
		return out, err
	}
	var data telegramDecisionData
	if err := json.Unmarshal(row.Data, &data); err != nil {
		return out, err
	}
	if !mayAccessProjectID(q.person, deref(row.ProjectID)) || data.RecommendationBot == "" {
		return out, fail(403, "Only the assigned duty bot can add the recommendation")
	}
	bot, err := q.db().ExecutionBotID(q.ctx(), execution)
	if err != nil {
		return out, err
	}
	if bot != data.RecommendationBot {
		return out, fail(403, "Only the assigned duty bot can add the recommendation")
	}
	answered := row.State == db.QuestionStateAnswered
	recommendation := r.Recommendation
	if answered {
		if r.Presentation == nil || !data.InboxRussianRequested {
			return out, fail(409, "An answered decision accepts only requested localization")
		}
		// A suggestion prepared while the card was open may arrive after the person's answer.
		// The display copy can still be used, with the settled decision and recommendation intact.
		recommendation = nil
	}
	choices := tgChoices(row.Options)
	if err := checkQuestionRecommendation(recommendation, choices); err != nil {
		return out, err
	}
	if recommendation == nil && r.Presentation == nil {
		return out, fail(400, "Supply a recommendation or localized decision copy")
	}
	patch := struct {
		Recommendation *contract.QuestionRecommendation       `json:"inboxRecommendation,omitempty"`
		Presentation   *contract.TelegramDecisionPresentation `json:"inboxPresentation,omitempty"`
	}{Recommendation: recommendation, Presentation: r.Presentation}
	if recommendation != nil {
		if rec := decisionRecommendation(data); rec != nil && *rec != *recommendation {
			return out, fail(409, "The decision already has another recommendation")
		}
	}
	if p := r.Presentation; p != nil {
		if p.Language != "ru" || !deliveryDecisionLine(p.Summary, presentationSummaryLimit) {
			return out, fail(400, "Supply a Russian summary")
		}
		labels := map[string]bool{}
		structured := hasProductChoiceDetails(data.ProductChoice)
		for _, choice := range choices {
			o, ok := p.Options[choice]
			field := fmt.Sprintf("presentation.options[%q]", choice)
			if !ok {
				return out, fail(400, "Include "+field+" using the exact offered answer value")
			}
			label := choiceCopyKey(o.Label)
			if !deliveryDecisionLine(o.Label, presentationLabelLimit) || labels[label] ||
				structured && choice != designRework && choiceReworkLabel(label) {
				return out, fail(400, fmt.Sprintf("Set %s.label to a distinct Russian button label on one plain line of at most %d Unicode code points", field, presentationLabelLimit))
			}
			if !deliveryDecisionLine(o.Effect, presentationDetailLimit) || structured && !choiceEffect(o.Effect, label) {
				return out, fail(400, fmt.Sprintf("Set %s.effect to the actual consequence in Russian on one plain line of at most %d Unicode code points", field, presentationDetailLimit))
			}
			labels[label] = true
		}
		if len(p.Options) != len(choices) {
			return out, fail(400, "Use only the exact offered answer values as presentation.options keys")
		}
		if structured && !deliveryDecisionLine(deref(p.OnSilence), presentationDetailLimit) {
			return out, fail(400, "Set presentation.onSilence to the Russian consequence of silence in one line")
		}
		rec := recommendation
		if rec == nil {
			rec = decisionRecommendation(data)
		}
		if (p.Reason != nil || structured && rec != nil && rec.Reason != "") && !deliveryDecisionLine(deref(p.Reason), presentationDetailLimit) {
			return out, fail(400, "Supply the translated recommendation reason in one line")
		}
		if data.InboxPresentation != nil && !bytes.Equal(jsonBytes(data.InboxPresentation), jsonBytes(p)) {
			return out, fail(409, "The decision already has localized copy. "+localizedCopyReadback)
		}
	}
	n, err := q.db().TelegramDecisionSaveRecommendation(q.ctx(), db.TelegramDecisionSaveRecommendationParams{
		ID: row.ID, Copy: jsonBytes(patch), LocalizeAnswered: answered,
	})
	if err != nil {
		return out, err
	}
	if n == 0 {
		return out, fail(409, "The decision is no longer open")
	}
	return contract.QuestionRecommendReply{Saved: true}, nil
}

func decisionRecommendation(data telegramDecisionData) *contract.QuestionRecommendation {
	switch {
	case data.DesignOffer != nil && data.DesignOffer.Request.Recommendation != nil:
		return data.DesignOffer.Request.Recommendation
	case data.ProductChoice != nil && data.ProductChoice.Recommendation != nil:
		return data.ProductChoice.Recommendation
	case data.ownerMerge():
		return nil
	default:
		return data.InboxRecommendation
	}
}
