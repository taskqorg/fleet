package main

import (
	"context"
	"errors"
	"fmt"
	"log"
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
// actor to the Problems duty bot. Without one it waits on the coordinator's list (problems_list waiting)
// and the owner gets no card (owner decision 2026-12-23), except for a critical
// Problem that a rule knows he must act on (ownerAlert). The expiry grants
// exactly this hand-off; each rung's own controls stay under their usual checks.
// Each attempt is recorded on the Problem and a failed row is skipped for one
// limit, never failing the pass. A task's external takeover keeps its Problem off
// the list (takeoverCoversProblem); an ageing one is read again between two
// transactions, once per task and pass.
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
		// A critical Problem of a paused bot keeps its owner bot, a held one its holder: they only take the owner's card.
		if p.OwnerBotID == nil && p.HeldAt == nil {
			if bot, rung, err = nextProblemActor(q, p); err != nil {
				return err
			}
		}
		if bot == "" {
			rung = "coordinator"
			if linked, err := linkOpenProblemQuestion(q, p, false); err != nil {
				return err
			} else if linked {
				rung = "question"
			} else if ownerAlert(p) != "" {
				rung = "owner"
				if err := askProblemOwnerDeadline(q, p); err != nil {
					return err
				}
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
	if err := q.db().ProblemQuietWake(q.ctx(), []string{p.ID}); err != nil {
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

// replacedWithdrawal marks an owner card whose place a question of an agent or a person took. That question is new to the
// owner, so it is announced although the card was.
const replacedWithdrawal = "replaced"

// takenOverWork is what the writer of a task recovery Problem records for an external takeover: the state of the pull
// request or of the run that the person who took it over solves, and the change it belongs to when the writer knows it.
type takenOverWork struct {
	State  takenOverState
	Change string
}

// takenOverState: a writer that repeats a refusal, or cannot tell what blocks the task, leaves it empty, and the Problem waits on the list.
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
// check of the work-stall cards), so the Problem waits for nobody. The attempt is recorded as rung "takeover" and the Problem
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

// A deadline handoff admits a turn in the Problem conversation even when the
// bot has no batch trigger. The director must be able to act in the target project.
func wakeDeadlineBot(q *Request, p db.Problem, botID string) (bool, error) {
	bot, err := readStallDutyBot(q, botID)
	if err != nil || bot == nil || bot.Paused {
		return false, err
	}
	if failing, err := q.db().BotWakesFailing(q.ctx(), botID); err != nil || failing {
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
			SentBy: "fleet", Source: "problem", Thread: problemSubject(p.ID), FocusedProblem: p.ID,
		})
		return err
	})
	var refusal *HTTPError
	if errors.As(err, &refusal) && refusal.Code < 500 {
		return false, nil
	}
	return admitted, err
}

// nextProblemActor: the unpaused Problems duty bot of the project (or the system duty); "" when it cannot act. PM bots do
// not work on Problems (owner decision 2026-12-23).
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
	return "", "", nil
}

func problemOwnerDeadlineReason(p db.Problem) string {
	return fmt.Sprintf("%s had nobody able to act for %s", problemCode(p.Seq), problemOwnerLimit)
}

// ownerAlert: what a critical Problem tells the owner, in plain words: what happened and what only he can do. Empty for
// every other Problem, which waits on the coordinator's list: also a critical one about a pause that a person chose, or
// one that names nothing for him to do.
func ownerAlert(p db.Problem) string {
	if p.Severity != string(contract.ProblemSeverityCritical) {
		return ""
	}
	what := strings.TrimSpace(p.Text)
	switch {
	case p.Rule == diskCapacityRule:
		return what + " When the disk is full, work on this host stops. Decide what may be deleted there, or pay for more space."
	case p.Cause == postgresBackupCause || strings.HasPrefix(p.Cause, backupRunCausePrefix):
		return what + " Until a copy succeeds, a failure can lose Fleet's newest data. Give access to repair the backup, or decide that Fleet may run without a fresh copy."
	case p.Cause == telemetryDatabaseCause:
		return what + " Until then Fleet's rules see no new measurements. Give access to repair that database."
	case p.Rule == "placement-defect": // critical only when its registered fixer is a person (FixerPerson)
		return what + " It needs a sign-in, a key or an access right that only you can give."
	}
	return ""
}

