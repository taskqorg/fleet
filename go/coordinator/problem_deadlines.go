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
			var wakeDuty bool
			if err := withSavepoint(q, func(q *Request) (err error) {
				wakeDuty, err = handOffDueProblem(q, p)
				return err
			}); err != nil {
				log.Printf("problem owner deadline %s: %v", problemCode(p.Seq), err)
				return q.db().ProblemMarkOwnerDeadline(q.ctx(), db.ProblemMarkOwnerDeadlineParams{ID: p.ID, Rung: "failed"})
			}
			if wakeDuty {
				afterCommit(q, a.wakeBots)
			}
			return nil
		})
		if err != nil || !handled {
			return err
		}
	}
	return nil
}

func handOffDueProblem(q *Request, p db.Problem) (bool, error) {
	bot, rung, err := nextProblemActor(q, p)
	if err != nil {
		return false, err
	}
	if rung == "pm-bot" {
		admitted, err := wakeDeadlinePM(q, p, bot)
		if err != nil {
			return false, err
		}
		if !admitted {
			bot = ""
		}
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
	if rung == "pm-bot" {
		if err := q.db().ProblemQuietWake(q.ctx(), db.ProblemQuietWakeParams{Ids: []string{p.ID}, StuckWakes: problemStuckWakes}); err != nil {
			return false, err
		}
	}
	return rung == "duty", audit(q, "problem:"+p.ID, "owner-deadline", nil, rung+":"+bot,
		auditExtra{ProjectID: p.ProjectID, Reason: problemOwnerDeadlineReason(p)})
}

// The PM may have no Problems trigger. Queue a turn in its Problem conversation.
func wakeDeadlinePM(q *Request, p db.Problem, botID string) (bool, error) {
	bot, err := readStallDutyBot(q, botID)
	if err != nil || bot == nil || bot.Paused {
		return false, err
	}
	_, _, admitted, err := admitBotWake(q, bot, botWakeReq{
		Cause: "owner-deadline", DedupKey: fmt.Sprintf("owner-deadline:%s:%d", p.ID, p.Reopened),
		Text:   problemOwnerDeadlineReason(p) + ". Use problem_get to read the evidence, then problem_update or problem_escalate.",
		SentBy: "fleet", Source: "problem", Thread: problemSubject(p.ID),
	})
	return admitted, err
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
