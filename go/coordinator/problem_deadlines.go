package main

import (
	"errors"
	"fmt"
	"time"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// problemOwnerLimit: how long an open Problem may sit with nobody able to act
// on it before the next actor takes it (state deadlines, Problem owner).
const problemOwnerLimit = 30 * time.Minute

// assignDueProblemOwners gives every Problem past problemOwnerLimit without an
// actor the next rung of its chain: the Problems duty bot, then the project's
// own bot, then an owner card. The expiry grants exactly this hand-off; each
// rung's own controls (problem_update, problem_escalate, the card's answer)
// stay under their usual checks.
func assignDueProblemOwners(q *Request, now time.Time) error {
	due, err := q.db().ProblemsOwnerDue(q.ctx(), tstz(now.Add(-problemOwnerLimit)))
	if err != nil {
		return err
	}
	woke := false
	for _, p := range due {
		bot, rung, err := nextProblemActor(q, deref(p.ProjectID))
		if err != nil {
			return err
		}
		if bot != "" {
			n, err := q.db().ProblemAssignDueOwner(q.ctx(), db.ProblemAssignDueOwnerParams{ID: p.ID, Bot: bot})
			if err != nil {
				return err
			}
			if n == 0 {
				continue
			}
			woke = true
			if err := audit(q, "problem:"+p.ID, "owner-deadline", nil, rung+":"+bot,
				auditExtra{ProjectID: p.ProjectID, Reason: problemOwnerDeadlineReason(p)}); err != nil {
				return err
			}
			continue
		}
		if err := askProblemOwnerDeadline(q, p); err != nil {
			return err
		}
	}
	if woke && q.app != nil {
		afterCommit(q, q.app.wakeBots)
	}
	return nil
}

// nextProblemActor: the Problems duty bot of the project (or the system duty),
// else the project's own bot; "" when no bot can take it.
func nextProblemActor(q *Request, projectID string) (string, string, error) {
	duty, err := newProblemOwner(q, projectID)
	if err != nil || duty != nil {
		return deref(duty), "duty", err
	}
	if projectID == "" {
		return "", "", nil
	}
	bot, err := q.db().ProjectFirstActiveBot(q.ctx(), projectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	return bot, "project-bot", err
}

func problemOwnerDeadlineReason(p db.Problem) string {
	return fmt.Sprintf("%s had nobody able to act for %s", problemCode(p.Seq), problemOwnerLimit)
}

// askProblemOwnerDeadline: the last rung, one owner card per Problem cause.
func askProblemOwnerDeadline(q *Request, p db.Problem) error {
	owner := ownerEmail(q)
	if owner == "" {
		return nil
	}
	code := problemCode(p.Seq)
	data := workStallDecision{ProblemID: p.ID, Problem: code, Escalation: "only-you"}
	text := fmt.Sprintf("%s. No bot holds the Problems duty or belongs to its project. %s (%s, %s)",
		problemOwnerDeadlineReason(p), cutRunes(p.Text, 1200), code, escalationWords("only-you"))
	task, err := q.db().ProblemLinkedTask(q.ctx(), p.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	_, err = askProblemDecision(q, p, questionAsk{
		Kind: "operator_decision", Text: text, AskedBy: ptr("fleet"), TaskID: task.ID,
		ProjectID: firstString(deref(p.ProjectID), deref(task.ProjectID)), Data: jsonBytes(data), DirectToOwner: true,
	}, owner)
	return err
}