// askProblemOwnerDeadline asks the owner about a critical Problem that he must act on: one card, linked to the Problem
// by its cause. The caller has linked any other open question about the Problem instead (linkOpenProblemQuestion).
func askProblemOwnerDeadline(q *Request, p db.Problem) error {
	owner := ownerEmail(q)
	if owner == "" {
		return errors.New("the Fleet owner is unavailable")
	}
	_, err := createProblemDecision(q, p, questionAsk{
		Kind: "operator_decision", Text: ownerCardText(p), AskedBy: ptr("fleet"), ProjectID: deref(p.ProjectID), DirectToOwner: true,
		Data: jsonBytes(workStallDecision{ProblemID: p.ID, Problem: problemCode(p.Seq), Escalation: "only-you", OwnerDeadline: true}),
	}, owner)
	return err
}

func ownerCardText(p db.Problem) string {
	return fmt.Sprintf("%s (%s, %s)", cutRunes(ownerAlert(p), 1200), problemCode(p.Seq), escalationWords("only-you"))
}

// ownerDeadlineCard: the question is Fleet's own owner card about a critical Problem. Its data says so from the start (migration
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

// withdrawReplacedCards ends Fleet's own cards among rows: another question takes their place.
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

// problemWaiting: why and since when a Problem of the waiting list has no bot, and the operations that work now for the
// caller. The recovery actions come from the check of problem_get.
func problemWaiting(q *Request, p db.Problem, row contract.ProblemRow) (*contract.ProblemWaiting, error) {
	since, err := q.db().ProblemWaitingSince(q.ctx(), p.ID)
	if err != nil {
		return nil, err
	}
	out := &contract.ProblemWaiting{Since: since.Time.UTC().Format(time.RFC3339), Reason: "No bot owns it.", Actions: []string{}}
	if p.HeldAt != nil {
		by := deref(p.HeldBy)
		if id, ok := strings.CutPrefix(by, "bot:"); ok {
			by = firstString(deref(row.OwnerName), id)
		}
		at := p.HeldAt.UTC().Format(time.RFC3339)
		if out.Reason = "Taken by " + by + " at " + at + "."; deref(p.HeldNeed) != "" {
			out.Reason = "Handed up by " + by + " at " + at + ": " + *p.HeldNeed
		}
	} else if p.OwnerBotID != nil {
		name := firstString(deref(row.OwnerName), *p.OwnerBotID)
		failing, err := q.db().BotWakesFailing(q.ctx(), *p.OwnerBotID)
		if err != nil {
			return nil, err
		}
		switch {
		case row.OwnerPaused != nil:
			out.Reason = "Its owner bot " + name + " is paused or deleted."
		case failing:
			out.Reason = "Three runs of its owner bot " + name + " in a row failed. Close the Problem " + fmt.Sprintf(dutyCause, *p.OwnerBotID) + " after the repair: that wakes the bot."
		case jsonPathString(p.Data, "affectedBotId") == *p.OwnerBotID:
			out.Reason = "It is about its own owner bot " + name + "."
		default:
			paused, err := q.db().ProblemPausedTask(q.ctx(), p.ID)
			if err != nil {
				return nil, err
			}
			if paused != "" {
				out.Reason = "It rests at the paused task " + paused + ": continue or cancel the task, or close the Problem."
				break
			}
			lost, err := q.db().ProblemLostRun(q.ctx(), p.ID)
			if err != nil {
				return nil, err
			}
			if lost != "" {
				out.Reason = "It waits for the run " + lost + ", which is lost or has not started: settle the run, or change work."
				break
			}
			out.Reason = "No trigger wakes its owner bot " + name + " for Problems."
		}
	}
	recovery, err := problemRecovery(q, p, &contract.ProblemGetRequest{})
	var refusal *HTTPError
	if err != nil && !(errors.As(err, &refusal) && refusal.Code < 500) {
		return nil, err
	}
	if err == nil && recovery != nil {
		for _, action := range recovery.Actions {
			if action.Status == "eligible" {
				out.Actions = append(out.Actions, "problem_recover "+string(action.Action))
			}
		}
	}
	if q.hubProject == "" && row.OwnerPaused != nil {
		if bot, err := readBotFull(q, *p.OwnerBotID); err == nil && bot.Paused && botDirects(q, bot.BotRecord) == nil {
			out.Actions = append(out.Actions, "bot_pause paused=false")
		}
	}
	if problemMayAct(q, p) == nil {
		out.Actions = append(out.Actions, "problem_update", "problem_escalate")
		if p.HeldAt != nil {
			out.Actions = append(out.Actions, "problem_update giveBack=true")
		}
	}
	return out, nil
}

