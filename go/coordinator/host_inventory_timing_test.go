package main

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"

	"github.com/jackc/pgx/v5/pgconn"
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

func TestHostInventoryHoldCountsReportedAndHiddenWork(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "inventory-timing-fixture"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	if code, _ := e.callJSON(t, "POST", "/api/hosts/poll?wait=1ms", doc{"hostId": host, "platform": "linux"}, headers); code != 200 {
		t.Fatalf("fixture poll returned %d", code)
	}

	type record struct {
		hold hostInventoryHold
		held time.Duration
		err  error
	}
	var records []record
	var mu sync.Mutex
	oldLog, oldThreshold := logGlobalHold, globalHoldLogThreshold
	logGlobalHold = func(ctx context.Context, _, _ string, held, _ time.Duration, err error) {
		if h, ok := hostInventoryHoldFrom(ctx); ok {
			mu.Lock()
			defer mu.Unlock()
			records = append(records, record{h, held, err})
		}
	}
	globalHoldLogThreshold = 0
	t.Cleanup(func() { logGlobalHold, globalHoldLogThreshold = oldLog, oldThreshold })
	take := func() record {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(records) != 1 {
			t.Fatalf("inventory hold records = %d, want one", len(records))
		}
		got := records[0]
		records = nil
		h := got.hold
		sum := h.previous.elapsed + h.retrySelector.elapsed + h.batch.elapsed + h.reported.elapsed +
			h.retry.elapsed + h.fresh.elapsed + h.save.elapsed + h.other + h.settlement
		if !h.measured || sum != got.held {
			t.Fatalf("inventory phases total %v, GLOBAL held %v, measured %v", sum, got.held, h.measured)
		}
		reportedSum := h.reportedRemainder + h.summaryPersonal.elapsed + h.summaryScans.elapsed + h.summaryOther.elapsed
		for _, p := range h.reportedSplit.values() {
			reportedSum += p.elapsed
		}
		retrySum := h.retryRemainder
		for _, p := range h.retrySplit.values() {
			retrySum += p.elapsed
		}
		if reportedSum != h.reported.elapsed || retrySum != h.retry.elapsed || h.summaryOther.count != 1 {
			t.Fatalf("reported sub-phases total %v of %v, retry %v of %v, summary %d", reportedSum, h.reported.elapsed, retrySum, h.retry.elapsed, h.summaryOther.count)
		}
		return got
	}
	inventory := func(sessions []contract.HostInventorySession, unknown, deferred int) {
		t.Helper()
		body := contract.HostInventoryRequest{RetentionTeardown: ptr(true), Sessions: sessions}
		code, reply := e.callJSON(t, "POST", "/api/hosts/inventory", body, headers)
		if code != 200 {
			t.Fatalf("inventory returned %d", code)
		}
		gotUnknown, unknownOK := reply["unknown"].([]any)
		gotTeardown, teardownOK := reply["teardown"].([]any)
		if !unknownOK || len(gotUnknown) != unknown || !teardownOK || len(gotTeardown) != 0 ||
			reply["keep"] != float64(0) || reply["deferred"] != float64(deferred) {
			t.Fatal("inventory changed reply verdict counts")
		}
	}

	inventory([]contract.HostInventorySession{}, 0, 0)
	empty := take()
	if empty.err != nil || empty.hold.batch.count != 1 || empty.hold.batchIDs != 0 || empty.hold.retrySelector.count != 1 ||
		empty.hold.reportedRows != 0 || empty.hold.retryRows != 0 || empty.hold.fresh.count != 0 || empty.hold.save.count != 1 {
		t.Fatalf("empty report = %+v", empty.hold)
	}

	keptTask, kept, keptRun := newID(), newID(), newID()
	lifecycleTask(t, e, keptTask, kept, keptRun, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET state='failed' WHERE id=$1", keptTask)
	busyTask, busy, busyRun := newID(), newID(), newID()
	lifecycleTask(t, e, busyTask, busy, busyRun, "succeeded")
	lifecycleSQL(t, e, "INSERT INTO command(id,execution_id,session_id,host_id,kind,status) VALUES($1,$2,$3,$4,'stop','pending')", newID(), busyRun, busy, host)
	hiddenTask, hidden, hiddenRun := newID(), newID(), newID()
	lifecycleTask(t, e, hiddenTask, hidden, hiddenRun, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET state='failed' WHERE id=$1", hiddenTask)
	lifecycleSQL(t, e, "UPDATE execution SET host_id=$2 WHERE id=$1", hiddenRun, host)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,payload)
		VALUES($1,$2,$3,$4,'teardown','failed','{"payload":{"releaseWorkspace":true}}')`, newID(), hiddenRun, hidden, host)
	lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,session_id,type,event_seq,at,payload)
		VALUES($1,$2,$3,'teardown',101,to_timestamp(1),'{"data":{"reason":"branch-release-failed"}}')`, newID(), hiddenRun, hidden)

	inventory([]contract.HostInventorySession{{Id: kept}, {Id: busy}, {Id: newID()}, {Id: busy}}, 1, 1)
	result := take()
	h := result.hold
	if result.err != nil || h.reportedIDs != 3 || h.selectedRetries != 1 || h.addedRetries != 1 || h.batchIDs != 4 ||
		h.reportedRows != 3 || h.retryRows != 1 || h.reportedKept != 1 || h.reportedDeferred != 1 || h.fresh.count != 2 {
		t.Fatalf("reported/hidden attribution = %+v", h)
	}
	// The kept row (no run on this host) and the hidden retry row (stopped at the
	// release capability check) take the teardown path after their session lock.
	if rs, ts := h.reportedSplit, h.retrySplit; rs.sessionLock.count != 1 || rs.session.count != 1 || rs.archive.count != 1 ||
		rs.runs.count != 1 || rs.kept.count != 0 || rs.command.count != 0 ||
		ts.sessionLock.count != 1 || ts.session.count != 1 || ts.archive.count != 1 || ts.runs.count != 1 || ts.kept.count != 1 ||
		ts.hostChecks.count != 1 || ts.outputs.count != 0 || ts.command.count != 1 {
		t.Fatalf("teardown sub-phases reported %+v retry %+v", rs, ts)
	}
	var durableKept, durableDeferred, worktrees, commands int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (payload #>> '{inventory,kept}')::int,
		(payload #>> '{inventory,deferred}')::int,
		(SELECT sum((p->>'worktrees')::int)::int FROM jsonb_array_elements(payload #> '{inventory,projects}') p),
		(SELECT count(*)::int FROM command WHERE session_id=$2 AND kind='teardown')
		FROM host_observation WHERE id=$1`, host, hidden).Scan(&durableKept, &durableDeferred, &worktrees, &commands); err != nil {
		t.Fatal(err)
	}
	if durableKept != 1 || durableDeferred != 1 || worktrees != 3 || commands != 1 {
		t.Fatalf("persisted inventory = kept %d deferred %d worktrees %d teardown commands %d", durableKept, durableDeferred, worktrees, commands)
	}

	// Exercise the existing Store retry and duration threshold without inducing
	// a deadlock or requiring a different inventory operation.
	attempt := 0
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		attempt++
		m := beginHostInventoryHold(q, attempt)
		m.retrySelector.record(time.Nanosecond)
		if attempt == 1 {
			return &pgconn.PgError{Code: "40001", Message: "fixture serialization retry"}
		}
		m.save.record(time.Nanosecond)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(records) != 2 || records[0].err == nil || records[1].err != nil ||
		records[0].hold.reportedIDs != 1 || records[0].hold.save.count != 0 ||
		records[1].hold.reportedIDs != 2 || records[1].hold.save.count != 1 {
		t.Errorf("physical attempts = %+v", records)
	}
	records = nil
	mu.Unlock()
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(*Request) error { return nil }); err != nil {
		t.Fatal(err)
	}
	globalHoldLogThreshold = time.Hour
	inventory([]contract.HostInventorySession{}, 0, 0)
	mu.Lock()
	defer mu.Unlock()
	if len(records) != 0 {
		t.Fatalf("ordinary GLOBAL write or fast inventory emitted %d inventory timings", len(records))
	}
}
