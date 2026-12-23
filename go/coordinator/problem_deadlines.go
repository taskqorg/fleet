package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	// limitPassCap: the most deadline hand-offs one minute pass makes, so a
	// backlog drains over minutes instead of waking every bot at once.
	limitPassCap = 10
)

// coordinatorStart: no deadline clock starts before this process did, so a
// deploy does not expire every old row in its first pass.
var coordinatorStart = time.Now()

// assignDueProblemOwners gives every Problem past problemOwnerLimit without an
// actor the next rung of its chain: the Problems duty bot, then the project's
// PM bot, then an owner card. The expiry grants exactly this hand-off; each
// rung's own controls (problem_update, problem_escalate, the card's answer)
// stay under their usual checks. Each attempt is recorded on the Problem and a
// failed row is skipped for one limit, never failing the pass. A task's external
// takeover replaces the owner card (takeoverCoversProblem); an ageing one is read
// again between two transactions, once per task and pass.
func assignDueProblemOwners(ctx context.Context, a *App, now time.Time) error {
	refreshed, failed := map[string]bool{}, map[string]bool{}
	for range limitPassCap {
		var handled bool
		var ageing string
		// Each hand-off can take its own bot conversation and session locks.
		err := a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			ageing = ""
			q.handoffRefreshFailed = failed
			p, err := q.db().ProblemsOwnerDue(q.ctx(), db.ProblemsOwnerDueParams{
				Before: tstz(now.Add(-problemOwnerLimit)), Started: tstz(coordinatorStart),
			})
			handled = err == nil
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := withSavepoint(q, func(q *Request) error {
				if held, err := answeredDeadlineCardHolds(q, p); err != nil || held {
					if err != nil {
						return err
					}
					return q.db().ProblemMarkOwnerDeadline(q.ctx(), db.ProblemMarkOwnerDeadlineParams{ID: p.ID, Rung: "answered"})
				}
				return handOffDueProblem(q, p, refreshed)
			}); err != nil {
				var stale *ageingTakeover
				if errors.As(err, &stale) {
					ageing = stale.taskID
					return nil // rolled back: the row stays due until its takeover is read again
				}
				log.Printf("problem owner deadline %s: %v", problemCode(p.Seq), err)
				return q.db().ProblemMarkOwnerDeadline(q.ctx(), db.ProblemMarkOwnerDeadlineParams{ID: p.ID, Rung: "failed"})
			}
			return nil
		})
		if err != nil || !handled {
			return err
		}
		if ageing != "" {
			refreshed[ageing] = true
			if err := refreshStallHandoff(ctx, a, ageing); err != nil {
				failed[ageing] = true
				log.Printf("problem owner deadline: takeover of task %s: %v", ageing, err)
			}
		}
	}
	return nil
}

// refreshOwnerCards looks again at each open owner card once per limit, at most limitPassCap per pass.
func refreshOwnerCards(ctx context.Context, a *App, now time.Time) error {
	for range limitPassCap {
		var handled bool
		err := a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			p, err := q.db().ProblemsOwnerCardDue(q.ctx(), tstz(now.Add(-problemOwnerLimit)))
			handled = err == nil
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			rung := "owner"
			if err := withSavepoint(q, func(q *Request) error { return refreshOwnerCard(q, p) }); err != nil {
				log.Printf("problem owner card %s: %v", problemCode(p.Seq), err)
				rung = "failed"
			}
			return q.db().ProblemMarkOwnerDeadline(q.ctx(), db.ProblemMarkOwnerDeadlineParams{ID: p.ID, Rung: rung})
		})
		if err != nil || !handled {
			return err
		}
	}
	return nil
}