const (
	waitingListPage = "problems-waiting" // person_visit.page; a project's part is "problems-waiting:<project>"
	unwatchedCause  = "fleet:unwatched"
)

// recordWaitingListRead keeps that somebody who can act on Problems has read the waiting list to its end. A run inside
// Fleet does not count: the list holds what no bot can do. A read in pages counts from its first page, because what came
// after that page is not on a later one.
func recordWaitingListRead(q *Request, projectID string, first, last bool) {
	if !mayEditProject(q) || strings.HasPrefix(q.agent, "execution:") || projectID == "" && !fullAccess(q.person) ||
		projectID != "" && !mayAccessProjectID(q.person, projectID) {
		return
	}
	suffix := ""
	if projectID != "" {
		suffix = ":" + projectID
	}
	app, email, at := q.app, q.person.Email, time.Now()
	afterCommit(q, func() {
		err := app.store.Write(context.WithoutCancel(q.baseCtx()), nil, nil, func(q *Request) error {
			started := waitingListPage + "-started" + suffix
			if first {
				if _, err := q.db().PersonVisitRecord(q.ctx(), db.PersonVisitRecordParams{Email: email, Page: started, At: tstz(at)}); err != nil {
					return err
				}
			}
			if !last {
				return nil
			}
			begun, err := q.db().PersonVisitGet(q.ctx(), db.PersonVisitGetParams{Email: email, Page: started})
			if errors.Is(err, pgx.ErrNoRows) {
				return nil // a last page without a first one
			}
			if err != nil {
				return err
			}
			_, err = q.db().PersonVisitRecord(q.ctx(), db.PersonVisitRecordParams{Email: email, Page: waitingListPage + suffix, At: tstz(begun)})
			return err
		})
		if err != nil {
			log.Printf("waiting list read: %v", err)
		}
	})
}

func init() {
	for key, words := range map[string][2]string{
		"unwatched": {"Nobody is watching Fleet. Problems and questions that wait for a person or the coordinator: %s. Nobody has read their list for more than 30 minutes, and no bot can work on them now. Start the coordinator's session, or answer that this pause is intended. Then Fleet writes again only when something new waits.",
			"За Fleet никто не следит. Проблем и вопросов, которые ждут человека или координатора: %s. Их список никто не читал больше 30 минут, а боты сейчас заняться ими не могут. Запустите сессию координатора или ответьте, что эта пауза намеренная. Тогда Fleet напишет снова, только когда появится что-то новое."},
		"unwatched_intended": {"The pause is intended", "Пауза намеренная"},
	} {
		telegramWords["en"][key], telegramWords["ru"][key] = words[0], words[1]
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
	held, err := q.db().ProblemAnsweredCardHolds(q.ctx(), db.ProblemAnsweredCardHoldsParams{ID: p.ID, Duty: deref(duty)})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return held, err
}
