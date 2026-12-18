package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestStallRefreshFailureIsolationScratch(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	task, session, run := newID(), newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,title,state,project_id,directed_by,wait_reason) VALUES($1,$1,'waiting',$2,$3,'awaiting recovery')`, task, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)`, session, task, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5)`, run, task, session, project, testOwnerEmail)
	const head = "0123456789abcdef0123456789abcdef01234567"
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,at,target,field,project_id,actor,value) VALUES($1,now()-interval '5 minutes','publishing:org/repo','publish_draft',$2,$3,jsonb_build_object('sourceExecutionId',$4::text,'provider','github','host','github.com','repo','org/repo','number',23,'branch','fleet/branch','headSha',$5::text))`, newID(), project, testOwnerEmail, run, head)
	lifecycleSQL(t, e, `INSERT INTO external_handoff(task_id,project_id,execution_id,provider,host,repository,pull_number,branch,head_sha,observed_at,generation,active) VALUES($1,$2,$3,'github','github.com','org/repo',23,'fleet/branch',$4,now()-interval '50 seconds',1,true)`, task, project, run, head)
	lifecycleSQL(t, e, `INSERT INTO external_handoff_request(project_id,request_id,task_id,payload_sha,generation,actor) VALUES($1,'r1',$2,repeat('a',64),1,$3)`, project, task, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,generation,turns,execution_id,progress,explicit_retry) VALUES($1,$2,now()-interval '5 minutes',1,1,$3,'{}',false)`, task, project, run)
	broken := newID()
	lifecycleSQL(t, e, `INSERT INTO problem(id,project_id,cause,source,text,data,stall_since,stall_stage) VALUES($1,$2,$3,'task-recovery','expired',jsonb_build_object('taskId',$4::text,'executionId',$5::text,'stallKind','recovery_exhausted','ownerOnlyReason','security','reason','owner must decide'),now()-interval '5 minutes','owner')`, broken, project, taskRecoveryCause(task, recoveryExhaustedStall), task, run)
	task2, run2, session2 := newID(), newID(), newID()
	lifecycleTask(t, e, task2, session2, run2, "failed")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting recovery' WHERE id=$1`, task2, project)
	lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,generation,turns,execution_id,progress,explicit_retry) VALUES($1,$2,now()-interval '5 minutes',1,1,$3,'{}',false)`, task2, project, run2)
	other := newID()
	lifecycleSQL(t, e, `INSERT INTO problem(id,project_id,cause,source,text,data,stall_since,stall_stage) VALUES($1,$2,$3,'task-recovery','owner only',jsonb_build_object('taskId',$4::text,'executionId',$5::text,'stallKind','recovery_exhausted','ownerOnlyReason','security','reason','owner must decide'),now()-interval '6 minutes','owner')`, other, project, taskRecoveryCause(task2, recoveryExhaustedStall), task2, run2)
	lifecycleSQL(t, e, `UPDATE problem SET stall_since=(SELECT deadline FROM task_recovery WHERE task_id=$2) WHERE id=$1`, other, task2)
	lifecycleSQL(t, e, `UPDATE problem SET stall_since=(SELECT deadline FROM task_recovery WHERE task_id=$2) WHERE id=$1`, broken, task)
	lifecycleSQL(t, e, `CREATE FUNCTION scratch_fail_handoff() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected handoff refresh failure'; END $$`)
	lifecycleSQL(t, e, `CREATE TRIGGER scratch_fail_handoff BEFORE UPDATE ON external_handoff FOR EACH ROW EXECUTE FUNCTION scratch_fail_handoff()`)
	err := auditWorkStalls(e.ctx, e.app, time.Now())
	if err == nil || !strings.Contains(err.Error(), "injected handoff refresh failure") {
		t.Fatalf("missing scoped diagnostic: %v", err)
	}
	var first, second *string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT question_id FROM problem WHERE id=$1),(SELECT question_id FROM problem WHERE id=$2)`, broken, other).Scan(&first, &second); err != nil {
		t.Fatal(err)
	}
	if first == nil || second == nil {
		var st, data string
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text,data::text FROM problem WHERE id=$1`, other).Scan(&st, &data)
		t.Fatalf("unsafe or stalled independent decision: failed=%v other=%v state=%s data=%s", first, second, st, data)
	}
	var kind, state, class, addressed string
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT kind::text,state::text,class::text,coalesce(addressed_to,'') FROM question WHERE id=$1 AND data#>>'{stallKey,TaskID}'=$2 AND data->>'problemId'=$3`, *first, task, broken).Scan(&kind, &state, &class, &addressed); err != nil || kind != "operator_decision" || state != "open" || addressed != testOwnerEmail {
		var actual string
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT data::text FROM question WHERE id=$1`, *first).Scan(&actual)
		t.Fatalf("same task owner decision kind=%s state=%s class=%s addressed=%s err=%v data=%s", kind, state, class, addressed, err, actual)
	}
	if err := auditWorkStalls(e.ctx, e.app, time.Now()); err == nil || !strings.Contains(err.Error(), "injected handoff refresh failure") {
		t.Fatalf("repeat failed to retain diagnostic: %v", err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE data#>>'{stallKey,TaskID}'=$1 AND state='open' AND data->>'problemId'=$2`, task, broken).Scan(&count); err != nil || count != 1 {
		t.Fatalf("same task owner decisions=%d err=%v", count, err)
	}
}

func TestWakeRefreshFailureIsScopedScratch(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, session, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, session, run, "succeeded")
	id := "task:" + task
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,next_attempt_at) VALUES($1,'task',$2,$2,now()-interval '1 minute')`, id, task)
	err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		w, err := q.db().TaskWakeGet(q.ctx(), id)
		if err != nil {
			return err
		}
		c := &kitClaim{Key: id, Guard: []any{w.Revision}, Result: stallRefreshCallResult{err: errors.New("synthetic refresh failure")}}
		err = applyTaskWake(q, time.Now(), c)
		if err != nil {
			return err
		}
		if !q.handoffRefreshFailed[task] {
			t.Fatal("wake did not fence its failed task")
		}
		if q.handoffRefreshFailed["other"] {
			t.Fatal("wake fenced another task")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
