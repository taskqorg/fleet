package main

import (
	"testing"
	"time"
)

func TestMeasureWorkStallHold(t *testing.T) {
	acquired := time.Unix(100, 0)
	dispatchAt := acquired.Add(25 * time.Millisecond)
	callbackEnd := dispatchAt.Add(200 * time.Millisecond)
	settledAt := callbackEnd.Add(50 * time.Millisecond)
	query := 80 * time.Millisecond

	got := measureWorkStallHold(workStallSignalBranch, acquired, dispatchAt, callbackEnd, settledAt, 2, query)
	want := workStallHold{
		branch: workStallSignalBranch, signalReads: 2, signalRead: query,
		globalToDispatch: 25 * time.Millisecond, otherWork: 120 * time.Millisecond,
		settlement: 50 * time.Millisecond, complete: true,
	}
	if got != want {
		t.Fatalf("complete work-stall hold = %+v, want %+v", got, want)
	}
	if elapsed := got.globalToDispatch + got.signalRead + got.otherWork + got.settlement; elapsed != settledAt.Sub(acquired) {
		t.Fatalf("disjoint timing intervals sum to %s, want %s", elapsed, settledAt.Sub(acquired))
	}
	// Exact suffix values also guard the allowlist: only a fixed branch and numeric timing may be logged.
	wantSuffix := " stall_branch=signal stall_timing=complete stall_signal_reads=2 stall_signal_ns=80000000" +
		" stall_other_work_ns=120000000 stall_settlement_ns=50000000 stall_global_to_dispatch_ns=25000000"
	if suffix := got.logSuffix(); suffix != wantSuffix {
		t.Fatalf("complete diagnostic suffix = %q, want %q", suffix, wantSuffix)
	}

	for _, tc := range []struct {
		name                           string
		dispatch, callback, settlement time.Time
		query                          time.Duration
	}{
		{"missing dispatch", time.Time{}, callbackEnd, settledAt, query},
		{"missing callback", dispatchAt, time.Time{}, settledAt, query},
		{"dispatch precedes global", acquired.Add(-time.Nanosecond), callbackEnd, settledAt, query},
		{"callback precedes dispatch", dispatchAt, dispatchAt.Add(-time.Nanosecond), settledAt, query},
		{"settlement precedes callback", dispatchAt, callbackEnd, callbackEnd.Add(-time.Nanosecond), query},
		{"query exceeds callback work", dispatchAt, callbackEnd, settledAt, callbackEnd.Sub(dispatchAt) + time.Nanosecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := measureWorkStallHold(workStallSignalBranch, acquired, tc.dispatch, tc.callback, tc.settlement, 2, tc.query)
			if got.complete {
				t.Fatalf("partial or contradictory timing was marked complete: %+v", got)
			}
			if suffix := got.logSuffix(); suffix != " stall_branch=signal stall_timing=unknown" {
				t.Fatalf("partial diagnostic escaped the allowlist: %q", suffix)
			}
		})
	}
}
