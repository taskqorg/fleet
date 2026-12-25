// The outcome of the Problems a bot run was given (docs/designs/fleet-system-management.md, "Outcome").
package main

import (
	"encoding/json"
	"errors"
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
	wakeIdle         = "idle"             // nothing wakes, holds or delays it and it waits for nothing
	wakeRunEnded     = "run-ended"        // the run that its work names has ended
)

// botNoOperations is the registered cause (contracts/vocabulary.json) of a bot run that started without the Fleet
// operations its profile requires. Such a run is a failed wake whatever its harness reports.
const botNoOperations = "bot-no-operations"

// runOperations: 'present', 'missing' or ” (no start record says), from run_had_operations.
func runOperations(q *Request, executionID string) (string, error) {
	return unscoped(q, func() (string, error) { return q.db().RunOperations(q.ctx(), executionID) })
}

// giveBackBrokenRunHolds returns to the bot what the outcome rule handed up only because of runs without operations.
func giveBackBrokenRunHolds(q *Request, bot, executionID string) error {
	content := make([]string, 0, len(contentFailures))
	for _, f := range contentFailures {
		content = append(content, f+"%")
	}
	rows, err := q.db().ProblemsHeldByBrokenRuns(q.ctx(), db.ProblemsHeldByBrokenRunsParams{Bot: bot, Content: content})
	if err != nil {
		return err
	}
	for _, p := range rows {
		if _, err := q.db().ProblemGiveBack(q.ctx(), p.ID); err != nil {
			return err
		}
		if err := audit(q, "problem:"+problemCode(p.Seq), "holder", "coordinator", nil, auditExtra{ProjectID: p.ProjectID,
			Reason: "A run it was handed up for had no Fleet operations; run " + executionID + " has them again."}); err != nil {
			return err
		}
	}
	return nil
}

// settleRunProblems returns to the bot's pending list every Problem and question that an ended run left without an outcome. After
// the bot's second run that looked at it for nothing, whatever came between the two, the coordinator gets it. A run that
// failed for a reason outside its Problems is counted for the bot instead (BotWakeEnded), and so is every run without its
// Fleet operations, also one that was given no Problem.
func settleRunProblems(q *Request, e *agentExecution) error {
	run, err := q.db().ExecutionByID(q.ctx(), e.ID)
	if err != nil || e.unconfirmed() && deref(run.Problem) != "unknown:abandoned" {
		return err // the host may still report how the run ended
	}
	operations, err := runOperations(q, e.ID)
	if err != nil {
		return err
	}
	raw, err := q.db().RunProblemsSettle(q.ctx(), db.RunProblemsSettleParams{ExecutionID: e.ID, Recorded: operations != ""})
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
	bot, missing := e.BotContext.BotID, operations == "missing"
	if missing { // the registered cause replaces whatever the harness reported
		run.Problem = ptr(botNoOperations + ": the run on " + deref(run.HostID) + " started without its Fleet operations")
		if err := q.db().RunProblemSet(q.ctx(), db.RunProblemSetParams{ID: e.ID, Problem: run.Problem}); err != nil {
			return err
		}
	}
	looked := !missing && runLookedAtProblems(e.State, deref(run.Problem))
	// A run that was no wake (given is nil) counts only for what its start records show.
	if missing || given != nil && (looked || e.State == "failed") || looked && operations == "present" {
		if err := q.db().BotWakeEnded(q.ctx(), db.BotWakeEndedParams{ID: bot, Failed: !looked}); err != nil {
			return err
		}
	}
	if looked {
		if err := q.db().RunQuestionsSettle(q.ctx(), db.RunQuestionsSettleParams{Bot: bot, ExecutionID: e.ID}); err != nil {
			return err
		}
	}
	rows, err := q.db().RunProblemsWithoutOutcome(q.ctx(), e.ID)
	if err != nil {
		return err
	}
	without := make([]string, 0, len(rows))
	for _, p := range rows {
		without = append(without, p.ID)
	}
	if err := q.db().RunProblemsRelease(q.ctx(), db.RunProblemsReleaseParams{ExecutionID: e.ID, WithoutOutcome: without}); err != nil {
		return err
	}
	why := "The run ended without an outcome."
	if e.State != "succeeded" || missing {
		why = "The run " + e.State + ": " + firstString(deref(run.Problem), "no reason recorded")
	}
	for _, p := range rows {
		back, before := db.ProblemReturnParams{ID: p.ID, Reason: wakeReturned}, given[p.ID]
		switch {
		case looked && deref(p.EmptyRunBy) == bot:
			need := "Two runs left no outcome. " + cutRunes(why, 300)
			if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Phase: ptr("stuck")}); err != nil {
				return err
			}
			if err := holdProblem(q, p.ID, p.Seq, p.ProjectID, "bot:"+bot, need); err != nil {
				return err
			}
			continue
		case looked:
			back.EmptyRunBy = &bot
		case e.State == "cancelled" || before == wakeInterrupted || before == wakeInterrupted2:
			back.Reason = wakeInterrupted2
		default:
			back.Reason = wakeInterrupted
		}
		if err := q.db().ProblemReturn(q.ctx(), back); err != nil {
			return err
		}
		if err := audit(q, "problem:"+problemCode(p.Seq), "returned", "execution:"+e.ID, back.Reason,
			auditExtra{ProjectID: p.ProjectID, Reason: cutRunes(why, 300)}); err != nil {
			return err
		}
	}
	if operations == "present" {
		return giveBackBrokenRunHolds(q, bot, e.ID)
	}
	return nil
}