func handOffDueProblem(q *Request, p db.Problem, refreshed map[string]bool) error {
	if closed, err := reconcileAcceptedReviewEscalation(q, p); err != nil || closed {
		return err
	}
	if linked, err := linkOpenProblemQuestion(q, p, true); err != nil {
		return err
	} else if linked {
		return q.db().ProblemMarkOwnerDeadline(q.ctx(), db.ProblemMarkOwnerDeadlineParams{ID: p.ID, Rung: "question"})
	}
	if p.Phase == "escalated" { // the question it waited for ended
		if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Phase: ptr("working"), ClearQuestion: true}); err != nil {
			return err
		}
		var err error
		if p, err = q.db().ProblemGet(q.ctx(), p.ID); err != nil {
			return err
		}
	}
	// What the person who took the work over solves needs no bot turn either.
	covered, err := takeoverCoversProblem(q, p, refreshed)
	if err != nil {
		return err
	}
	bot, rung := "", "takeover"
	if !covered {
		if bot, rung, err = nextProblemActor(q, p); err != nil {
			return err
		}
		if bot == "" {
			rung = "owner"
			if linked, err := linkOpenProblemQuestion(q, p, false); err != nil {
				return err
			} else if linked {
				rung = "question"
			} else if err := askProblemOwnerDeadline(q, p); err != nil {
				return err
			}
		}
	}
	if err := q.db().ProblemMarkOwnerDeadline(q.ctx(), db.ProblemMarkOwnerDeadlineParams{ID: p.ID, Rung: rung}); err != nil {
		return err
	}
	if bot == "" {
		return nil
	}
	n, err := q.db().ProblemAssignDueOwner(q.ctx(), db.ProblemAssignDueOwnerParams{ID: p.ID, Bot: bot})
	if err != nil || n == 0 {
		return err
	}
	if err := q.db().ProblemQuietWake(q.ctx(), db.ProblemQuietWakeParams{Ids: []string{p.ID}, StuckWakes: problemStuckWakes}); err != nil {
		return err
	}
	return audit(q, "problem:"+p.ID, "owner-deadline", nil, rung+":"+bot,
		auditExtra{ProjectID: p.ProjectID, Reason: problemOwnerDeadlineReason(p)})
}

// ageingTakeover: the task's takeover matches, but its provider observation is too old to rely on.
type ageingTakeover struct{ taskID string }

func (e *ageingTakeover) Error() string {
	return "the takeover of task " + e.taskID + " needs a fresh observation"
}

// takeoverWithdrawal marks an owner card that an external takeover made false. The withdrawal takes the notification
// back, so the queries that announce a Problem once per cycle do not count this card (as with "coverage-reset").
const takeoverWithdrawal = "takeover"

// replacedWithdrawal marks an owner card whose place a question of an agent or a person took. That question is new to the
// owner, so it is announced although the card was.
const replacedWithdrawal = "replaced"

// takenOverWork is what the writer of a task recovery Problem records for an external takeover: the state of the pull
// request or of the run that the person who took it over solves, and the change it belongs to when the writer knows it.
type takenOverWork struct {
	State  takenOverState
	Change string
}

// takenOverState: a writer that repeats a refusal, or cannot tell what blocks the task, leaves it empty, and the owner is asked.
type takenOverState string

const (
	takenOverIdle            takenOverState = "pr-idle"
	takenOverChecksFailed    takenOverState = "pr-checks-failed"
	takenOverQueueFailed     takenOverState = "pr-queue-failed"
	takenOverAmbiguous       takenOverState = "pr-ambiguous"
	takenOverHeadBlocked     takenOverState = "pr-newer-head-blocked"
	takenOverHeadUnconfirmed takenOverState = "pr-head-unconfirmed"
	takenOverStale           takenOverState = "pr-observation-stale"
	takenOverPrerequisite    takenOverState = "pr-prerequisite"
	takenOverNoResult        takenOverState = "run-no-result"
	takenOverRunFailed       takenOverState = "run-failed"
	takenOverRunLost         takenOverState = "run-lost"
)

// blockedDeliveryWork: a closed change is no open pull request to work on, so it has no state here.
func blockedDeliveryWork(pr deliveryMergedPR) takenOverWork {
	switch pr.Stage {
	case string(contract.DeliveryStagePrFailed):
		return takenOverWork{takenOverChecksFailed, pr.changeKey()}
	case string(contract.DeliveryStageMqFailed):
		return takenOverWork{takenOverQueueFailed, pr.changeKey()}
	case "ambiguous":
		return takenOverWork{State: takenOverAmbiguous} // several changes: the record names only the first
	}
	return takenOverWork{}
}

