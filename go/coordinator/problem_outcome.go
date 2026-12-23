// The outcome of the Problems a bot run was given (docs/designs/fleet-system-management.md, "Outcome").
package main

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// Why a Problem without an outcome is pending again.
const (
	wakeReturned     = "returned"         // a run looked at it and left no outcome
	wakeInterrupted  = "interrupted"      // the run failed for a reason outside the Problem
	wakeInterrupted2 = "interrupted-wait" // again, or somebody stopped the run: the next try waits
)

// settleRunProblems returns to the bot's pending list every Problem that an ended run left without an outcome. After
// the second run in a row that looked at it for nothing, the bot does not get it again: the coordinator does.
func settleRunProblems(q *Request, e *agentExecution) error {
	run, err := q.db().ExecutionByID(q.ctx(), e.ID)
	if err != nil || e.unconfirmed() && deref(run.Problem) != "unknown:abandoned" {
		return err // the host may still report how the run ended
	}
	raw, err := q.db().RunProblemsSettle(q.ctx(), e.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var given map[string]string
	if err := json.Unmarshal(raw, &given); err != nil {
		return err
	}
	rows, err := q.db().ProblemsWithoutOutcome(q.ctx(), slices.Sorted(maps.Keys(given)))
	if err != nil {
		return err
	}
	looked := runLookedAtProblems(e.State, deref(run.Problem))
	why := "The run ended without an outcome."
	if e.State != "succeeded" {
		why = "The run " + e.State + ": " + firstString(deref(run.Problem), "no reason recorded")
	}
	for _, p := range rows {
		if waits, err := problemWorkOpenTask(q, p.Work); err != nil {
			return err
		} else if waits {
			continue
		}
		reason, before := wakeReturned, given[p.ID]
		switch {
		case looked && before == wakeReturned:
			need := "Two runs in a row left no outcome. " + cutRunes(why, 300)
			if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Phase: ptr("stuck")}); err != nil {
				return err
			}
			if _, err := q.db().ProblemHold(q.ctx(), db.ProblemHoldParams{ID: p.ID, By: "bot:" + e.BotContext.BotID,
				Need: need}); err != nil {
				return err
			}
			if err := audit(q, "problem:"+problemCode(p.Seq), "holder", nil, "coordinator", auditExtra{ProjectID: p.ProjectID, Reason: need}); err != nil {
				return err
			}
			continue
		case !looked && (e.State == "cancelled" || before == wakeInterrupted || before == wakeInterrupted2):
			reason = wakeInterrupted2
		case !looked:
			reason = wakeInterrupted
		}
		if err := q.db().ProblemReturn(q.ctx(), db.ProblemReturnParams{ID: p.ID, Reason: reason}); err != nil {
			return err
		}
		if err := audit(q, "problem:"+problemCode(p.Seq), "returned", "execution:"+e.ID, reason,
			auditExtra{ProjectID: p.ProjectID, Reason: cutRunes(why, 300)}); err != nil {
			return err
		}
	}
	return nil
}

// contentFailures: the model refused what it was given, so the same Problem fails again on every host and account.
var contentFailures = []string{"turn.failed: cyberPolicy", "turn.failed: contextWindowExceeded"}

// runLookedAtProblems: the run says something about its Problems. Every failure that is not known to come from their
// content (a lost host, a used-up limit, a refused sign-in, a restart, a stop) says nothing; three failed wakes in a row
// raise the bot's own duty Problem.
func runLookedAtProblems(state, problem string) bool {
	return state == "succeeded" || state == "failed" && slices.ContainsFunc(contentFailures, func(f string) bool { return strings.HasPrefix(problem, f) })
}
