package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

type hostInventoryPhase struct {
	count   int
	elapsed time.Duration
}

func (p *hostInventoryPhase) record(elapsed time.Duration) {
	p.count++
	p.elapsed += elapsed
}

// hostInventoryHold belongs to one physical inventory transaction. Its callback
// records only elapsed time and counts, and never changes inventory decisions.
type hostInventoryHold struct {
	reportedIDs, selectedRetries, addedRetries, batchIDs         int
	reportedRows, retryRows, reportedKept, reportedDeferred      int
	previous, retrySelector, batch, reported, retry, fresh, save hostInventoryPhase
	callbackEnd                                                  time.Time
	other, settlement                                            time.Duration
	measured                                                     bool

	// row collects the sub-phases of the row in progress; recordRow moves it
	// into the reported or retry split. The summary sub-phases belong to reported.
	row, reportedSplit, retrySplit              hostInventorySplit
	summaryPersonal, summaryScans, summaryOther hostInventoryPhase
	reportedRemainder, retryRemainder           time.Duration
	inCommand                                   bool
}

// hostInventorySplit: disjoint sub-phases of the teardown path of inventory
// rows. command excludes hostChecks and outputs, which run inside it.
type hostInventorySplit struct {
	sessionLock, session, archive, runs, kept, hostChecks, outputs, command hostInventoryPhase
}

func (s *hostInventorySplit) add(o hostInventorySplit) {
	for i, p := range s.phases() {
		q := o.phases()[i].timing
		p.timing.count += q.count
		p.timing.elapsed += q.elapsed
	}
}

func (s *hostInventorySplit) phases() []namedHostInventoryPhase {
	return []namedHostInventoryPhase{
		{"session_lock", &s.sessionLock}, {"session", &s.session}, {"archive", &s.archive}, {"runs", &s.runs},
		{"kept", &s.kept}, {"host_checks", &s.hostChecks}, {"outputs", &s.outputs}, {"command", &s.command},
	}
}

type namedHostInventoryPhase struct {
	name   string
	timing *hostInventoryPhase
}

// inventoryHoldOf: the inventory timing of q's transaction, nil outside an inventory hold.
func inventoryHoldOf(q *Request) *hostInventoryHold {
	if q == nil || q.tx == nil {
		return nil
	}
	if st, ok := txLockStates.Load(q.tx); ok {
		return st.(*txLockState).hostInventory
	}
	return nil
}

// inventoryCommandHold: the inventory timing while an inventory row runs teardownCommandWith.
func inventoryCommandHold(q *Request) *hostInventoryHold {
	if h := inventoryHoldOf(q); h != nil && h.inCommand {
		return h
	}
	return nil
}

// remainder: the part of a phase outside its sub-phases; false when they exceed it.
func (p hostInventoryPhase) remainder(subs ...hostInventoryPhase) (time.Duration, bool) {
	rest := p.elapsed
	for _, s := range subs {
		if s.elapsed < 0 || s.elapsed > rest {
			return 0, false
		}
		rest -= s.elapsed
	}
	return rest, true
}

func (s hostInventorySplit) values() []hostInventoryPhase {
	var out []hostInventoryPhase
	for _, p := range s.phases() {
		out = append(out, *p.timing)
	}
	return out
}

func beginHostInventoryHold(q *Request, reportedIDs int) *hostInventoryHold {
	hold := &hostInventoryHold{reportedIDs: reportedIDs}
	if st, ok := txLockStates.Load(q.tx); ok {
		st.(*txLockState).hostInventory = hold
	}
	return hold
}

func (h *hostInventoryHold) recordRow(reported bool, started time.Time, freshBefore time.Duration) {
	elapsed := time.Since(started) - (h.fresh.elapsed - freshBefore)
	row := h.row
	h.row = hostInventorySplit{}
	if reported {
		h.reportedRows++
		h.reported.record(elapsed)
		h.reportedSplit.add(row)
		return
	}
	h.retryRows++
	h.retry.record(elapsed)
	h.retrySplit.add(row)
}

