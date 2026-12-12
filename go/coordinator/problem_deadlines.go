package main

import (
	"errors"
	"fmt"
	"log"
	"time"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	// problemOwnerLimit: how long an open Problem may sit with nobody able to act
	// on it before the next actor takes it (state deadlines, Problem owner).
	problemOwnerLimit = 30 * time.Minute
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
func assignDueProblemOwners(q *Request, now time.Time) error {
	due, err := q.db().ProblemsOwnerDue(q.ctx(), db.ProblemsOwnerDueParams{
		Before: tstz(now.Add(-problemOwnerLimit)), Started: tstz(coordinatorStart), Lim: limitPassCap,
	})
	if err != nil {
		return err
	}
	woke := false
	for _, p := range due {
		var assigned bool
		err := withSavepoint(q, func(q *Request) (err error) {
			assigned, err = handOffDueProblem(q, p)
			return err
		})
		if err != nil {
			log.Printf("problem owner deadline %s: %v", problemCode(p.Seq), err)
			if err := q.db().ProblemMarkOwnerDeadline(q.ctx(), db.ProblemMarkOwnerDeadlineParams{ID: p.ID, Rung: "failed"}); err != nil {
				return err
			}
		}
		woke = woke || assigned
	}
	if woke && q.app != nil {
		afterCommit(q, q.app.wakeBots)
	}
	return nil
}

func handOffDueProblem(q *Request, p db.Problem) (bool, error) {
	bot, rung, err := nextProblemActor(q, p)
	if err != nil {
		return false, err
	}
	if bot == "" {
		rung = "owner"
		if err := askProblemOwnerDeadline(q, p); err != nil {
			return false, err
		}
	}
	if err := q.db().ProblemMarkOwnerDeadline(q.ctx(), db.ProblemMarkOwnerDeadlineParams{ID: p.ID, Rung: rung}); err != nil {
		return false, err
	}
	if bot == "" {
		return false, nil
	}
	n, err := q.db().ProblemAssignDueOwner(q.ctx(), db.ProblemAssignDueOwnerParams{ID: p.ID, Bot: bot})
	if err != nil || n == 0 {
		return false, err
	}
	return true, audit(q, "problem:"+p.ID, "owner-deadline", nil, rung+":"+bot,
		auditExtra{ProjectID: p.ProjectID, Reason: problemOwnerDeadlineReason(p)})
}

// nextProblemActor: the Problems duty bot of the project (or the system duty),
// else the project's PM bot; "" when no bot can act on it. A task recovery
// Problem acts only through a duty bot (checkRecoveryDuty), so it skips the
// PM rung and goes to the owner.
func nextProblemActor(q *Request, p db.Problem) (string, string, error) {
	projectID := deref(p.ProjectID)
	duty, err := newProblemOwner(q, projectID)
	if err != nil || duty != nil {
		return deref(duty), "duty", err
	}
	if projectID == "" || p.Source == "task-recovery" {
		return "", "", nil
	}
	bot, err := q.db().ProjectPMBot(q.ctx(), projectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	return bot, "pm-bot", err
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
	text := fmt.Sprintf("%s. No bot holds the Problems duty or is the project's PM. %s (%s, %s)",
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