// changeKey names a retained change as delivery recovery does; the URL stands for a change on another forge.
func (pr deliveryMergedPR) changeKey() string {
	if strings.HasPrefix(pr.URL, "https://github.com/") {
		return fmt.Sprintf("github:github.com/%s#%d", pr.Repo, pr.Number)
	}
	return pr.URL
}

// takeoverProblemWork: the task, run and change of a task recovery Problem that describes what the person who took the
// pull request over solves; empty task for every other Problem. It reads only recorded codes and states. A Problem
// without them (a refusal, an unknown cause, a row of an older version) is left out. byRoute: the state is only that no
// recovery route is left, so the refusals recorded for the change must say why.
func takeoverProblemWork(p db.Problem) (taskID, executionID, change string, byRoute bool) {
	taskID = jsonPathString(p.Data, "taskId")
	if p.Source != "task-recovery" || taskID == "" || p.StallStage != nil || jsonPathString(p.Data, "ownerOnlyReason") != "" {
		return "", "", "", false
	}
	executionID = jsonPathString(p.Data, "executionId")
	if p.Cause == taskRecoveryCause(taskID, deliveryRecoveryCause) {
		reason := jsonPathString(p.Data, "reason")
		covered := false
		switch deliveryRecoveryCode(jsonPathString(p.Data, "code")) {
		case deliveryDecision, deliveryExhausted, deliveryCheckCancelled:
			covered = true
		case deliveryRoute:
			covered, byRoute = true, true
		case deliveryUnread:
			covered = reason == deliveryHeadUnknownReason || isTransientDeliveryObservationReason(reason)
		}
		if covered {
			return taskID, executionID, jsonPathString(p.Data, "change"), byRoute
		}
		return "", "", "", false
	}
	switch takenOverState(jsonPathString(p.Data, "takenOverState")) {
	case takenOverIdle, takenOverChecksFailed, takenOverQueueFailed, takenOverAmbiguous, takenOverHeadBlocked,
		takenOverHeadUnconfirmed, takenOverStale, takenOverPrerequisite, takenOverNoResult, takenOverRunFailed, takenOverRunLost:
		return taskID, executionID, jsonPathString(p.Data, "takenOverChange"), false
	}
	return "", "", "", false
}

// takenOverChangeOpen: the Problem is about the pull request taken over (its newest published one), and every refusal
// recorded for that change is technical. One that can need the owner (run budget, access), or an unknown one, gives false.
func takenOverChangeOpen(q *Request, taskID, change string, byRoute bool) (bool, error) {
	pub, err := q.db().TaskLatestPublishedPR(q.ctx(), taskID)
	if err != nil {
		return false, err
	}
	taken := fmt.Sprintf("%s:%s/%s#%d", pub.Provider, pub.Host, pub.Repo, pub.Number)
	if change != "" && !strings.EqualFold(change, taken) {
		return false, nil
	}
	refusals, err := q.db().DeliveryRecoveryRefusals(q.ctx(), db.DeliveryRecoveryRefusalsParams{TaskTarget: "task:" + taskID, Change: taken})
	if err != nil {
		return false, err
	}
	for _, refusal := range refusals {
		if !technicalDeliveryRefusal(refusal) {
			return false, nil
		}
	}
	return !byRoute || len(refusals) > 0, nil
}

// takeoverCoversProblem: a verified external takeover covers the run this Problem names (externalHandoffCoversStall, the
// check of the work-stall cards), so the owner gets no card. The attempt is recorded as rung "takeover" and the Problem
// comes due again after one limit. A takeover that only needs a newer observation is an ageingTakeover error, unless
// this pass has read it already.
func takeoverCoversProblem(q *Request, p db.Problem, refreshed map[string]bool) (bool, error) {
	taskID, executionID, change, byRoute := takeoverProblemWork(p)
	if taskID == "" || executionID == "" {
		return false, nil
	}
	t, err := taskLoad(q, taskID)
	if errors.Is(err, errNotFound) || err == nil && deref(t.ProjectID) != deref(p.ProjectID) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	now := time.Now().UTC()
	covered, err := externalHandoffCoversStall(q, t, executionID, now)
	if err != nil || !covered && refreshed[taskID] {
		return false, err
	}
	matches := covered
	if !covered {
		if matches, err = externalHandoffValid(q, t, executionID, now, false); err != nil {
			return false, err
		}
	}
	if !matches {
		return false, nil
	}
	if open, err := takenOverChangeOpen(q, taskID, change, byRoute); err != nil || !open {
		return false, err
	}
	if !covered {
		return false, &ageingTakeover{taskID}
	}
	return true, nil
}

