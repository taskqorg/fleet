package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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

func TestWorkStallHoldFollowsPhysicalWriteAttempts(t *testing.T) {
	e := openTestCoordinator(t, false)
	previousThreshold, previousLog := globalHoldLogThreshold, logGlobalHold
	globalHoldLogThreshold = 0
	t.Cleanup(func() { globalHoldLogThreshold, logGlobalHold = previousThreshold, previousLog })

	type holdRecord struct {
		timing  workStallHold
		elapsed time.Duration
		failed  bool
	}
	var records []holdRecord
	untagged := 0
	logGlobalHold = func(ctx context.Context, _, _ string, held, _ time.Duration, err error) {
		if timing, ok := workStallHoldFrom(ctx); ok {
			records = append(records, holdRecord{timing: timing, elapsed: held, failed: err != nil})
		} else {
			untagged++
		}
	}
	locks := []string{GLOBAL, DISPATCH}
	now := time.Now()
	task := newID()
	attempts := 0
	serialization := &pgconn.PgError{Code: "40001", Message: "invented retry"}
	ctx := withWorkStallBranch(e.ctx, workStallSignalBranch)
	if err := e.appStore.Write(ctx, nil, locks, func(q *Request) error {
		attempts++
		if _, err := workStallSignals(q, task, now); err != nil {
			return err
		}
		if attempts == 1 {
			if _, err := workStallSignals(q, task, now); err != nil {
				return err
			}
			return serialization
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("write callback ran %d times, want a retry and a commit", attempts)
	}

	for _, branch := range []workStallBranch{workStallSystemBranch, workStallAdvanceBranch} {
		if err := e.appStore.Write(withWorkStallBranch(e.ctx, branch), nil, locks, func(*Request) error {
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.appStore.Write(e.ctx, nil, locks, func(*Request) error {
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	want := []struct {
		branch workStallBranch
		reads  int
		failed bool
	}{
		{workStallSignalBranch, 2, true},
		{workStallSignalBranch, 1, false},
		{workStallSystemBranch, 0, false},
		{workStallAdvanceBranch, 0, false},
	}
	if len(records) != len(want) || untagged != 1 {
		t.Fatalf("recorded %d branch diagnostics and %d ordinary holds, want %d and 1", len(records), untagged, len(want))
	}
	for i, w := range want {
		r := records[i]
		h := r.timing
		if h.branch != w.branch || h.signalReads != w.reads || r.failed != w.failed {
			t.Errorf("attempt %d = %+v, want %+v", i+1, r, w)
		}
		if !h.complete || (h.signalRead > 0) != (w.reads > 0) {
			t.Errorf("attempt %d query timing = %+v", i+1, h)
		}
		if sum := h.globalToDispatch + h.signalRead + h.otherWork + h.settlement; sum != r.elapsed {
			t.Errorf("attempt %d timing sums to %s, GLOBAL held %s", i+1, sum, r.elapsed)
		}
	}

	// An error before a transaction starts cannot produce a completed hold diagnostic.
	cancelled, cancel := context.WithCancel(withWorkStallBranch(e.ctx, workStallSignalBranch))
	cancel()
	err := e.appStore.Write(cancelled, nil, locks, func(*Request) error {
		return errors.New("unexpected callback")
	})
	if !errors.Is(err, context.Canceled) || len(records) != len(want) || untagged != 1 {
		t.Fatalf("cancelled write produced a hold or returned a different error: %v", err)
	}

	globalHoldLogThreshold = time.Hour
	if err := e.appStore.Write(ctx, nil, locks, func(*Request) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(records) != len(want) || untagged != 1 {
		t.Fatal("work-stall timing bypassed the existing long-hold threshold")
	}
}
