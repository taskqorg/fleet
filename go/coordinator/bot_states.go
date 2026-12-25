// Automatic turns retain their no-action verdict on the execution when they succeed.
package main

import (
	"fleet/coordinator/db"
)

// settleBotRun records the no-action verdict of a successful automatic turn and wakes
// the bots loop when a bot run ends. The caller holds the execution row.
func settleBotRun(q *Request, executionID string) error {
	if executionID == "" {
		return nil
	}
	e, err := unscoped(q, func() (*agentExecution, error) {
		return executionMaybe(q, executionID)
	})
	if err != nil || e == nil {
		return err
	}
	if e.State == "succeeded" && (e.LaunchTriggerID != "" || e.AutomationSource != "" ||
		(e.BotContext != nil && e.BotContext.Cause != "")) && e.AutomationQuiet == nil &&
		(e.BotContext == nil || e.BotContext.LegacyQuiet == nil) {
		mutated, err := unscoped(q, func() (bool, error) {
			return q.db().BotExecutionMutated(q.ctx(), executionID)
		})
		if err != nil {
			return err
		}
		if _, err := unscoped(q, func() (struct{}, error) {
			return struct{}{}, q.db().BotRunSetQuiet(q.ctx(), db.BotRunSetQuietParams{ID: executionID, Quiet: !mutated})
		}); err != nil {
			return err
		}
	}
	if e.BotContext != nil && e.terminal() && !e.unconfirmed() {
		if err := settleBotAcceptancePass(q, executionID); err != nil {
			return err
		}
	}
	if e.BotContext != nil && e.terminal() {
		if _, err := unscoped(q, func() (struct{}, error) { return struct{}{}, botHostRunEnded(q, e.BotContext.BotID) }); err != nil {
			return err
		}
		if _, err := unscoped(q, func() (struct{}, error) { return struct{}{}, settleRunProblems(q, e) }); err != nil {
			return err
		}
	}
	if e.BotContext != nil && e.terminal() && q.app != nil {
		afterCommit(q, func() { q.app.wakeBots() })
	}
	return nil
}
