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
	if reported {
		h.reportedRows++
		h.reported.record(elapsed)
		return
	}
	h.retryRows++
	h.retry.record(elapsed)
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
	return suffix.String()
}
