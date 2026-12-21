package main

import (
	"context"
	"fmt"
	"time"

	"fleet/coordinator/db"
)

type workStallBranch string

const (
	workStallSignalBranch  workStallBranch = "signal"
	workStallSystemBranch  workStallBranch = "system"
	workStallAdvanceBranch workStallBranch = "advance"
)

type workStallBranchKey struct{}
type workStallHoldKey struct{}

func withWorkStallBranch(ctx context.Context, branch workStallBranch) context.Context {
	return context.WithValue(ctx, workStallBranchKey{}, branch)
}

func workStallBranchFrom(ctx context.Context) workStallBranch {
	branch, _ := ctx.Value(workStallBranchKey{}).(workStallBranch)
	return branch
}

type workStallHold struct {
	branch           workStallBranch
	signalReads      int
	signalRead       time.Duration
	otherWork        time.Duration
	settlement       time.Duration
	globalToDispatch time.Duration
	complete         bool
}

func workStallHoldFrom(ctx context.Context) (workStallHold, bool) {
	hold, ok := ctx.Value(workStallHoldKey{}).(workStallHold)
	return hold, ok
}

func measureWorkStallHold(branch workStallBranch, globalAt, dispatchAt, callbackEnd, settledAt time.Time, signalReads int, signalRead time.Duration) workStallHold {
	hold := workStallHold{branch: branch}
	if globalAt.IsZero() || dispatchAt.IsZero() || callbackEnd.IsZero() || settledAt.IsZero() ||
		dispatchAt.Before(globalAt) || callbackEnd.Before(dispatchAt) || settledAt.Before(callbackEnd) {
		return hold
	}
	work := callbackEnd.Sub(dispatchAt)
	if signalReads < 0 || signalRead < 0 || signalRead > work || signalReads == 0 && signalRead != 0 {
		return hold
	}
	hold.signalReads = signalReads
	hold.signalRead = signalRead
	hold.otherWork = work - signalRead
	hold.settlement = settledAt.Sub(callbackEnd)
	hold.globalToDispatch = dispatchAt.Sub(globalAt)
	hold.complete = true
	return hold
}

func (h workStallHold) logSuffix() string {
	if !h.complete {
		return fmt.Sprintf(" stall_branch=%s stall_timing=unknown", h.branch)
	}
	return fmt.Sprintf(" stall_branch=%s stall_timing=complete stall_signal_reads=%d stall_signal_ns=%d stall_other_work_ns=%d stall_settlement_ns=%d stall_global_to_dispatch_ns=%d",
		h.branch, h.signalReads, h.signalRead.Nanoseconds(), h.otherWork.Nanoseconds(), h.settlement.Nanoseconds(), h.globalToDispatch.Nanoseconds())
}

// The sweep uses its first snapshot to discover candidates. Measure the fresh
// single-task read separately when the existing reducer performs it under both locks.
func workStallSignals(q *Request, taskID string, now time.Time) ([]db.TaskStallSignalsRow, error) {
	ctx := q.ctx()
	params := taskStallSignalParams(now, &taskID)
	if workStallBranchFrom(ctx) == "" {
		return q.db().TaskStallSignals(ctx, params)
	}
	start := time.Now()
	rows, err := q.db().TaskStallSignals(ctx, params)
	elapsed := time.Since(start)
	if value, ok := txLockStates.Load(q.tx); ok {
		state := value.(*txLockState)
		state.mu.Lock()
		state.workStallSignalReads++
		state.workStallSignalRead += elapsed
		state.mu.Unlock()
	}
	return rows, err
}
