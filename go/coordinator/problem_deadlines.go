package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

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
// failed row is skipped for one limit, never failing the pass.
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
	bot, rung, err := nextProblemActor(q, p)
	if err != nil {
		return err
	}
	if bot == "" {
		rung = "owner"
		if err := askProblemOwnerDeadline(q, p); err != nil {
			return err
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
// by its cause. It never reuses another open question of the task.
func askProblemOwnerDeadline(q *Request, p db.Problem) error {
	owner := ownerEmail(q)
	if owner == "" {
		return errors.New("the Fleet owner is unavailable")
	}
	code := problemCode(p.Seq)
	data := workStallDecision{ProblemID: p.ID, Problem: code, Escalation: "only-you"}
	text := fmt.Sprintf("%s. No Problems duty or project PM bot could take it. %s (%s, %s)",
		problemOwnerDeadlineReason(p), cutRunes(p.Text, 1200), code, escalationWords("only-you"))
	_, err := createProblemDecision(q, p, questionAsk{
		Kind: "operator_decision", Text: text, AskedBy: ptr("fleet"),
		ProjectID: deref(p.ProjectID), Data: jsonBytes(data), DirectToOwner: true,
	}, owner)
	return err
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
// again. Only evidence after the answer (the phase moved) or an actor that appeared or was unpaused after it ends the
// hold; losing a bot never does. Every comparison is a timestamp against the card's answered_at.
func answeredDeadlineCardHolds(q *Request, p db.Problem) (bool, error) {
	actors := []string{}
	duty, err := newProblemOwner(q, deref(p.ProjectID))
	if err != nil {
		return false, err
	}
	if duty != nil {
		actors = append(actors, *duty)
	}
	// The ladder reaches PM bots only for a project Problem that is not task recovery (nextProblemActor).
	if p.ProjectID != nil && p.Source != "task-recovery" {
		pms, err := q.db().ProjectPMBots(q.ctx(), *p.ProjectID)
		if err != nil {
			return false, err
		}
		actors = append(actors, pms...)
	}
	held, err := q.db().ProblemAnsweredCardHolds(q.ctx(), db.ProblemAnsweredCardHoldsParams{ID: p.ID, Actors: actors})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return held, err
}
