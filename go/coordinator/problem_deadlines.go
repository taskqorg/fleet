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
// limit, never failing the pass.
func assignDueProblemOwners(ctx context.Context, a *App, now time.Time) error {
	for range limitPassCap {
		var handled bool
		// Each hand-off can take its own bot conversation and session locks.
		err := a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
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
				return handOffDueProblem(q, p)
			}); err != nil {
				log.Printf("problem owner deadline %s: %v", problemCode(p.Seq), err)
				return q.db().ProblemMarkOwnerDeadline(q.ctx(), db.ProblemMarkOwnerDeadlineParams{ID: p.ID, Rung: "failed"})
			}
			return nil
		})
		if err != nil || !handled {
			return err
		}
	}
	return nil
}

func handOffDueProblem(q *Request, p db.Problem) error {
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
	var bot, rung string
	var err error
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

// replacedWithdrawal marks an owner card whose place a question of an agent or a person took. That question is new to the
// owner, so it is announced although the card was.
const replacedWithdrawal = "replaced"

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
		Kind: "operator_decision", Text: ownerCardText(p), AskedBy: ptr("fleet"), ProjectID: deref(p.ProjectID),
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

// problemHold identifies the sender of the hand-up or the actor who took the Problem, with the signature of the act. Who
// may read the name is decided by the stored login and by whom the act was for; the name decides nothing.
func problemHold(q *Request, p db.Problem, owners map[string]db.ProblemOwnerInfoRow) *contract.ProblemHold {
	if p.State != "open" || p.HeldAt == nil {
		return nil
	}
	by, since := deref(p.HeldBy), *p.HeldAt
	privileged := problemUnscoped(q)
	if id, ok := strings.CutPrefix(by, "bot:"); ok {
		if sender, visible := problemOwnerInfo(q, id, owners); visible {
			by = sender.Name
		} else {
			by = ""
		}
	} else if by != "fleet" {
		act, err := q.db().ProblemHoldAct(q.ctx(), "problem:"+problemCode(p.Seq))
		at := 0.0
		if err == nil {
			at = float64(act.At.UnixMilli())
			if deref(p.HeldNeed) != "" { // held_at is then the time of the hand-up or of a reopening
				since = act.At
			}
		}
		own := by == actor(q, "") || err == nil && q.person != nil && q.agent == "" && act.Person == q.person.Email
		if s, err := signedAs(q, firstString(act.Actor, by), at); err != nil || s == nil || by == "" || !privileged && !own && !problemHubFullReader(q) {
			by = ""
		} else {
			by = s.Text
		}
	} else {
		by = "Fleet"
	}
	at := since.UTC().Format(time.RFC3339)
	action := "Taken"
	if problemTaken(p) == nil {
		action = "Handed up"
	}
	reason := action
	if by != "" {
		reason += " by " + by
	}
	reason += " at " + at
	if privileged && deref(p.HeldNeed) != "" {
		reason += ": " + *p.HeldNeed
	} else {
		reason += "."
	}
	return &contract.ProblemHold{By: by, Since: at, Reason: reason}
}

// problemHubFullReader: a Hub read runs with a copy of the person narrowed to one project (scopedPerson). Who may read a
// holder's name there is decided by the person's own record, as on the site; no record means no.
func problemHubFullReader(q *Request) bool {
	if q.hubProject == "" || q.person == nil {
		return false
	}
	person := q.peopleSnapshot().person(q.person.Email)
	return person != nil && fullAccess(person)
}

// problemWaiting: why and since when a Problem of the waiting list has no bot, and the operations that work now for the
// caller. The recovery actions come from the check of problem_get.
func problemWaiting(q *Request, listed db.ProblemsListRow, row contract.ProblemRow, owner db.ProblemOwnerInfoRow) (*contract.ProblemWaiting, error) {
	p := listed.Problem
	out := &contract.ProblemWaiting{Since: listed.WaitingSince.Time.UTC().Format(time.RFC3339), Reason: "No bot owns it.", Actions: []string{}}
	if row.Held != nil {
		out.Reason = row.Held.Reason
		if listed.WaitEnded != "" {
			out.Reason = strings.TrimSuffix(out.Reason, ".") + ". What it waited for has ended"
			if problemUnscoped(q) || problemHubFullReader(q) {
				out.Reason += ": " + listed.WaitEnded
			}
			out.Reason += "."
		}
	} else if p.OwnerBotID != nil {
		name := firstString(deref(row.OwnerName), "assigned to this Problem")
		switch {
		case row.OwnerPaused != nil:
			out.Reason = "Its owner bot " + name + " is paused or deleted."
		case owner.WakesFailing:
			out.Reason = "Three runs of its owner bot " + name + " in a row failed."
			if row.OwnerBotId != nil {
				out.Reason += " Close the Problem " + fmt.Sprintf(dutyCause, *row.OwnerBotId) + " after the repair: that wakes the bot."
			}
		case jsonPathString(p.Data, "affectedBotId") == *p.OwnerBotID:
			out.Reason = "It is about its own owner bot " + name + "."
		case listed.PausedTask != "":
			out.Reason = "It rests at a paused task: continue or cancel the task, or close the Problem."
			if problemUnscoped(q) {
				out.Reason = "It rests at the paused task " + listed.PausedTask + ": continue or cancel the task, or close the Problem."
			}
		case listed.LostRun != "":
			out.Reason = "It waits for a run that is lost or has not started: settle the run, or change work."
			if problemUnscoped(q) {
				out.Reason = "It waits for the run " + listed.LostRun + ", which is lost or has not started: settle the run, or change work."
			}
		default:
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
	if q.hubProject == "" && row.OwnerPaused != nil && owner.Paused && botDirects(q, contract.BotRecord{Director: owner.Director}) == nil {
		out.Actions = append(out.Actions, "bot_pause paused=false")
	}
	if row.Responsibility != nil && row.Responsibility.CanUpdate {
		out.Actions = append(out.Actions, "problem_update")
		if q.hubProject == "" { // the hub has no problem_escalate
			out.Actions = append(out.Actions, "problem_escalate")
		}
		if p.HeldAt != nil {
			out.Actions = append(out.Actions, "problem_update giveBack=true")
		}
	}
	return out, nil
}

const unwatchedCause = "fleet:unwatched"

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
