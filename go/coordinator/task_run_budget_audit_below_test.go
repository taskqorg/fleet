package main

import (
	"context"
	"fmt"
	"testing"

	"fleet/coordinator/db"
)

func seedUnauditedBudgetBounds(t *testing.T, e *testCoordEnv, fixed int) string {
	t.Helper()
	taskID := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state) VALUES ($1,$1,'fleet','paused')`, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,review_task_id)
		SELECT $1||'-live-'||n,'agent_run','succeeded','fleet',$1,$1 FROM generate_series(1,$2::int) n`, taskID, fixed)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id)
		VALUES ($1||'-parent','pipeline_run','succeeded','fleet',$1)`, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,review_task_id,data)
		SELECT $1||'-release-'||n,'agent_run','cancelled','confirmed','fleet',$1,$1,
			jsonb_build_object('pipelineRunId',$1||'-parent','automaticStop','superseded','stopDetail','stopped before dispatch')
		FROM generate_series(1,3) n`, taskID)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,kind,status,project_id,handed_out)
		VALUES ($1||'-script',$1||'-release-1','script','stopped','fleet',false),
		       ($1||'-start',$1||'-release-1','start','pending','fleet',false),
		       ($1||'-stop',$1||'-release-2','stop','stopped','fleet',NULL),
		       ($1||'-replaced-start',$1||'-release-3','start','stopped','fleet',false)`, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,data)
		VALUES ($1||'-replacement','agent_run','succeeded',jsonb_build_object('hostFaultOf',$1||'-release-3'))`, taskID)
	return taskID
}

func TestTaskRunBudgetUnauditedLiveNoop(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID := seedUnauditedBudgetBounds(t, e, 14)

	// L=14, U=17. Two releases are proven at wildcard scope and three
	// when the projectless replacement is hidden at Fleet scope.
	for _, scope := range []struct {
		name      string
		wantExact int64
	}{{"*", 15}, {"fleet", 14}} {
		t.Run(scope.name, func(t *testing.T) {
			err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				if _, err := q.tx.Exec(q.ctx(), "SELECT set_config('fleet.project_ids',$1,true)", scope.name); err != nil {
					return err
				}
				var role string
				var rls bool
				if err := q.tx.QueryRow(q.ctx(), `SELECT current_user,
					row_security_active('execution') AND row_security_active('command') AND row_security_active('problem')
					AND (SELECT bool_and(relforcerowsecurity) FROM pg_class WHERE oid IN ('execution'::regclass,'command'::regclass))`).Scan(&role, &rls); err != nil {
					return err
				}
				if role != "fleet_app" || !rls {
					return fmt.Errorf("role=%q active RLS=%t, want fleet_app with RLS", role, rls)
				}
				audited, err := q.db().TaskRunBudgetAuditedCount(q.ctx(), taskID)
				if err != nil {
					return err
				}
				if audited != -1 {
					return fmt.Errorf("audited=%d, want -1", audited)
				}
				exact, err := q.db().TaskAgentRunCount(q.ctx(), db.TaskAgentRunCountParams{TaskID: taskID})
				if err != nil {
					return err
				}
				if exact != scope.wantExact {
					return fmt.Errorf("exact=%d, want %d", exact, scope.wantExact)
				}
				for _, tc := range []struct {
					name   string
					budget int64
				}{
					{name: "upper strictly below budget", budget: 18},
					{name: "lower at budget", budget: 14},
					{name: "one release required", budget: 17},
					{name: "two releases required", budget: 16},
					{name: "three releases required", budget: 15},
				} {
					got, err := q.db().TaskRunBudgetUnauditedLiveNoop(q.ctx(), db.TaskRunBudgetUnauditedLiveNoopParams{
						TaskID: taskID, Budget: tc.budget,
					})
					if err != nil {
						return fmt.Errorf("%s: %w", tc.name, err)
					}
					want := "at_or_over"
					if exact < tc.budget {
						want = "below_clear"
					}
					if got != want {
						return fmt.Errorf("%s: exact=%d budget=%d, got %q, want %q", tc.name, exact, tc.budget, got, want)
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

func TestTaskRunBudgetUnauditedProblemUsesFreshLockedCount(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	// L=B-2 and U=B+1. The two proven releases put the live count at B-1.
	taskID := seedUnauditedBudgetBounds(t, e, defaultTaskRunBudget-2)
	cause := taskRunBudgetCause(taskID)

	check := func(q *Request, wantNoop bool) error {
		if q.person != nil {
			return fmt.Errorf("expected a background audit without a person")
		}
		coarse, err := q.db().TaskRunBudgetUpperBoundBelowLimit(q.ctx(), db.TaskRunBudgetUpperBoundBelowLimitParams{
			TaskID: taskID, Budget: defaultTaskRunBudget,
		})
		if err != nil {
			return err
		}
		if coarse {
			return fmt.Errorf("fixture must use the unaudited fallback")
		}
		audited, err := q.db().TaskRunBudgetAuditedCount(q.ctx(), taskID)
		if err != nil {
			return err
		}
		if audited != -1 {
			return fmt.Errorf("audited=%d, want -1", audited)
		}
		noop, err := taskRunBudgetAuditNoop(q, taskID)
		if err != nil {
			return err
		}
		if noop != wantNoop {
			return fmt.Errorf("read-only noop=%t, want %t", noop, wantNoop)
		}
		return nil
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		if err := check(q, true); err != nil {
			return err
		}
		// Open the stop in a different transaction after the audit snapshot.
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			_, err := problemRaiseID(q, taskRunBudgetSource, Problem{
				Cause: cause, ProjectID: "fleet", Text: "Existing run-budget stop",
			})
			return err
		}); err != nil {
			return err
		}
		return check(q, true)
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error { return check(q, false) }); err != nil {
		t.Fatal(err)
	}

	var timing storeWriteTiming
	ctx := context.WithValue(e.ctx, storeWriteTimingKey{}, &timing)
	if err := auditTaskRunBudgets(ctx, e.app); err != nil {
		t.Fatal(err)
	}
	if timing.writeCommitted != 1 {
		t.Fatalf("committed writes=%d, want one locked reconciliation", timing.writeCommitted)
	}
	var open bool
	var recordedCount int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `
		SELECT EXISTS (SELECT 1 FROM problem WHERE cause=$1 AND state='open'),
		       (SELECT (value->>'count')::bigint FROM audit_log
		        WHERE target=$2 AND field='run-budget-cleared')`, cause, "task:"+taskID).Scan(&open, &recordedCount); err != nil {
		t.Fatal(err)
	}
	if wantCount := int64(defaultTaskRunBudget - 1); open || recordedCount != wantCount {
		t.Fatalf("open=%t cleared count=%d, want false and %d", open, recordedCount, wantCount)
	}
}