// withdrawTakenOverDeadlineCards ends the open owner cards of this rule that a takeover, just recorded or refreshed in
// this transaction, makes false. The Problem stays open in phase working and its clock starts again,
// so the owner hears about it at most once per limit, and only after another takeover ended a card.
func withdrawTakenOverDeadlineCards(q *Request, taskID string) error {
	rows, err := q.db().TaskRecoveryProblems(q.ctx(), taskID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.QuestionID == nil {
			continue
		}
		p, err := q.db().ProblemGet(q.ctx(), row.ID)
		if err != nil {
			return err
		}
		card, err := linkedRecoveryQuestion(q, p)
		if err != nil {
			return err
		}
		if card.ID == "" || !ownerDeadlineCard(card) {
			continue
		}
		covered, err := takeoverCoversProblem(q, p, map[string]bool{taskID: true})
		if err != nil {
			return err
		}
		if !covered {
			continue
		}
		if err := withdrawLifecycleDecisionWithKind(q, card.ID, p.ProjectID, "The task was taken over outside Fleet", takeoverWithdrawal); err != nil {
			return err
		}
		if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Phase: ptr("working"), ClearQuestion: true}); err != nil {
			return err
		}
		if err := q.db().ProblemMarkOwnerDeadline(q.ctx(), db.ProblemMarkOwnerDeadlineParams{ID: p.ID, Rung: "takeover"}); err != nil {
			return err
		}
	}
	return nil
}

// A deadline handoff admits a turn in the Problem conversation even when the
// bot has no batch trigger. The director must be able to act in the target project.
func wakeDeadlineBot(q *Request, p db.Problem, botID string) (bool, error) {
	bot, err := readStallDutyBot(q, botID)
	if err != nil || bot == nil || bot.Paused {
		return false, err
	}
	var admitted bool
	err = withSavepoint(q, func(q *Request) error {
		if p.ProjectID != nil && *p.ProjectID != bot.ProjectId {
			if err := verifyProjectActor(q, bot.Director, *p.ProjectID,
				"Bot director is no longer a person of this Fleet",
				"Bot director can no longer act in the Problem's project", true); err != nil {
				return err
			}
		}
		var err error
		_, _, admitted, err = admitBotWake(q, bot, botWakeReq{
			Cause: "owner-deadline", DedupKey: fmt.Sprintf("owner-deadline:%s:%d", p.ID, p.Reopened),
			Text:   problemOwnerDeadlineReason(p) + ". Use problem_get to read the evidence, then problem_update or problem_escalate.",
			SentBy: "fleet", Source: "problem", Thread: problemSubject(p.ID),
		})
		return err
	})
	var refusal *HTTPError
	if errors.As(err, &refusal) && refusal.Code < 500 {
		return false, nil
	}
	return admitted, err
}

// nextProblemActor: the Problems duty bot of the project (or the system duty),
// else the project's PM bot; "" when no bot can act on it. A task recovery
// Problem acts only through a duty bot (checkRecoveryDuty), so it skips the
// PM rung and goes to the owner.
func nextProblemActor(q *Request, p db.Problem) (string, string, error) {
	projectID := deref(p.ProjectID)
	duty, err := newProblemOwner(q, projectID)
	if err != nil {
		return "", "", err
	}
	if duty != nil {
		admitted, err := wakeDeadlineBot(q, p, *duty)
		if err != nil || admitted {
			return *duty, "duty", err
		}
	}
	if projectID == "" || p.Source == "task-recovery" {
		return "", "", nil
	}
	bots, err := q.db().ProjectPMBots(q.ctx(), projectID)
	if err != nil {
		return "", "", err
	}
	for _, bot := range bots {
		if bot == deref(duty) {
			continue
		}
		admitted, err := wakeDeadlineBot(q, p, bot)
		if err != nil || admitted {
			return bot, "pm-bot", err
		}
	}
	return "", "", nil
}

