package main

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestTaskRunBudgetAuditNoopAvoidsGlobal(t *testing.T) {
	e := openTestCoordinator(t, false)
	id := newID()
	lifecycleTask(t, e, id, newID(), newID(), "succeeded")

	check := func(wantWrites, wantStops int) {
		t.Helper()
		var timing storeWriteTiming
		ctx := context.WithValue(e.ctx, storeWriteTimingKey{}, &timing)
		if err := auditTaskRunBudgets(ctx, e.app); err != nil {
			t.Fatal(err)
		}
		var stops int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log
			WHERE target=$1 AND field='run-budget'`, "task:"+id).Scan(&stops); err != nil {
			t.Fatal(err)
		}
		if timing.writeCommitted != wantWrites || stops != wantStops {
			t.Errorf("committed writes=%d, stop audits=%d, want %d and %d", timing.writeCommitted, stops, wantWrites, wantStops)
		}
	}

	check(0, 0)
	// Commit a new budget input after the preview snapshot started. The old
	// snapshot still sees a no-op, and the next pass independently raises the stop.
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		if noop, err := taskRunBudgetAuditNoop(q, id); err != nil || !noop {
			return fmt.Errorf("initial snapshot: noop=%v: %w", noop, err)
		}
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,task_id)
			SELECT $1||'-'||n,'agent_run','succeeded',$1 FROM generate_series(1,$2) n`, id, defaultTaskRunBudget-1)
		if noop, err := taskRunBudgetAuditNoop(q, id); err != nil || !noop {
			return fmt.Errorf("snapshot after writer commit: noop=%v: %w", noop, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check(1, 1)
	lifecycleSQL(t, e, `UPDATE task SET state='paused' WHERE id=$1`, id)
	check(0, 1)
	lifecycleSQL(t, e, `UPDATE problem SET state='closed',closed_at=now() WHERE cause=$1`, taskRunBudgetCause(id))
	check(0, 1)
	var open bool
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT EXISTS(SELECT 1 FROM problem WHERE cause=$1 AND state='open')`,
		taskRunBudgetCause(id)).Scan(&open); err != nil || open {
		t.Fatalf("owner-closed stop is open=%v: %v", open, err)
	}
}

func TestTaskRunBudgetAuditRechecksBeforeWriting(t *testing.T) {
	e := openTestCoordinator(t, false)
	id, run := newID(), newID()
	lifecycleTask(t, e, id, newID(), run, "succeeded")
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,task_id)
		SELECT $1||'-'||n,'agent_run','succeeded',$1 FROM generate_series(1,$2) n`, id, defaultTaskRunBudget-1)

	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	holding, change := make(chan struct{}), make(chan struct{})
	holderExit, auditExit := make(chan struct{}), make(chan struct{})
	var holderErr, auditErr error
	go func() {
		defer close(holderExit)
		holderErr = e.app.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			close(holding)
			select {
			case <-change:
				return exec(q, `UPDATE execution SET data=data || '{"hostFaultOf":"fixture"}' WHERE id=$1`, run)
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	auditStarted := false
	defer func() {
		cancel()
		<-holderExit
		if auditStarted {
			<-auditExit
		}
	}()
	select {
	case <-holding:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	auditStarted = true
	go func() {
		defer close(auditExit)
		auditErr = auditTaskRunBudgets(ctx, e.app)
	}()
	waitForLocalLockQueue(t, ctx, &e.app.store.globalQueue, 1)
	close(change)
	<-holderExit
	<-auditExit
	if holderErr != nil || auditErr != nil {
		t.Fatalf("holder=%v audit=%v", holderErr, auditErr)
	}
	var audited int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log
		WHERE target=$1 AND field='run-budget'`, "task:"+id).Scan(&audited); err != nil || audited != 0 {
		t.Fatalf("stale at-budget snapshot wrote %d stop audits: %v", audited, err)
	}
}
