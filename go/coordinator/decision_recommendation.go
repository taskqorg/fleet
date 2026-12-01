package main

import (
	"encoding/json"
	"log/slog"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() { op("question_recommend", recommendDecision) }

func askDecisionRecommendation(q *Request, row db.TelegramPrivateDecisionsRow) (bool, error) {
	if row.Code == nil || len(tgChoices(row.Options)) == 0 {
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
				Text:   "Read Fleet question " + code + " and its evidence. If the evidence supports an offered option, use question_recommend with its option and a one-line reason. Leave the choice to the addressee.",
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
	if err := checkQuestionRecommendation(&r.Recommendation, tgChoices(row.Options)); err != nil {
		return out, err
	}
	n, err := q.db().TelegramDecisionSaveRecommendation(q.ctx(), db.TelegramDecisionSaveRecommendationParams{
		ID: row.ID, Recommendation: jsonBytes(r.Recommendation),
	})
	if err != nil {
		return out, err
	}
	if n == 0 {
		if data.InboxRecommendation != nil && *data.InboxRecommendation == r.Recommendation {
			return contract.QuestionRecommendReply{Saved: true}, nil
		}
		return out, fail(409, "The card was already sent or the decision changed")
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