type hostInventoryHoldKey struct{}

func hostInventoryHoldFrom(ctx context.Context) (hostInventoryHold, bool) {
	hold, ok := ctx.Value(hostInventoryHoldKey{}).(hostInventoryHold)
	return hold, ok
}

func (h hostInventoryHold) settled(globalAt, settledAt time.Time) hostInventoryHold {
	if globalAt.IsZero() || h.callbackEnd.IsZero() || globalAt.After(h.callbackEnd) || h.callbackEnd.After(settledAt) {
		return h
	}
	work := h.callbackEnd.Sub(globalAt)
	for _, p := range []hostInventoryPhase{h.previous, h.retrySelector, h.batch, h.reported, h.retry, h.fresh, h.save} {
		if p.elapsed < 0 || p.elapsed > work {
			return h
		}
		work -= p.elapsed
	}
	reportedRest, ok := h.reported.remainder(append(h.reportedSplit.values(), h.summaryPersonal, h.summaryScans, h.summaryOther)...)
	if !ok {
		return h
	}
	retryRest, ok := h.retry.remainder(h.retrySplit.values()...)
	if !ok {
		return h
	}
	h.reportedRemainder, h.retryRemainder = reportedRest, retryRest
	h.other, h.settlement, h.measured = work, settledAt.Sub(h.callbackEnd), true
	return h
}

func (h hostInventoryHold) logSuffix() string {
	if !h.measured {
		return " inventory_timing=unknown"
	}
	status := "partial"
	if h.save.count > 0 {
		status = "complete"
	}
	var suffix strings.Builder
	fmt.Fprintf(&suffix, " inventory_timing=%s inventory_reported_ids=%d inventory_selected_retries=%d inventory_added_retries=%d inventory_batch_ids=%d inventory_reported_rows=%d inventory_retry_rows=%d inventory_reported_kept=%d inventory_reported_deferred=%d inventory_fresh_reads=%d",
		status, h.reportedIDs, h.selectedRetries, h.addedRetries, h.batchIDs, h.reportedRows, h.retryRows, h.reportedKept, h.reportedDeferred, h.fresh.count)
	for _, phase := range []struct {
		name   string
		timing hostInventoryPhase
	}{
		{"previous", h.previous}, {"retry_selector", h.retrySelector}, {"batch", h.batch}, {"reported", h.reported},
		{"retry", h.retry}, {"fresh", h.fresh}, {"save", h.save},
	} {
		if phase.timing.count > 0 {
			fmt.Fprintf(&suffix, " inventory_%s_ns=%d", phase.name, phase.timing.elapsed.Nanoseconds())
		}
	}
	fmt.Fprintf(&suffix, " inventory_other_ns=%d inventory_settlement_ns=%d", h.other.Nanoseconds(), h.settlement.Nanoseconds())
	// Sub-phases of reported and retry: disjoint, and with the remainder they add up to the phase.
	for _, phase := range []struct {
		name      string
		total     hostInventoryPhase
		split     hostInventorySplit
		summary   []namedHostInventoryPhase
		remainder time.Duration
	}{
		{"reported", h.reported, h.reportedSplit, []namedHostInventoryPhase{
			{"summary_personal", &h.summaryPersonal}, {"summary_scans", &h.summaryScans}, {"summary_other", &h.summaryOther},
		}, h.reportedRemainder},
		{"retry", h.retry, h.retrySplit, nil, h.retryRemainder},
	} {
		if phase.total.count == 0 {
			continue
		}
		for _, sub := range append(phase.split.phases(), phase.summary...) {
			if sub.timing.count > 0 {
				fmt.Fprintf(&suffix, " inventory_%s_%s_n=%d inventory_%s_%s_ns=%d", phase.name, sub.name, sub.timing.count, phase.name, sub.name, sub.timing.elapsed.Nanoseconds())
			}
		}
		fmt.Fprintf(&suffix, " inventory_%s_remainder_ns=%d", phase.name, phase.remainder.Nanoseconds())
	}
	return suffix.String()
}