func problemOwnerDeadlineReason(p db.Problem) string {
	return fmt.Sprintf("%s had nobody able to act for %s", problemCode(p.Seq), problemOwnerLimit)
}

// askProblemOwnerDeadline: the last rung, one owner card linked to the Problem
// by its cause. The caller has linked any other open question about the Problem instead (linkOpenProblemQuestion).
func askProblemOwnerDeadline(q *Request, p db.Problem) error {
	owner := ownerEmail(q)
	if owner == "" {
		return errors.New("the Fleet owner is unavailable")
	}
	actions, options, err := ownerCardRecovery(q, p, owner)
	if err != nil {
		return err
	}
	// A card of this rule that is still open keeps its options here; refreshOwnerCard is what changes them.
	if card, err := linkedRecoveryQuestion(q, p); err != nil {
		return err
	} else if card.ID != "" && ownerDeadlineCard(card) {
		var old workStallDecision
		if err := lenientDecode(card.Data, &old); err != nil {
			return err
		}
		actions, options = old.RecoveryActions, tgChoices(card.Options)
	}
	ask := questionAsk{
		Kind: "operator_decision", Text: ownerCardText(p), AskedBy: ptr("fleet"), ProjectID: deref(p.ProjectID), DirectToOwner: true,
		Data: jsonBytes(workStallDecision{ProblemID: p.ID, Problem: problemCode(p.Seq), Escalation: "only-you", OwnerDeadline: true, RecoveryActions: actions}),
	}
	if len(options) > 0 {
		ask.Options = jsonBytes(options)
	}
	_, err = createProblemDecision(q, p, ask, owner)
	return err
}

// recoveryControlsText is the controls sentence of a recovery Problem's text. It is evaluated for the Problems duty at
// the time the Problem was written, so an owner card leaves it out: its options are the owner's controls.
var recoveryControlsText = regexp.MustCompile(` Eligible controls: [^.]*\.`)

// ownerDeadlineCard: the question is Fleet's own 30-minute owner card. Its data says so from the start (migration
// 20261223T0547Z_owner_deadline_card marked the cards asked before). A question that an agent or a person asked has no
// mark, nor has one that took such a card over in place in an older version (asked_by fleet, holds_work true).
func ownerDeadlineCard(card db.Question) bool {
	var d workStallDecision
	return lenientDecode(card.Data, &d) == nil && d.OwnerDeadline
}

// askedByOthers: an agent or a person asked the question. Older versions kept Fleet as the asker of one that took Fleet's
// informational card over in place; holding work under "only you" tells it apart.
func askedByOthers(row db.Question) bool {
	return deref(row.AskedBy) != "fleet" || row.HoldsWork && jsonPathString(row.Data, "escalation") == "only-you"
}

// openProblemQuestions: every open question about the Problem, by its cause, its link or its recorded Problem.
func openProblemQuestions(q *Request, p db.Problem) ([]db.Question, error) {
	rows, err := q.db().ProblemOpenQuestions(q.ctx(), db.ProblemOpenQuestionsParams{ProblemID: p.ID, QuestionID: p.QuestionID})
	if err != nil || p.Cause == "" {
		return rows, err
	}
	row, err := q.db().QuestionOpenByCause(q.ctx(), p.Cause)
	if errors.Is(err, pgx.ErrNoRows) {
		return rows, nil
	}
	if err == nil && !slices.ContainsFunc(rows, func(r db.Question) bool { return r.ID == row.ID }) {
		rows = append(rows, row)
	}
	return rows, err
}

// linkOpenProblemQuestion makes an open question other than Fleet's own card the open decision of the Problem and leaves
// it unchanged; a card beside it ends. With holding, only a question that holds work counts: it stops the ladder, while
// an informational one only takes the place of the owner card.
func linkOpenProblemQuestion(q *Request, p db.Problem, holding bool) (bool, error) {
	rows, err := openProblemQuestions(q, p)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if ownerDeadlineCard(row) {
			continue
		}
		if holding {
			if holds, err := q.db().ProblemQuestionBlocksRecovery(q.ctx(), row.ID); err != nil {
				return false, err
			} else if !holds {
				continue
			}
		}
		if err := withdrawReplacedCards(q, p, rows); err != nil {
			return false, err
		}
		_, err := ensureProblemEscalationLink(q, p, row.ID)
		return err == nil, err
	}
	return false, nil
}

