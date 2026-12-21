package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"fleet/coordinator/db"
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

func TestTaskRunBudgetAuditedLiveNoop(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state) VALUES ($1,$1,'fleet','paused')`, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,review_task_id)
		SELECT $1||'-run-'||n,'agent_run','succeeded','fleet',$1,$1 FROM generate_series(1,14) n`, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id)
		VALUES ($1||'-parent','pipeline_run','succeeded','fleet',$1)`, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,data)
		VALUES ($1||'-step','agent_run','succeeded','fleet',jsonb_build_object('pipelineRunId',$1||'-parent'))`, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,data)
		VALUES ($1||'-released','agent_run','cancelled','confirmed','fleet',$1,
			'{"automaticStop":"superseded","stopDetail":"stopped before dispatch"}')`, taskID)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,kind,status,project_id,handed_out)
		VALUES ($1||'-stop',$1||'-released','stop','stopped','fleet',false)`, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,data)
		VALUES ($1||'-replacement','agent_run','succeeded',jsonb_build_object('hostFaultOf',$1||'-released'))`, taskID)

	// The projectless replacement is visible only with wildcard scope. The
	// proven interval covers both exact counts for the widest audited range.
	for _, scope := range []struct {
		name  string
		count int64
	}{{"*", 16}, {"fleet", 15}} {
		t.Run(scope.name, func(t *testing.T) {
			err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				if _, err := q.tx.Exec(q.ctx(), "SELECT set_config('fleet.project_ids',$1,true)", scope.name); err != nil {
					return err
				}
				var role string
				var rls bool
				if err := q.tx.QueryRow(q.ctx(), `SELECT current_user, row_security_active('execution') AND row_security_active('command')
					AND (SELECT bool_and(relforcerowsecurity) FROM pg_class WHERE oid IN ('execution'::regclass,'command'::regclass))`).Scan(&role, &rls); err != nil {
					return err
				}
				if role != "fleet_app" || !rls {
					return fmt.Errorf("unexpected app role or RLS state: %s, %t", role, rls)
				}
				exact, err := q.db().TaskAgentRunCount(q.ctx(), db.TaskAgentRunCountParams{TaskID: taskID})
				if err != nil || exact != scope.count {
					return fmt.Errorf("exact count=%d want=%d: %w", exact, scope.count, err)
				}
				for _, v := range []struct {
					budget, audited int64
					interval        bool
				}{{15, 16, true}, {15, 15, false}, {16, 16, false}, {17, 17, false}} {
					result, err := q.db().TaskRunBudgetAuditedLiveNoop(q.ctx(), db.TaskRunBudgetAuditedLiveNoopParams{
						TaskID: taskID, Budget: v.budget, Audited: v.audited,
					})
					wantNoop := exact >= v.budget && exact <= v.audited
					if err != nil || result.Noop != wantNoop || result.IntervalNoop != v.interval {
						return fmt.Errorf("budget=%d audited=%d got=%+v want noop=%t interval=%t: %w",
							v.budget, v.audited, result, wantNoop, v.interval, err)
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTaskRunBudgetAuditedLiveNoopReleaseThreshold(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state) VALUES ($1,$1,'fleet','paused')`, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id)
		VALUES ($1||'-parent','pipeline_run','succeeded','fleet',$1),
		       ($1||'-live','agent_run','succeeded','fleet',$1)`, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,review_task_id,host_id,data)
		SELECT $1||'-'||suffix,'agent_run','cancelled','confirmed','fleet',$1,$1,host_id,
			jsonb_build_object('pipelineRunId',$1||'-parent','automaticStop','superseded','stopDetail',stop_detail)
		FROM (VALUES
			('01-replaced',NULL::text,'stopped before dispatch'),
			('02-start',NULL,'stopped before dispatch'),
			('03-stop',NULL,'stopped before dispatch'),
			('04-null-handout',NULL,'stopped before dispatch'),
			('05-empty-host','','stopped before dispatch'),
			('06-command-missing',NULL,'stopped before dispatch'),
			('07-null-stop-detail',NULL,NULL)
		) fixture(suffix,host_id,stop_detail)`, taskID)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,kind,status,project_id,handed_out)
		SELECT $1||'-cmd-'||n,$1||'-'||suffix,kind,status::command_status,'fleet',handed_out
		FROM (VALUES
			(1,'01-replaced','start','stopped',false),
			(2,'02-start','start','stopped',false),
			(3,'02-start','script','pending',false),
			(4,'03-stop','stop','stopped',NULL),
			(5,'04-null-handout','start','stopped',NULL),
			(6,'05-empty-host','stop','stopped',false),
			(7,'07-null-stop-detail','start','stopped',false)
		) fixture(n,suffix,kind,status,handed_out)`, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,data)
		VALUES ($1||'-host-fault','agent_run','succeeded',jsonb_build_object('hostFaultOf',$1||'-01-replaced')),
		       ($1||'-resume','agent_run','succeeded',jsonb_build_object('nativeResumeOf',$1||'-01-replaced'))`, taskID)

	// U=8, L=2. Duplicate attribution and command rows still count each
	// execution once. Only wildcard scope sees the two replacements.
	for _, scope := range []struct {
		name      string
		wantExact int64
	}{{"*", 6}, {"fleet", 5}} {
		for _, tc := range []struct {
			name         string
			budget       int64
			audited      int64
			intervalNoop bool
		}{
			{name: "need one release", budget: 2, audited: 7},
			{name: "need two releases", budget: 2, audited: 6},
			{name: "need three releases", budget: 2, audited: 5},
			{name: "need four releases", budget: 2, audited: 4},
			{name: "upper bound at audited count", budget: 2, audited: 8, intervalNoop: true},
			{name: "lower bound above audited count", budget: 1, audited: 1},
			{name: "below budget despite reaching release threshold", budget: 7, audited: 7},
			{name: "lower bound below budget but exact count qualifies", budget: 3, audited: 6},
		} {
			t.Run(scope.name+"/"+tc.name, func(t *testing.T) {
				err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
					if _, err := q.tx.Exec(q.ctx(), "SELECT set_config('fleet.project_ids',$1,true)", scope.name); err != nil {
						return err
					}
					exact, err := q.db().TaskAgentRunCount(q.ctx(), db.TaskAgentRunCountParams{TaskID: taskID})
					if err != nil || exact != scope.wantExact {
						return fmt.Errorf("exact count=%d want=%d: %w", exact, scope.wantExact, err)
					}
					got, err := q.db().TaskRunBudgetAuditedLiveNoop(q.ctx(), db.TaskRunBudgetAuditedLiveNoopParams{
						TaskID: taskID, Budget: tc.budget, Audited: tc.audited,
					})
					wantNoop := tc.budget <= exact && exact <= tc.audited
					wantThresholdEligible := tc.budget <= 2 && 2 <= tc.audited && tc.audited < 8
					if err != nil || got.Noop != wantNoop || got.IntervalNoop != tc.intervalNoop || got.ReleaseThresholdEligible != wantThresholdEligible {
						return fmt.Errorf("exact=%d budget=%d audited=%d got=%+v want noop=%t interval_noop=%t release_threshold_eligible=%t: %w",
							exact, tc.budget, tc.audited, got, wantNoop, tc.intervalNoop, wantThresholdEligible, err)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
