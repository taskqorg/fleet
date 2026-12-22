package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"fleet/obs"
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

func TestTaskRunBudgetAuditUpperBound(t *testing.T) {
	e := openTestCoordinator(t, false)
	previousStore := spanStore
	spanStore = &obs.ClickHouse{}
	t.Cleanup(func() {
		spanStore = previousStore
		obs.SetSink(nil)
	})

	for _, tc := range []struct {
		name          string
		extra         string
		wantNoop      bool
		wantCount     int
		wantInterval  string
		wantThreshold string
	}{
		{name: "under budget despite duplicate attribution", wantNoop: true},
		{name: "raw boundary even with an excluded run", extra: "excluded", wantNoop: true, wantCount: 1},
		{name: "live boundary", extra: "reviewer", wantCount: 1},
		{name: "live pipeline parent without a step", extra: "parent", wantNoop: true, wantCount: 1},
		{name: "pipeline step reaches boundary", extra: "step", wantCount: 1},
		{name: "tombstoned pipeline parent", extra: "tombstoned", wantNoop: true},
		{name: "recorded stop below budget", extra: "audit", wantCount: 1, wantInterval: "false", wantThreshold: "ineligible"},
		{name: "recorded stop already covers the count", extra: "audit-covered", wantNoop: true, wantCount: 1, wantInterval: "true", wantThreshold: "ineligible"},
		{name: "recorded stop covers the count with open Problem", extra: "audit-and-problem", wantNoop: true, wantCount: 1, wantInterval: "true", wantThreshold: "ineligible"},
		{name: "proven release keeps recorded stop", extra: "release-proved", wantNoop: true, wantCount: 1, wantInterval: "false", wantThreshold: "proved"},
		{name: "missing release proof changes recorded stop", extra: "release-insufficient", wantCount: 1, wantInterval: "false", wantThreshold: "insufficient"},
		{name: "open stop Problem", extra: "problem", wantCount: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := newID()
			lifecycleSQL(t, e, `INSERT INTO task(id,title,state,directed_by) VALUES ($1,$1,'paused',$2)`, id, testOwnerEmail)
			// Direct and review attribution overlap on all but one row. The
			// reviewer-only row is needed to distinguish 14 from 15 below.
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,review_task_id)
				VALUES ($1||'-review','agent_run','succeeded','confirmed',NULL,$1)`, id)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,review_task_id)
				SELECT $1||'-run-'||n,'agent_run','succeeded','confirmed',$1,$1 FROM generate_series(1,$2) n`,
				id, defaultTaskRunBudget-2)

			switch tc.extra {
			case "excluded":
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,problem)
					VALUES ($1||'-extra','agent_run','failed','confirmed',$1,'preparation failed before start')`, id)
			case "reviewer":
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,review_task_id)
					VALUES ($1||'-extra','agent_run','succeeded','confirmed',$1)`, id)
			case "parent", "step", "tombstoned":
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,tombstoned_at)
					VALUES ($1||'-parent','pipeline_run','succeeded','confirmed',$1,CASE WHEN $2 THEN now() END)`,
					id, tc.extra == "tombstoned")
				if tc.extra != "parent" {
					lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,data)
						VALUES ($1||'-step','agent_run','succeeded','confirmed',jsonb_build_object('pipelineRunId',$1||'-parent'))`, id)
				}
			case "audit", "audit-covered", "audit-and-problem", "release-proved", "release-insufficient", "problem":
				release := tc.extra == "release-proved" || tc.extra == "release-insufficient"
				if tc.extra == "audit-covered" || tc.extra == "audit-and-problem" || release {
					lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,review_task_id)
						VALUES ($1||'-extra','agent_run','succeeded','confirmed',$1)`, id)
				}
				if release {
					lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,data)
						VALUES ($1||'-release','agent_run','cancelled','confirmed',$1,
							'{"automaticStop":"superseded","stopDetail":"stopped before dispatch"}')`, id)
					if tc.extra == "release-proved" {
						lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,kind,status,handed_out)
							VALUES ($1||'-command',$1||'-release','start','stopped',false)`, id)
					}
				}
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					if tc.extra != "problem" {
						if err := audit(q, "task:"+id, "run-budget", nil, taskRunBudgetAudit{
							Count: defaultTaskRunBudget, Budget: defaultTaskRunBudget,
						}, auditExtra{}); err != nil || tc.extra != "audit-and-problem" {
							return err
						}
					}
					_, err := problemRaiseID(q, taskRunBudgetSource, Problem{
						Cause: taskRunBudgetCause(id), Text: "Run budget reached",
					})
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}

			ctx, parent := obs.Start(e.ctx, "fixture.budget-preview", obs.KindInternal)
			defer parent.End(nil)
			countCalls := 0
			var interval, threshold string
			obs.SetSink(func(s *obs.Span) {
				if s.TraceID == parent.TraceID && s.Name == "task.budget.count-live" {
					countCalls++
					interval = s.Attrs["fleet.task.budget.interval_noop"]
					threshold = s.Attrs["fleet.task.budget.release_threshold"]
				}
			})
			defer obs.SetSink(nil)
			var noop bool
			err := e.app.store.Read(ctx, nil, func(q *Request) (err error) {
				noop, err = taskRunBudgetAuditNoop(q, id)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if noop != tc.wantNoop || countCalls != tc.wantCount || interval != tc.wantInterval || threshold != tc.wantThreshold {
				t.Fatalf("noop=%t count=%d interval=%q threshold=%q, want %t, %d, %q, %q",
					noop, countCalls, interval, threshold, tc.wantNoop, tc.wantCount, tc.wantInterval, tc.wantThreshold)
			}
		})
	}
}