// withdrawReplacedCards ends Fleet's own 30-minute cards among rows: another question takes their place.
func withdrawReplacedCards(q *Request, p db.Problem, rows []db.Question) error {
	for _, row := range rows {
		if ownerDeadlineCard(row) {
			if err := withdrawLifecycleDecisionWithKind(q, row.ID, p.ProjectID, supersededSameCauseReason, replacedWithdrawal); err != nil {
				return err
			}
		}
	}
	return nil
}

func ownerCardText(p db.Problem) string {
	return fmt.Sprintf("%s. No Problems duty or project PM bot could take it. %s (%s, %s)", problemOwnerDeadlineReason(p),
		cutRunes(recoveryControlsText.ReplaceAllString(p.Text, ""), 1200), problemCode(p.Seq), escalationWords("only-you"))
}

// ownerCardRecovery: the recovery actions of a task recovery Problem that the owner may apply now, with the answer that
// applies each one (answerOwnerCard). Completion is offered only with a recorded evidence gap: without one it needs a
// reason in the person's own words (problem_recover).
func ownerCardRecovery(q *Request, p db.Problem, owner string) (actions, options []string, err error) {
	reader := *q
	reader.person, reader.agent = q.peopleSnapshot().person(owner), ""
	if allowed, err := recoveryOperatorAllowed(&reader, p, false); err != nil || !allowed {
		return nil, nil, err
	}
	var refusal *HTTPError
	t, latest, kind, err := recoveryTarget(&reader, p, false)
	if errors.As(err, &refusal) && refusal.Code < 500 || err == nil && isClosedChangeProblem(p, kind) {
		return nil, nil, nil // a closed change has its own decision
	}
	if err != nil {
		return nil, nil, err
	}
	operatorRetry, err := recoveryOperatorRetry(&reader, true, t, false)
	if err != nil {
		return nil, nil, err
	}
	cache := &recoveryReadinessCache{}
	evaluated, err := evaluateRecoveryActions(&reader, p, t, latest, kind, []string{"retry", "offer", "complete_with_gap"}, true, operatorRetry, "", "", cache)
	if err != nil {
		return nil, nil, err
	}
	lang := "en"
	tp, err := q.db().TelegramPersonGet(q.ctx(), owner)
	if err == nil {
		lang = tp.Language
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, err
	}
	for _, action := range recoveryActionsEligible(evaluated) {
		if action == "complete_with_gap" {
			if plan, err := planRecoveryDeliveredGapFor(&reader, t, cache); err != nil {
				return nil, nil, err
			} else if plan.gap == "" {
				continue
			}
		}
		actions, options = append(actions, action), append(options, say(lang, "owner_card_"+action, ""))
	}
	return actions, options, nil
}

// refreshOwnerCard compares an open owner card with the Problem's text and the actions the owner may apply now. An action
// that the card does not offer replaces it; one that is no longer possible stays on it, and questionEligibility refuses it.
// A card without options gets them in place.
func refreshOwnerCard(q *Request, p db.Problem) error {
	card, err := linkedRecoveryQuestion(q, p)
	if err != nil || card.ID == "" || !ownerDeadlineCard(card) {
		return err
	}
	var old workStallDecision
	if err := lenientDecode(card.Data, &old); err != nil {
		return err
	}
	actions, options, err := ownerCardRecovery(q, p, ownerEmail(q))
	if err != nil {
		return err
	}
	added := slices.ContainsFunc(actions, func(action string) bool { return !slices.Contains(old.RecoveryActions, action) })
	text := ownerCardText(p)
	if !added && text == card.Text {
		return nil
	}
	if added && len(tgChoices(card.Options)) > 0 {
		if err := withdrawLifecycleDecision(q, card.ID, p.ProjectID, "The recovery actions of "+problemCode(p.Seq)+" changed"); err != nil {
			return err
		}
		if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, ClearQuestion: true}); err != nil {
			return err
		}
		if p, err = q.db().ProblemGet(q.ctx(), p.ID); err != nil {
			return err
		}
		return askProblemOwnerDeadline(q, p)
	}
	data, err := recordMap(card.Data)
	if err != nil {
		return err
	}
	update := db.QuestionUpdateInPlaceParams{ID: card.ID, Text: text}
	if added {
		data["recoveryActions"], update.Options = jsonBytes(actions), jsonBytes(options)
	}
	update.Data = jsonBytes(data)
	return q.db().QuestionUpdateInPlace(q.ctx(), update)
}

