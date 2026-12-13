package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"fleet/contract"
)

func TestTerminalTaskBacklogOwnership(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state)
		VALUES ('complete-old','Complete','hello-world','completed'), ('cancel-old','Cancel','hello-world','cancelled'),
		('fail-old','Fail','hello-world','failed'), ('still-open','Open','hello-world','queued')`)
	lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id) VALUES ('legacy-close-session','cancel-old','hello-world')`)
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data) VALUES
		('complete-problem','legacy-complete','task-recovery','hello-world','Complete','{"taskId":"complete-old"}'),
		('session-problem','legacy-session','task-recovery','hello-world','Cancel','{"sessionId":"legacy-close-session"}'),
		('fail-problem','legacy-fail','task-recovery','hello-world','Fail','{"taskId":"fail-old"}'),
		('operational-problem','operations','inventory','hello-world','Inventory','{"taskId":"complete-old"}')`)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,session_id,text,data) VALUES
		('session-approval','operator_decision','hello-world',NULL,'legacy-close-session','Approval','{"approval":{}}'),
		('problem-only','operator_decision','hello-world',NULL,NULL,'Legacy','{"problemId":"complete-problem"}'),
		('nominated','operator_decision','hello-world','fail-old',NULL,'Prerequisite','{"failureAuthorityTaskId":"fail-old","escalation":"authority","problemId":"fail-problem"}'),
		('triage','operator_decision','hello-world','fail-old',NULL,'Retry','{"taskFailureTriage":{}}'),
		('explicit-open','agent_question','hello-world','still-open','legacy-close-session','Open','{}')`)
	lifecycleSQL(t, e, `UPDATE problem SET question_id='nominated' WHERE id='fail-problem'`)

	for range 2 {
		if err := reconcileTerminalTaskBacklog(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	for _, query := range []string{
		`SELECT count(*)=2 FROM question WHERE id IN ('session-approval','problem-only') AND state='withdrawn' AND data->'withdrawal'->>'reason' LIKE 'Task reached a terminal state:%'`,
		`SELECT count(*)=3 FROM question WHERE id IN ('nominated','triage','explicit-open') AND state='open'`,
		`SELECT count(*)=3 FROM problem WHERE id IN ('complete-problem','session-problem','fail-problem') AND state='closed' AND note LIKE 'Task reached a terminal state:%'`,
		`SELECT state='open' FROM problem WHERE id='operational-problem'`,
		`SELECT count(*)=1 FROM audit_log WHERE field='terminal-task-backlog'
		  AND previous::text LIKE '%4 open Problems, 3 task-recovery Problems, 2 questions including 1 approvals%'
		  AND value::text LIKE '%1 open Problems, 0 task-recovery Problems, 0 questions including 0 approvals%1 triage, 1 nominated authority%'`,
	} {
		var verified bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, query).Scan(&verified); err != nil || !verified {
			t.Fatalf("backlog readback %s: %t, %v", query, verified, err)
		}
	}
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,state,closed_at,close_reason,work)
		SELECT 'legacy-work-problem','legacy-work','task-recovery','hello-world','Legacy work','closed',now(),'cleared',' '||lower(code)||' '
		FROM task WHERE id='complete-old'`)
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		_, err := askQuestionAs(q, questionAsk{Kind: "operator_decision", ProjectID: "hello-world",
			SessionID: ptr("legacy-close-session"), Text: "Late approval", Data: jsonBytes(map[string]any{"approval": map[string]any{}})})
		var refusal *HTTPError
		if !errors.As(err, &refusal) || refusal.Code != 409 {
			return fmt.Errorf("late approval returned %v", err)
		}
		id, err := problemRaiseID(q, "task-recovery", Problem{Cause: "another-legacy-session", ProjectID: "hello-world",
			Text: "Late recovery", Data: map[string]string{"sessionId": "legacy-close-session"}})
		if err == nil && id != "" {
			return fmt.Errorf("late recovery admitted as %s", id)
		}
		if err != nil {
			return err
		}
		id, err = problemRaiseID(q, "task-recovery", Problem{Cause: "legacy-work", ProjectID: "hello-world", Text: "Late legacy reopen"})
		if err == nil && id != "" {
			return fmt.Errorf("terminal legacy Problem reopened as %s", id)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestProblemSettlesOnlyItsFleetHold(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, test := range []struct {
		name, want string
	}{
		{"sole", "queued"}, {"other", "paused"}, {"operator", "paused"}, {"active", "paused"}, {"pending", "paused"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
				id, err := problemRaiseID(q, "digest-rules", Problem{Cause: "test-hold-" + test.name, Text: test.name, AutoHeldTask: true})
				if err != nil {
					return err
				}
				p, err := q.db().ProblemGet(q.ctx(), id)
				if err != nil {
					return err
				}
				task := "(SELECT entity_id FROM entity_code WHERE code=$1 AND type='T')"
				switch test.name {
				case "operator":
					_, err = q.tx.Exec(q.ctx(), "UPDATE task SET held_by=$2 WHERE id="+task, p.Work, testOwnerEmail)
				case "other":
					_, err = q.tx.Exec(q.ctx(), "INSERT INTO entity_code(code,entity_id,type,superseded_by) SELECT 'T-LGC-981',"+task+",'T',$1", p.Work)
					if err == nil {
						_, err = q.tx.Exec(q.ctx(), "INSERT INTO problem(id,cause,source,text,work) VALUES ('other-hold','other-hold','digest-rules','Other','T-LGC-981')")
					}
				case "active":
					_, err = q.tx.Exec(q.ctx(), "INSERT INTO execution(id,kind,state,task_id,project_id) VALUES ('hold-active','agent_run','running',"+task+",'fleet')", p.Work)
				case "pending":
					_, err = q.tx.Exec(q.ctx(), "INSERT INTO session(id,task_id,project_id) SELECT 'hold-pending-session',"+task+",'fleet'", p.Work)
					if err == nil {
						_, err = q.tx.Exec(q.ctx(), "INSERT INTO queued_message(id,session_id,state,text) VALUES ('hold-pending','hold-pending-session','queued','Continue')")
					}
				}
				if err != nil {
					return err
				}
				if err := problemClose(q, p.Cause); err != nil {
					return err
				}
				var state string
				if err := q.tx.QueryRow(q.ctx(), "SELECT state::text FROM task WHERE id="+task, p.Work).Scan(&state); err != nil {
					return err
				}
				if state != test.want {
					return fmt.Errorf("hold ended in %s, want %s", state, test.want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRecoveryDecisionSurvivesReopen(t *testing.T) {
	e := openTestCoordinator(t, false)
	head := strings.Repeat("a", 40)
	for _, test := range []struct {
		name, state, change, nextHead       string
		withdrawal, recordHead, expectReuse bool
	}{
		{"legacy withdrawn", "withdrawn", "github:github.com/invented/repo#7", head, true, true, true},
		{"legacy answered", "answered", "github:github.com/invented/repo#7", head, false, true, true},
		{"unknown earlier head", "withdrawn", "github:github.com/invented/repo#7", head, true, false, false},
		{"different head", "withdrawn", "github:github.com/invented/repo#7", strings.Repeat("b", 40), true, true, false},
		{"different repository", "answered", "github:github.com/invented/other#7", head, false, true, false},
		{"internal supersession", "withdrawn", "github:github.com/invented/repo#7", head, false, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			task, problem, prior := newID(), newID(), newID()
			cause := taskRecoveryCause(task, deliveryRecoveryCause)
			lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id) VALUES ($1,'Delivery recovery','hello-world')`, task)
			lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,reopened) VALUES
				($1,$2,'task-recovery','hello-world','Delivery recovery',jsonb_build_object('taskId',$3::text,'change',$4::text,'head',$5::text),2)`,
				problem, cause, task, test.change, test.nextHead)
			if !test.recordHead {
				run := newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,task_id,project_id,state)
					VALUES ($1,'agent_run',$2,'hello-world','succeeded')`, run, task)
				if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
					return audit(q, "publishing:invented/repo", "status", nil, doc{
						"sourceExecutionId": run, "provider": "github", "host": "github.com",
						"number": "7", "state": "open", "headSha": head,
					}, auditExtra{ProjectID: ptr("hello-world")})
				}); err != nil {
					t.Fatal(err)
				}
			}
			text := "Decide github:github.com/invented/repo#7"
			if test.recordHead {
				text += " at " + head
			}
			data := doc{"problemId": problem, "notifyCycle": 1}
			if test.withdrawal {
				data["withdrawal"] = doc{"actor": testOwnerEmail, "reason": "Operator withdrew its premise"}
			}
			lifecycleSQL(t, e, `INSERT INTO question (id,kind,project_id,text,state,data)
				VALUES ($1,'operator_decision','hello-world',$2,$3,$4)`, prior, text, test.state, jsonBytes(data))
			if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
				p, err := q.db().ProblemGet(q.ctx(), problem)
				if err != nil {
					return err
				}
				reply, err := createProblemDecision(q, p, questionAsk{Kind: "operator_decision", ProjectID: "hello-world",
					Text: "Decide how to proceed", Data: jsonBytes(doc{"escalation": "authority", "problemId": problem})}, "")
				if err == nil && (reply.QuestionId == prior) != test.expectReuse {
					err = fmt.Errorf("reused=%t, want %t", reply.QuestionId == prior, test.expectReuse)
				}
				if err == nil && test.state == "withdrawn" && test.nextHead != head {
					row, readErr := resolveQuestionForAnswer(q, prior)
					if readErr != nil || row.ID != prior {
						return fmt.Errorf("late answer moved across heads to %s: %v", row.ID, readErr)
					}
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFailedTaskKeepsItsNominatedAuthorityDecision(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, session, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, session, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id='hello-world',state='waiting',wait_reason='awaiting recovery' WHERE id=$1`, task)
	problem, authority := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data) VALUES
		($1,$2,'task-recovery','hello-world','Missing prerequisite',jsonb_build_object('taskId',$3::text,'executionId',$4::text))`,
		problem, taskRecoveryCause(task, "worker_incomplete"), task, run)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,project_id,text,data) VALUES
		($1,'operator_decision',$2,'hello-world','Authorize prerequisite',jsonb_build_object('problemId',$3::text,'escalation','authority')),
		('obsolete-failure-choice','operator_decision',$2,'hello-world','An obsolete decision','{}')`, authority, task, problem)
	lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, problem, authority)
	var result contract.ProblemRecoverReply
	e.opInto(t, "problem_recover", doc{"id": problem, "action": "fail", "reason": "Retry requires the nominated approval.", "authorityQuestionId": authority},
		e.ownerHeaders(), &result)
	if result.Problem.State != "closed" || !strings.Contains(result.Problem.Note, "terminal state: failed") ||
		!strings.Contains(result.Problem.Note, "Retry requires the nominated approval.") {
		t.Fatalf("Problem did not retain its terminal and operator reasons: %+v", result.Problem)
	}
	var detail contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &detail)
	if detail.State != "failed" {
		t.Fatalf("task reached %s", detail.State)
	}
	for _, card := range detail.Questions {
		if (card.State == "open") != (card.Id == authority) {
			t.Fatalf("wrong open decision after failure: %+v", card)
		}
	}
}

func TestAuditLinkedUnlinkedDecisionSuppressesGenericRecovery(t *testing.T) {
	e := openTestCoordinator(t, false)
	const task, problem, prior = "audit-recovery-task", "audit-recovery-problem", "audit-recovery-question"
	const change = "github:github.com/invented/repo#7"
	head := strings.Repeat("a", 40)
	cause := taskRecoveryCause(task, deliveryRecoveryCause)
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id) VALUES ($1,'Recovery','hello-world')`, task)
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,reopened) VALUES
		($1,$2,'task-recovery','hello-world','Reopened',jsonb_build_object('taskId',$3::text,'change',$4::text,'head',$5::text),2)`,
		problem, cause, task, change, head)
	lifecycleSQL(t, e, `INSERT INTO question (id,kind,project_id,text,state,answer)
		VALUES ($1,'operator_decision','hello-world','Decide what to do','answered','Reopen')`, prior)
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		if err := audit(q, "task:"+task, "delivery-closed-decision", nil,
			closedChangeRecord{Change: change, Head: head, QuestionID: prior, Action: closedActionReopen}, auditExtra{ProjectID: ptr("hello-world")}); err != nil {
			return err
		}
		p, err := q.db().ProblemGet(q.ctx(), problem)
		if err != nil {
			return err
		}
		ask := questionAsk{Kind: "operator_decision", ProjectID: "hello-world", Text: "Generic recovery escalation",
			Data: jsonBytes(doc{"problemId": problem, "escalation": "authority"})}
		reply, err := createProblemDecision(q, p, ask, "")
		if err == nil && reply.QuestionId != prior {
			return fmt.Errorf("generic escalation opened %s instead of reusing %s", reply.QuestionId, prior)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGenericRecoveryDecisionYieldsToSpecificBlocker(t *testing.T) {
	e := openTestCoordinator(t, false)
	head := strings.Repeat("a", 40)
	const change = "github:github.com/invented/repo#7"
	const task, problem, specific = "generic-yields", "generic-problem", "specific-blocker"
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id) VALUES ($1,'Task with a specific blocker','hello-world')`, task)
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data) VALUES
		($1,$2,'task-recovery','hello-world','Recovery',jsonb_build_object('taskId',$3::text,'change',$4::text,'head',$5::text))`,
		problem, taskRecoveryCause(task, "result"), task, change, head)
	ask := func() string {
		t.Helper()
		var id string
		if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
			p, err := q.db().ProblemGet(q.ctx(), problem)
			if err != nil {
				return err
			}
			reply, err := createProblemDecision(q, p, questionAsk{ID: newID(), Kind: "operator_decision", ProjectID: "hello-world",
				Text: "Generic duty escalation", Data: jsonBytes(doc{"problemId": problem, "escalation": "product"})}, "")
			id = reply.QuestionId
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	generic := ask()
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,data) VALUES
		('displaced-specific','operator_decision','hello-world',$1,'Older specific decision',$2)`, task,
		jsonBytes(doc{"problemId": problem, "deliveryPremise": deliveryQuestionPremise{Change: change, Head: strings.Repeat("b", 40), Number: "7"}}))
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,state,closed_at,close_reason,question_id)
		VALUES ('different-closed-problem','unrelated-delivery','task-recovery','hello-world','Old Problem','closed',now(),'cleared',NULL)`)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,data) VALUES
		('closed-problem-specific','operator_decision','hello-world',$1,'Stale decision on another Problem',$2)`, task,
		jsonBytes(doc{"problemId": "different-closed-problem", "deliveryPremise": deliveryQuestionPremise{Change: change, Head: head, Number: "7"}}))
	lifecycleSQL(t, e, "UPDATE problem SET question_id='closed-problem-specific' WHERE id='different-closed-problem'")
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,data) VALUES
		($1,'agent_question','hello-world',$2,'Specific authority blocker','{"blocker":"authority"}')`, specific, task)
	if got := ask(); got != specific {
		t.Fatalf("generic escalation returned %q, want %q", got, specific)
	}
	var genericState, specificState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT state FROM question WHERE id=$1), (SELECT state FROM question WHERE id=$2)`, generic, specific).
		Scan(&genericState, &specificState); err != nil || genericState != "withdrawn" || specificState != "open" {
		t.Fatalf("decision states: generic %q, specific %q, error %v", genericState, specificState, err)
	}
}
