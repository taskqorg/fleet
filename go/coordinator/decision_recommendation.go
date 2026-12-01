package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() { op("question_recommend", recommendDecision) }

func askDecisionRecommendation(q *Request, row db.TelegramPrivateDecisionsRow, lang string) (bool, error) {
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
	if bot.Paused || !mayAccessProjectID(q.peopleSnapshot().person(bot.Director), row.Project) {
		return false, nil
	}
	marked, err := q.db().TelegramDecisionAskRecommendation(q.ctx(), db.TelegramDecisionAskRecommendationParams{ID: row.ID, BotID: bot.Id})
	if err != nil || marked == 0 {
		return false, err
	}
	a, ctx := q.app, q.ctx()
	code := *row.Code
	instruction := "Read Fleet question " + code + " and its evidence. If no recommendation is recorded and the evidence supports an offered option, use question_recommend with its exact option and a one-line reason. Leave the choice to the addressee."
	if lang == "ru" {
		instruction += " In the same call, supply presentation in Russian: summarize the real decision in one sentence (for acceptance, what was actually delivered) and supply the exact offered options as keys with a short Russian button label and specific consequence for each. Preserve the intent and answer values. Translate the recommendation's reason if present. Do not invent evidence, choices, or consequences."
	}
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
				Cause: "decision-recommendation", DedupKey: "decision-recommendation:" + row.ID,
				Text:   instruction,
				SentBy: "Fleet", Source: "trigger", CheckPause: true, Thread: "decision-recommendations",
			})
			return err
		})
		if err != nil {
			slog.Warn("Telegram decision recommendation wake failed", "question", code)
		}
	})
	return true, nil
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
	if ref.Type != "question" {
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
	choices := tgChoices(row.Options)
	if err := checkQuestionRecommendation(r.Recommendation, choices); err != nil {
		return out, err
	}
	if r.Recommendation == nil && r.Presentation == nil {
		return out, fail(400, "Supply a recommendation or localized decision copy")
	}
	patch := struct {
		Recommendation *contract.QuestionRecommendation       `json:"inboxRecommendation,omitempty"`
		Presentation   *contract.TelegramDecisionPresentation `json:"inboxPresentation,omitempty"`
	}{Recommendation: r.Recommendation, Presentation: r.Presentation}
	if r.Recommendation != nil {
		if rec := decisionRecommendation(data); rec != nil && *rec != *r.Recommendation {
			return out, fail(409, "The decision already has another recommendation")
		}
	}
	if p := r.Presentation; p != nil {
		if p.Language != "ru" || !deliveryDecisionLine(p.Summary, 400) || len(p.Options) != len(choices) {
			return out, fail(400, "Supply a Russian summary and copy for each offered option")
		}
		labels := map[string]bool{}
		for _, choice := range choices {
			o := p.Options[choice]
			label := strings.ToLower(o.Label)
			if !deliveryDecisionLine(o.Label, 64) || !deliveryDecisionLine(o.Effect, 240) || labels[label] {
				return out, fail(400, "Supply distinct Russian button labels and a consequence for each exact offered option")
			}
			labels[label] = true
		}
		if p.Reason != nil && !deliveryDecisionLine(*p.Reason, 240) {
			return out, fail(400, "Supply the translated recommendation reason in one line")
		}
		if data.InboxPresentation != nil && !bytes.Equal(jsonBytes(data.InboxPresentation), jsonBytes(p)) {
			return out, fail(409, "The decision already has localized copy")
		}
	}
	n, err := q.db().TelegramDecisionSaveRecommendation(q.ctx(), db.TelegramDecisionSaveRecommendationParams{
		ID: row.ID, Copy: jsonBytes(patch),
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
	default:
		return data.InboxRecommendation
	}
}