// holdProblem puts a Problem on the coordinator's list with what is needed; one that is held already stays as it is.
func holdProblem(q *Request, id string, seq int64, project *string, by, need string) error {
	n, err := q.db().ProblemHold(q.ctx(), db.ProblemHoldParams{ID: id, By: by, Need: need})
	if err != nil || n == 0 {
		return err
	}
	return audit(q, "problem:"+problemCode(seq), "holder", nil, "coordinator", auditExtra{ProjectID: project, Reason: need})
}

// problemsRunEnded wakes the Problems whose work names this ended run, and answers their bots (ProblemsRunEnded).
func problemsRunEnded(q *Request, executionID string) ([]string, error) {
	bots, err := unscoped(q, func() ([]string, error) { return q.db().ProblemsRunEnded(q.ctx(), executionID) })
	if err == nil && len(bots) > 0 && q.app != nil {
		afterCommit(q, q.app.wakeBots)
	}
	return bots, err
}

// checkWorkRuns refuses in a bot's work every run that the bot cannot wait for: the Problem would rest without an end.
func checkWorkRuns(q *Request, id string) error {
	runs, err := unscoped(q, func() ([]db.ProblemWorkRunsRow, error) {
		return q.db().ProblemWorkRuns(q.ctx(), db.ProblemWorkRunsParams{ID: id, Caller: strings.TrimPrefix(q.agent, "execution:")})
	})
	if err != nil {
		return err
	}
	for _, r := range runs {
		if !r.Waits {
			return fail(400, "work names "+r.ID+". A Problem waits only for an agent run that you started and that is not over. Name the executionId of such a run, or take this id out: read an ended run with execution_status and put what matters into note.")
		}
	}
	return nil
}

// returnIdleProblems makes every Problem that rests without an end pending again (ProblemsIdle).
func returnIdleProblems(q *Request) (int64, error) {
	rows, err := q.db().ProblemsIdle(q.ctx())
	if err != nil {
		return 0, err
	}
	for _, p := range rows {
		if err := audit(q, "problem:"+problemCode(p.Seq), "returned", nil, wakeIdle, auditExtra{ProjectID: p.ProjectID, Reason: "Nothing was under way for it."}); err != nil {
			return 0, err
		}
	}
	return int64(len(rows)), nil
}

// contentFailures: the model refused what it was given, so the same Problem fails again on every host and account.
var contentFailures = []string{"turn.failed: cyberPolicy", "turn.failed: contextWindowExceeded"}

// runLookedAtProblems: the run says something about its Problems. Every failure that is not known to come from their
// content (a lost host, a used-up limit, a refused sign-in, a restart, a stop) says nothing; three such runs in a row
// raise the Problem about the bot, which the coordinator holds (problemsWatch).
func runLookedAtProblems(state, problem string) bool {
	return state == "succeeded" || state == "failed" && slices.ContainsFunc(contentFailures, func(f string) bool { return strings.HasPrefix(problem, f) })
}
