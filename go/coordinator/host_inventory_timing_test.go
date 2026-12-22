package main

import (
	"strings"
	"testing"
	"time"
)

func TestHostInventoryHoldBreakdown(t *testing.T) {
	globalAt := time.Unix(100, 0)
	hold := hostInventoryHold{reportedIDs: 34, callbackEnd: globalAt.Add(100 * time.Millisecond)}
	hold.previous.record(2 * time.Millisecond)
	hold.retrySelector.record(3 * time.Millisecond)
	hold.batch.record(5 * time.Millisecond)
	hold.reported.record(11 * time.Millisecond)
	hold.retry.record(13 * time.Millisecond)
	hold.fresh.record(17 * time.Millisecond)
	hold.save.record(19 * time.Millisecond)
	settled := hold.settled(globalAt, globalAt.Add(140*time.Millisecond))
	want := " inventory_timing=complete inventory_reported_ids=34 inventory_selected_retries=0 inventory_added_retries=0" +
		" inventory_batch_ids=0 inventory_reported_rows=0 inventory_retry_rows=0 inventory_reported_kept=0 inventory_reported_deferred=0" +
		" inventory_fresh_reads=1 inventory_previous_ns=2000000 inventory_retry_selector_ns=3000000 inventory_batch_ns=5000000" +
		" inventory_reported_ns=11000000 inventory_retry_ns=13000000 inventory_fresh_ns=17000000 inventory_save_ns=19000000" +
		" inventory_other_ns=30000000 inventory_settlement_ns=40000000 inventory_reported_remainder_ns=11000000 inventory_retry_remainder_ns=13000000"
	if suffix := settled.logSuffix(); suffix != want {
		t.Fatalf("hold suffix = %q, want %q", suffix, want)
	}
	partial := hostInventoryHold{callbackEnd: globalAt.Add(time.Second)}
	partial.previous.record(0)
	suffix := partial.settled(globalAt, partial.callbackEnd).logSuffix()
	if !strings.Contains(suffix, " inventory_timing=partial ") || !strings.Contains(suffix, " inventory_previous_ns=0 ") ||
		strings.Contains(suffix, "inventory_batch_ns=") || strings.Contains(suffix, "inventory_save_ns=") {
		t.Fatalf("partial suffix = %q", suffix)
	}
	split := hostInventoryHold{reportedIDs: 1, callbackEnd: globalAt.Add(100 * time.Millisecond)}
	split.reported.record(40 * time.Millisecond)
	split.retry.record(10 * time.Millisecond)
	split.save.record(time.Millisecond)
	split.reportedSplit.runs.record(9 * time.Millisecond)
	split.reportedSplit.outputs.record(7 * time.Millisecond)
	split.reportedSplit.command.record(5 * time.Millisecond)
	split.summaryScans.record(3 * time.Millisecond)
	split.summaryOther.record(2 * time.Millisecond)
	split.retrySplit.hostChecks.record(4 * time.Millisecond)
	suffix = split.settled(globalAt, globalAt.Add(100*time.Millisecond)).logSuffix()
	if !strings.HasSuffix(suffix, " inventory_other_ns=49000000 inventory_settlement_ns=0"+
		" inventory_reported_runs_n=1 inventory_reported_runs_ns=9000000 inventory_reported_outputs_n=1 inventory_reported_outputs_ns=7000000"+
		" inventory_reported_command_n=1 inventory_reported_command_ns=5000000 inventory_reported_summary_scans_n=1 inventory_reported_summary_scans_ns=3000000"+
		" inventory_reported_summary_other_n=1 inventory_reported_summary_other_ns=2000000 inventory_reported_remainder_ns=14000000"+
		" inventory_retry_host_checks_n=1 inventory_retry_host_checks_ns=4000000 inventory_retry_remainder_ns=6000000") {
		t.Fatalf("sub-phase suffix = %q", suffix)
	}
	split.reportedSplit.archive.record(30 * time.Millisecond)
	if suffix := split.settled(globalAt, globalAt.Add(100*time.Millisecond)).logSuffix(); suffix != " inventory_timing=unknown" {
		t.Fatalf("sub-phases above their phase = %q", suffix)
	}
	hold.fresh.record(time.Second)
	if suffix := hold.settled(globalAt, globalAt.Add(time.Second)).logSuffix(); suffix != " inventory_timing=unknown" {
		t.Fatalf("overlapping or invalid phases = %q", suffix)
	}
}