// blockedOwnerCardAnswers: the options of an owner card that this person cannot apply now.
func blockedOwnerCardAnswers(q *Request, row db.Question, d workStallDecision) ([]string, error) {
	p, err := q.db().ProblemGet(q.ctx(), d.ProblemID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var actions []string
	if err == nil && p.State == "open" && deref(p.QuestionID) == row.ID && q.person != nil {
		if actions, _, err = ownerCardRecovery(q, p, q.person.Email); err != nil {
			return nil, err
		}
	}
	var blocked []string
	for _, answer := range tgChoices(row.Options) {
		if action := ownerCardAction(row, d, answer); action != "" && !slices.Contains(actions, action) {
			blocked = append(blocked, answer)
		}
	}
	return blocked, nil
}

// answerOwnerCard applies the recovery action of the chosen option as the person who answered. problem_recover rechecks
// the authority and the action under its locks; a refusal leaves the card open.
func answerOwnerCard(q *Request, row db.Question, d workStallDecision, answer string) error {
	action := ownerCardAction(row, d, answer)
	if action == "" {
		return nil
	}
	_, err := problemRecoverOp(q, &contract.ProblemRecoverRequest{Id: d.ProblemID, Action: action,
		Reason: fmt.Sprintf("%s chose “%s” in %s.", actor(q, "Fleet"), answer, firstString(deref(row.Code), row.ID))})
	return err
}

// ownerCardAction: the action of a chosen option, "" for an answer in the owner's own words and for any other card.
func ownerCardAction(row db.Question, d workStallDecision, answer string) string {
	if i := slices.Index(tgChoices(row.Options), answer); i >= 0 && i < len(d.RecoveryActions) {
		return d.RecoveryActions[i]
	}
	return ""
}

func init() {
	for name, words := range map[string][2]string{
		"owner_card_retry":             {"Retry task", "Повторить запуск"},
		"owner_card_offer":             {"Offer the result for acceptance", "Предложить результат к приёмке"},
		"owner_card_complete_with_gap": {"Complete with the recorded gap", "Завершить с записанным пробелом в проверке"},
	} {
		telegramWords["en"][name], telegramWords["ru"][name] = words[0], words[1]
	}
}

// takeLimitBudget spends one deadline hand-off of this pass; false when the
// pass cap is spent (the row waits for the next pass).
func takeLimitBudget(q *Request) bool {
	if q.limitBudget == nil {
		return true
	}
	if *q.limitBudget <= 0 {
		return false
	}
	*q.limitBudget--
	return true
}

// limitClockStart: a deadline clock never starts before this coordinator did.
func limitClockStart(progress time.Time) time.Time {
	if progress.Before(coordinatorStart) {
		return coordinatorStart
	}
	return progress
}

// answeredDeadlineCardHolds: the Problem's owner card is answered and its link stands, so the deadline does not ask
// again. The answer to a question of an agent or a person does not hold: whoever asked acts on it, and the rule applies
// again if nobody does. Only evidence after the answer (the phase or note moved) or an actor that appeared, was unpaused or gained
// its role after it ends the hold; losing a bot never does. Every comparison is a timestamp against answered_at.
func answeredDeadlineCardHolds(q *Request, p db.Problem) (bool, error) {
	duty, err := newProblemOwner(q, deref(p.ProjectID))
	if err != nil {
		return false, err
	}
	pms := []string{}
	// The ladder reaches PM bots only for a project Problem that is not task recovery (nextProblemActor).
	if p.ProjectID != nil && p.Source != "task-recovery" {
		if pms, err = q.db().ProjectPMBots(q.ctx(), *p.ProjectID); err != nil {
			return false, err
		}
	}
	held, err := q.db().ProblemAnsweredCardHolds(q.ctx(), db.ProblemAnsweredCardHoldsParams{ID: p.ID, Pms: pms, Duty: deref(duty)})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return held, err
}
