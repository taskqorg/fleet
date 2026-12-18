package main

import (
	"testing"
	"time"

	"fleet/coordinator/db"
)

func TestExternalHandoffStallProofAndPriorDiagnosis(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	task, session, run := newID(), newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO task(id,title,state,project_id,directed_by) VALUES($1,$1,'waiting',$2,$3)", task, project, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", session, task, project, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5)", run, task, session, project, testOwnerEmail)
	const head = "0123456789abcdef0123456789abcdef01234567"
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value) VALUES($1,'publishing:org/repo','publish_draft',$2,$3,jsonb_build_object('sourceExecutionId',$4::text,'provider','github','host','github.com','repo','org/repo','number',23,'branch','fleet/branch','headSha',$5::text))`, newID(), project, testOwnerEmail, run, head)
	lifecycleSQL(t, e, `INSERT INTO external_handoff(task_id,project_id,execution_id,provider,host,repository,pull_number,branch,head_sha,observed_at,generation,active) VALUES($1,$2,$3,'github','github.com','org/repo',23,'fleet/branch',$4,now(),1,true)`, task, project, run, head)
	lifecycleSQL(t, e, `INSERT INTO external_handoff_request(project_id,request_id,task_id,payload_sha,generation,actor) VALUES($1,'r1',$2,repeat('a',64),1,$3)`, project, task, testOwnerEmail)
	check := func(now time.Time, want bool) {
		t.Helper()
		err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			current, err := taskLoad(q, task)
			if err != nil {
				return err
			}
			ok, err := externalHandoffCoversStall(q, current, run, now)
			if err != nil {
				return err
			}
			if ok != want {
				t.Fatalf("covered=%v want=%v", ok, want)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Q-FLT-1924 shape: an operator answered the authority question. The separate
	// handoff record provides coverage; the answer is not rewritten or made personal.
	handoffQuestion := newID()
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,asked_by,asked_at,text,data,options,state,answer,answered_by,answered_at,addressed_to,updated_at,class)
	 VALUES($1,'operator_decision',$2,$3,'execution:fixture',now(),'handoff','{"escalation":"authority"}','["Finish outside Fleet","Leave draft waiting"]','answered','Finish outside Fleet','site-agents',now(),$4,now(),'owner_decision')`, handoffQuestion, project, task, testOwnerEmail)
	check(time.Now(), true)
	problem := newID()
	lifecycleSQL(t, e, `INSERT INTO problem(id,project_id,cause,source,text,data,stall_since,stall_stage)
	 VALUES($1,$2,$3,'task-recovery','expired',jsonb_build_object('taskId',$4::text,'executionId',$5::text,'stallKind','recovery_exhausted','reason','expired'),now()-interval '5 minutes','owner')`,
		problem, project, taskRecoveryCause(task, recoveryExhaustedStall), task, run)
	ask := func() string {
		t.Helper()
		var card string
		err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			p, err := q.db().ProblemGet(q.ctx(), problem)
			if err != nil {
				return err
			}
			card, err = askWorkStallDecision(q, p, "")
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return card
	}
	if card := ask(); card != "" {
		t.Fatalf("active takeover opened card %s", card)
	}
	lifecycleSQL(t, e, "UPDATE external_handoff SET observed_at=now()-interval '2 minutes' WHERE task_id=$1", task)
	if card := ask(); card == "" {
		t.Fatal("stale observation hid technical decision")
	}
	lifecycleSQL(t, e, "UPDATE external_handoff SET observed_at=now() WHERE task_id=$1", task)
	ownerProblem := newID()
	lifecycleSQL(t, e, `INSERT INTO problem(id,project_id,cause,source,text,data,stall_since,stall_stage)
	 VALUES($1,$2,$3,'task-recovery','owner only',jsonb_build_object('taskId',$4::text,'executionId',$5::text,'stallKind','recovery_exhausted','ownerOnlyReason','security','reason','owner must decide'),now()-interval '6 minutes','owner')`,
		ownerProblem, project, taskRecoveryCause(task, "owner-only-fixture"), task, run)
	var ownerCard string
	err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		p, err := q.db().ProblemGet(q.ctx(), ownerProblem)
		if err != nil {
			return err
		}
		ownerCard, err = askWorkStallDecision(q, p, "")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if ownerCard == "" {
		t.Fatal("owner-only decision was hidden")
	}
	check(time.Now().Add(2*time.Minute), false)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,asked_by,asked_at,text,data,options,state,answer,answered_by,answered_at,addressed_to,updated_at,class)
	 VALUES($1,'operator_decision',$2,$3,'fleet',now(),'bad options',jsonb_build_object('escalation','work-stall','stallActions',jsonb_build_array('diagnose'),'stallKey',jsonb_build_object('ExecutionID',$4::text,'Kind','blocked','Blocker','incomplete')),'{}','answered','diagnose',$5,now(),$5,now(),'owner_decision')`, newID(), project, task, run, testOwnerEmail)
	err = e.appStore.Read(e.ctx, nil, func(q *Request) error {
		ok, err := q.db().ExternalHandoffPriorIncompleteDiagnosis(q.ctx(), db.ExternalHandoffPriorIncompleteDiagnosisParams{ProjectID: project, TaskID: task, ExecutionID: run})
		if err != nil {
			return err
		}
		if ok {
			t.Fatal("malformed options supplied a decision")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,asked_by,asked_at,text,data,options,state,answer,answered_by,answered_at,addressed_to,updated_at,class)
	 VALUES($1,'operator_decision',$2,$3,'fleet',now(),'diagnose',jsonb_build_object('escalation','work-stall','stallActions',jsonb_build_array('diagnose','cancel'),'stallKey',jsonb_build_object('ExecutionID',$4::text,'Kind','blocked','Blocker','incomplete')),'["diagnose","cancel"]','answered','diagnose',$5,now(),$5,now(),'owner_decision')`, newID(), project, task, run, testOwnerEmail)
	err = e.appStore.Read(e.ctx, nil, func(q *Request) error {
		ok, err := q.db().ExternalHandoffPriorIncompleteDiagnosis(q.ctx(), db.ExternalHandoffPriorIncompleteDiagnosisParams{ProjectID: project, TaskID: task, ExecutionID: run})
		if err != nil {
			return err
		}
		if !ok {
			t.Fatal("answered diagnosis not found")
		}
		ok, err = q.db().ExternalHandoffPriorIncompleteDiagnosis(q.ctx(), db.ExternalHandoffPriorIncompleteDiagnosisParams{ProjectID: project, TaskID: task, ExecutionID: newID()})
		if err != nil {
			return err
		}
		if ok {
			t.Fatal("diagnosis matched different execution")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var answeredBy string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT answered_by FROM question WHERE id=$1", handoffQuestion).Scan(&answeredBy); err != nil || answeredBy != "site-agents" {
		t.Fatalf("handoff answer changed: %q %v", answeredBy, err)
	}
	newRun := newID()
	lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5)", newRun, task, session, project, testOwnerEmail)
	check(time.Now(), false)
}
