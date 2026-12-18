package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestTaskProgressReviewAdmission(t *testing.T) {
	e, taskID, writerExec, writerSession, _ := budgetReviewFixture(t, testOwnerEmail)
	const head = "71bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90"
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryMu.Unlock()
	t.Cleanup(func() { deliveryMu.Lock(); deliveryLast = saved; deliveryMu.Unlock() })
	check := func(s agentSession) (*taskProgressAdmission, error) {
		var result *taskProgressAdmission
		err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			task, err := q.db().TaskGet(q.ctx(), taskID)
			if err != nil {
				return err
			}
			// This test exercises owner/author rules independently of stale-source refusal.
			deliveryMu.Lock()
			deliveryLast = deliveryState{repos: map[string]*deliveryRepo{}}
			deliveryMu.Unlock()
			pr, open, err := liveReviewConvergencePR(q, taskID, fleetReviewProject)
			if err != nil {
				return err
			}
			if open && pr.Number > 0 {
				now := time.Now().UTC()
				deliveryMu.Lock()
				deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"fixture": {projects: []string{fleetReviewProject}, ci: deliveryEvidence{OpenListStartedAt: now, OpenListReadAt: now, ReadAt: now}, items: []contract.DeliveryItem{{ProjectId: fleetReviewProject, Provider: ptr(pr.Provider), Host: ptr(pr.Host), Repo: pr.Repo, Number: pr.Number, Branch: ptr(pr.Branch), HeadSha: ptr(pr.HeadSha), Stage: contract.DeliveryStagePrOpen}}}}}
				deliveryMu.Unlock()
			}
			result, err = taskProgressReviewAdmission(q, &s, task)
			return err
		})
		return result, err
	}
	rev := agentSession{ID: "progress-review", ProjectID: fleetReviewProject, ReviewTaskID: taskID, ReviewHead: head, Role: "reviewer", CreatedBySessionID: writerSession}
	if p, err := check(rev); err != nil || p != nil {
		t.Fatalf("unpublished head: %v %v", p, err)
	}
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, at, actor, target, field, value, project_id)
 VALUES ('progress-publish', now(), 'system', 'publishing:gradus/cyprusbz-next', 'publish_draft', $1::jsonb, $2)`,
		jsonBytes(doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": "gradus/cyprusbz-next", "number": 216,
			"branch": "fleet/" + writerSession, "baseBranch": "main", "headSha": head, "state": "OPEN", "outcome": "completed", "sourceExecutionId": writerExec}), fleetReviewProject)
	wrong := rev
	wrong.ReviewHead = strings.Repeat("f", 40)
	if p, err := check(wrong); err != nil || p != nil {
		t.Fatalf("wrong head: %v %v", p, err)
	}
	other := agentSession{ID: "other-writer", ProjectID: fleetReviewProject, TaskID: taskID}
	if p, err := check(other); err != nil || p != nil {
		t.Fatalf("unrelated writer: %v %v", p, err)
	}
	otherRev := rev
	otherRev.CreatedBySessionID = "other-writer"
	if p, err := check(otherRev); err != nil || p != nil {
		t.Fatalf("unrelated reviewer: %v %v", p, err)
	}
	p, err := check(rev)
	if err != nil || p == nil || p.Kind != "review" || p.Head != head || !strings.Contains(p.Evidence, "reviewer-checkout:"+head) {
		t.Fatalf("published head: %v %v", p, err)
	}
	err = e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := q.db().TaskGet(q.ctx(), taskID)
		if err != nil {
			return err
		}
		return recordTaskRunBudgetReached(q, &taskRunBudgetPending{task: task, progress: p}, "progress-review-execution")
	})
	if err != nil {
		t.Fatal(err)
	}
	if p, err := check(rev); err != nil || p != nil {
		t.Fatalf("repeat: %v %v", p, err)
	}
	var auditCount int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (value->>'count')::bigint FROM audit_log WHERE target=$1 AND field='run-budget-progress'`, "task:"+taskID).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("progress count %d: %v", auditCount, err)
	}
	writer := agentSession{ID: writerSession, ProjectID: fleetReviewProject, TaskID: taskID}
	if p, err := check(writer); err != nil || p == nil || p.Kind != "writer-request-review" {
		t.Fatalf("writer for review: %v %v", p, err)
	}
	const nextHead = "b2bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90"
	lifecycleSQL(t, e, `INSERT INTO audit_log (id,at,actor,target,field,value,project_id) VALUES ('progress-status',now()+interval '1 second','system','publishing:gradus/cyprusbz-next','status',$1::jsonb,$2)`, jsonBytes(doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": "gradus/cyprusbz-next", "number": 216, "branch": "fleet/" + writerSession, "headSha": nextHead, "state": "OPEN", "outcome": "completed"}), fleetReviewProject)
	if p, err := check(writer); err != nil || p != nil {
		t.Fatalf("unrecognized push: %v %v", p, err)
	}
	lifecycleSQL(t, e, `INSERT INTO audit_log (id,at,actor,target,field,value,project_id) VALUES ('progress-intent',now(),'system',$1,'publishing_intent',$2::jsonb,$3)`, "execution:"+writerExec, jsonBytes(doc{"branch": "fleet/" + writerSession, "head": nextHead, "number": "216", "action": "publish_draft"}), fleetReviewProject)
	if p, err := check(writer); err != nil || p != nil {
		t.Fatalf("fixed GitHub App intent authorized an unrelated GitLab repository: %v %v", p, err)
	}
	revNext := rev
	revNext.ReviewHead = nextHead
	if p, err := check(revNext); err != nil || p != nil {
		t.Fatalf("unpublished reviewer: %v %v", p, err)
	}
	lifecycleSQL(t, e, `DELETE FROM audit_log WHERE id IN ('progress-status','progress-intent')`)
	// An unrelated authority choice with the same display label is not a run-budget refusal.
	lifecycleSQL(t, e, `INSERT INTO question (id, kind, state, text, project_id, task_id, options, answer, answered_at, data)
        VALUES ('progress-unrelated','operator_decision','answered','other',$1,$2,'["Keep the task paused","Release"]'::jsonb,'Keep the task paused',now()+interval '1 second','{"escalation":"authority"}')`, fleetReviewProject, taskID)
	if p, err := check(writer); err != nil || p == nil || p.Kind != "writer-request-review" {
		t.Fatalf("unrelated choice declined: %v %v", p, err)
	}
	lifecycleSQL(t, e, `DELETE FROM question WHERE id='progress-unrelated'`)
	lifecycleSQL(t, e, `INSERT INTO question (id, kind, state, text, project_id, task_id, options, answer, answered_at, data)
        VALUES ('progress-decline','operator_decision','answered','stop',$1,$2,'["Allow one writer turn","Allow one exact-head review","Keep the task paused"]'::jsonb,'Keep the task paused',now()+interval '1 second','{"escalation":"authority"}')`, fleetReviewProject, taskID)
	if p, err := check(writer); err != nil || p != nil {
		t.Fatalf("owner declined: %v %v", p, err)
	}
	// A fresh publication receipt of the same head does not expire the refusal.
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,session_id,task_id) SELECT 'progress-exec-b','agent_run','succeeded',project_id,session_id,task_id FROM execution WHERE id=$1`, writerExec)
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, at, actor, target, field, value, project_id)
 VALUES ('progress-republish', now()+interval '5 seconds', 'system', 'publishing:gradus/cyprusbz-next', 'publish_draft', $1::jsonb, $2)`,
		jsonBytes(doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": "gradus/cyprusbz-next", "number": 216,
			"branch": "fleet/" + writerSession, "baseBranch": "main", "headSha": head, "state": "OPEN", "outcome": "completed", "sourceExecutionId": "progress-exec-b"}), fleetReviewProject)
	if p, err := check(writer); err != nil || p != nil {
		t.Fatalf("refusal expired on a newer receipt: %v %v", p, err)
	}
	lifecycleSQL(t, e, `DELETE FROM audit_log WHERE id='progress-republish'`)
	lifecycleSQL(t, e, `DELETE FROM execution WHERE id='progress-exec-b'`)
	lifecycleSQL(t, e, `DELETE FROM question WHERE id='progress-decline'`)
	// A refusal binds to the head its decision names: one naming another head does not block this one.
	lifecycleSQL(t, e, `INSERT INTO question (id, kind, state, text, project_id, task_id, options, answer, answered_at, data)
        VALUES ('progress-other-head','operator_decision','answered','Review aaaaaaaa1 is draft',$1,$2,'["Allow one exact-head review","Keep the task paused"]'::jsonb,'Keep the task paused',now()+interval '1 second','{"escalation":"authority"}')`, fleetReviewProject, taskID)
	lifecycleSQL(t, e, `DELETE FROM question WHERE id='progress-decline'`)
	if p, err := check(writer); err != nil || p == nil {
		t.Fatalf("refusal of another head blocked this head: %v %v", p, err)
	}
	lifecycleSQL(t, e, `UPDATE question SET text='Review 71bf09e8 is draft' WHERE id='progress-other-head'`)
	if p, err := check(writer); err != nil || p != nil {
		t.Fatalf("refusal naming this head ignored: %v %v", p, err)
	}
	// Digits alone (a build number) name no head: the refusal keeps binding to the head current when answered.
	lifecycleSQL(t, e, `UPDATE question SET text='Build 20261215 is draft' WHERE id='progress-other-head'`)
	if p, err := check(writer); err != nil || p != nil {
		t.Fatalf("refusal with a build number ignored: %v %v", p, err)
	}
	// A refusal of PR 216 does not block the same head published later in PR 217.
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, at, actor, target, field, value, project_id)
 VALUES ('progress-other-pr', now()+interval '5 seconds', 'system', 'publishing:gradus/cyprusbz-next', 'publish_draft', $1::jsonb, $2)`,
		jsonBytes(doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": "gradus/cyprusbz-next", "number": 217,
			"branch": "fleet/" + writerSession, "baseBranch": "main", "headSha": head, "state": "OPEN", "outcome": "completed", "sourceExecutionId": writerExec}), fleetReviewProject)
	if p, err := check(writer); err != nil || p == nil {
		t.Fatalf("refusal of another PR blocked this one: %v %v", p, err)
	}
	lifecycleSQL(t, e, `DELETE FROM audit_log WHERE id='progress-other-pr'`)
	lifecycleSQL(t, e, `DELETE FROM question WHERE id='progress-other-head'`)
	// Only an open task continues.
	lifecycleSQL(t, e, `UPDATE task SET state='completed' WHERE id=$1`, taskID)
	if p, err := check(writer); err != nil || p != nil {
		t.Fatalf("finished task admitted: %v %v", p, err)
	}
	lifecycleSQL(t, e, `UPDATE task SET state='in_progress' WHERE id=$1`, taskID)
	// A session superseded by a fresh writer is not the current author.
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,task_id,payload) VALUES ('progress-fresh-writer',$1,$2,'{"startBaseBranch":"main"}'::jsonb)`, fleetReviewProject, taskID)
	if p, err := check(writer); err != nil || p != nil {
		t.Fatalf("superseded author admitted: %v %v", p, err)
	}
	lifecycleSQL(t, e, `DELETE FROM session WHERE id='progress-fresh-writer'`)
	// A pause or Hold keeps its authority.
	lifecycleSQL(t, e, `UPDATE task SET held_by='owner' WHERE id=$1`, taskID)
	if p, err := check(writer); err != nil || p != nil {
		t.Fatalf("held task admitted: %v %v", p, err)
	}
	lifecycleSQL(t, e, `UPDATE task SET held_by=NULL WHERE id=$1`, taskID)
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,created_by_session_id,payload) VALUES ('prior-review',$1,$2,$3::jsonb)`, fleetReviewProject, writerSession,
		jsonBytes(doc{"reviewTaskId": taskID, "reviewHead": head, "role": "reviewer"}))
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,session_id,review_task_id) VALUES ('prior-review-execution','agent_run','succeeded',$1,'prior-review',$2)`, fleetReviewProject, taskID)
	if p, err := check(writer); err != nil || p != nil {
		t.Fatalf("review exists but no passing result: %v %v", p, err)
	}
	lifecycleSQL(t, e, `DELETE FROM execution WHERE id='prior-review-execution'`)
	lifecycleSQL(t, e, `DELETE FROM session WHERE id='prior-review'`)
	reviewExec, _ := seedReviewRound(t, e, taskID, writerSession, writerExec, head, reviewPass, "passing", time.Now(), true)
	if p, err := check(writer); err != nil || p == nil || p.Kind != "writer" ||
		!strings.Contains(p.Evidence, "head:"+head) || !strings.Contains(p.Evidence, "reviewer-checkout:"+head) {
		t.Fatalf("passed review: %+v %v", p, err)
	}
	// An ineligible earlier result must not hide a later eligible stored Pass.
	otherPass, _ := seedReviewRound(t, e, taskID, writerSession, writerExec, head, reviewPass, "second pass", time.Now(), true)
	first, second := reviewExec, otherPass
	if first > second {
		first, second = second, first
	}
	lifecycleSQL(t, e, `UPDATE session SET payload=payload || '{"branch":true}'::jsonb WHERE id=(SELECT session_id FROM execution WHERE id=$1)`, first)
	if p, err := check(writer); err != nil || p == nil || !strings.Contains(p.Evidence, second) {
		t.Fatalf("later valid Pass: %v %v", p, err)
	}
	lifecycleSQL(t, e, `DELETE FROM review_result_work WHERE execution_id=$1`, otherPass)
	lifecycleSQL(t, e, `UPDATE session SET payload=payload || '{"branch":false}'::jsonb WHERE id=(SELECT session_id FROM execution WHERE id=$1)`, reviewExec)
	// A report naming a head other than the reviewer's bound checkout is no evidence.
	lifecycleSQL(t, e, `UPDATE session SET payload=payload || jsonb_build_object('reviewHead',$2::text) WHERE id=(SELECT session_id FROM execution WHERE id=$1)`, reviewExec, strings.Repeat("e", 40))
	if p, err := check(writer); err != nil || p != nil && p.Kind == "writer" {
		t.Fatalf("mismatched reviewer checkout accepted: %v %v", p, err)
	}
	lifecycleSQL(t, e, `UPDATE session SET payload=payload || jsonb_build_object('reviewHead',$2::text) WHERE id=(SELECT session_id FROM execution WHERE id=$1)`, reviewExec, head)
	otherTask, _, _ := seedWriterTask(t, e, "Another task", "Another outcome")
	for _, tc := range []struct{ name, sql string }{
		{"no binding", `UPDATE execution SET task_id=NULL, review_task_id=NULL WHERE id=$1`},
		{"conflicting execution task", `UPDATE execution SET task_id=$2 WHERE id=$1`},
		{"conflicting execution review task", `UPDATE execution SET review_task_id=$2 WHERE id=$1`},
		{"conflicting session task", `UPDATE session SET task_id=$2 WHERE id=(SELECT session_id FROM execution WHERE id=$1)`},
		{"conflicting session review task", `UPDATE session SET payload=payload || jsonb_build_object('reviewTaskId',$2::text) WHERE id=(SELECT session_id FROM execution WHERE id=$1)`},
	} {
		lifecycleSQL(t, e, `UPDATE execution SET task_id=$2, review_task_id=NULL WHERE id=$1`, reviewExec, taskID)
		lifecycleSQL(t, e, `UPDATE session SET task_id=$2, payload=payload - 'reviewTaskId' WHERE id=(SELECT session_id FROM execution WHERE id=$1)`, reviewExec, taskID)
		if tc.name == "no binding" {
			lifecycleSQL(t, e, `UPDATE session SET task_id=NULL WHERE id=(SELECT session_id FROM execution WHERE id=$1)`, reviewExec)
			lifecycleSQL(t, e, tc.sql, reviewExec)
		} else {
			lifecycleSQL(t, e, tc.sql, reviewExec, otherTask)
		}
		if p, err := check(writer); err != nil || p != nil && p.Kind == "writer" {
			t.Fatalf("%s accepted review: %v %v", tc.name, p, err)
		}
	}
}

func TestTaskProgressInputPreservesMessageAndPurpose(t *testing.T) {
	for _, kind := range []string{"writer-request-review", "writer", "review"} {
		result := taskProgressInput("Original owner message", &taskProgressAdmission{Kind: kind, Head: "abc1234"})
		if !strings.HasPrefix(result, "Original owner message") || !strings.Contains(result, "abc1234") || !strings.Contains(result, "review") {
			t.Fatalf("%s: %q", kind, result)
		}
	}
}

func TestTaskProgressRealReviewerAdmission(t *testing.T) {
	e, taskID, writer, session, _ := budgetReviewFixture(t, testOwnerEmail)
	const head = "71bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90"
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,actor,target,field,value,project_id) VALUES('progress-real-publish','system','publishing:gradus/cyprusbz-next','publish_draft',$1::jsonb,$2)`, jsonBytes(doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": "gradus/cyprusbz-next", "number": 216, "branch": "fleet/" + session, "headSha": head, "state": "OPEN", "outcome": "completed", "sourceExecutionId": writer}), fleetReviewProject)
	branch := "fleet/" + session
	now := time.Now().UTC()
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"fixture": {projects: []string{fleetReviewProject}, ci: deliveryEvidence{OpenListStartedAt: now, OpenListReadAt: now, ReadAt: now}, items: []contract.DeliveryItem{{ProjectId: fleetReviewProject, Provider: ptr("gitlab"), Host: ptr("gitlab.ufobe.com"), Repo: "gradus/cyprusbz-next", Number: 216, Branch: &branch, HeadSha: ptr(head), Stage: contract.DeliveryStagePrOpen}}}}}
	deliveryMu.Unlock()
	t.Cleanup(func() { deliveryMu.Lock(); deliveryLast = saved; deliveryMu.Unlock() })
	var admitted agentExecution
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		s := agentSession{ID: "progress-real-reviewer", CreatedAt: nowMs(), ProjectID: fleetReviewProject, ReviewTaskID: taskID, ReviewHead: head, CreatedBySessionID: session, Role: "reviewer", Access: "read", Branch: ptr(false), DirectedBy: testOwnerEmail, AgentConfig: jsonBytes(doc{"id": "claude-reviewer", "harness": "claude"})}
		if err := sessionPut(q, &s); err != nil {
			return err
		}
		var err error
		admitted, err = agentEnqueue(q, &s, "Original request", "progress-real-request", nil, nil, "", nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if admitted.Dispatch == nil || !strings.Contains(admitted.Dispatch.Input, head) || !strings.HasPrefix(admitted.Dispatch.Input, "Original request") {
		t.Fatalf("dispatch input: %+v", admitted.Dispatch)
	}
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='run-budget-progress' AND value->>'head'=$2 AND value->>'executionId'=$3`, "task:"+taskID, head, admitted.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("audit=%d: %v", n, err)
	}
	var message string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM message WHERE execution_id=$1`, admitted.ID).Scan(&message); err != nil || message != "Original request" {
		t.Fatalf("message=%q: %v", message, err)
	}
}

func TestTaskProgressRefreshesProblemAtomically(t *testing.T) {
	e, taskID, _, _, _ := budgetReviewFixture(t, testOwnerEmail)
	cause := taskRunBudgetCause(taskID)
	progress := func(fail bool) error {
		return e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			task, err := q.db().TaskGet(q.ctx(), taskID)
			if err != nil {
				return err
			}
			if err := recordTaskRunBudgetReached(q, &taskRunBudgetPending{task: task, count: 6, budget: 6, progress: &taskProgressAdmission{Kind: "review", Head: strings.Repeat("a", 40)}}, "progress-problem-execution"); err != nil {
				return err
			}
			if fail {
				return errors.New("rollback")
			}
			return nil
		})
	}
	count := func() (string, int) {
		var state string
		var n int
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(max(state),''), count(*) FROM problem WHERE cause=$1`, cause).Scan(&state, &n)
		return state, n
	}
	audits := func() int {
		var n int
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='run-budget-progress'`, "task:"+taskID).Scan(&n)
		return n
	}
	// An open Problem shows the live count; a rolled-back admission changes neither.
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := q.db().TaskGet(q.ctx(), taskID)
		if err != nil {
			return err
		}
		return raiseTaskRunBudgetProblem(q, task, 6, 6, "seed", false)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := progress(true); err == nil {
		t.Fatal("rollback expected")
	}
	if audits() != 0 {
		t.Fatalf("rolled-back admission left an audit: %d", audits())
	}
	var data string
	read := func() string {
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT data::text FROM problem WHERE cause=$1 AND state='open'`, cause).Scan(&data)
		return data
	}
	if !strings.Contains(read(), `"count": 6`) {
		t.Fatalf("rollback changed the Problem: %s", data)
	}
	if err := progress(false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read(), `"count": 7`) || audits() != 1 {
		t.Fatalf("open Problem not refreshed: %s audits %d", data, audits())
	}
	// A closed Problem stays closed.
	lifecycleSQL(t, e, `UPDATE problem SET state='closed', closed_at=now() WHERE cause=$1`, cause)
	if err := progress(false); err != nil {
		t.Fatal(err)
	}
	if st, n := count(); st != "closed" || n != 1 {
		t.Fatalf("closed Problem reopened: %s %d", st, n)
	}
}

func TestTaskProgressRefusalBindsRepositoryAndRelay(t *testing.T) {
	e, taskID, writer, session, _ := budgetReviewFixture(t, testOwnerEmail)
	const head = "71bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90"
	const newHead = "b2bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90"
	branch := "fleet/" + session
	receipt := func(id, repo, sha, at string) {
		lifecycleSQL(t, e, `INSERT INTO audit_log(id,at,actor,target,field,value,project_id) VALUES($1,now()+$2::interval,'system','publishing:test','publish_draft',$3::jsonb,$4)`, id, at, jsonBytes(doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": repo, "number": 216, "branch": branch, "headSha": sha, "outcome": "completed", "sourceExecutionId": writer}), fleetReviewProject)
	}
	receipt("repo-a", "repo/a", head, "-5 minutes")
	receipt("repo-b", "repo/b", head, "-4 minutes")
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,text,project_id,task_id,options,answer,answered_at,data) VALUES ('refusal-case','operator_decision','answered','stop',$1,$2,'["Allow one writer turn","Keep paused"]'::jsonb,'Keep paused',now()-interval '1 minute','{"escalation":"authority"}')`, fleetReviewProject, taskID)
	declined := func(repo, sha string) bool {
		var yes bool
		err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			var err error
			yes, err = q.db().TaskProgressOwnerDeclined(q.ctx(), db.TaskProgressOwnerDeclinedParams{TaskID: taskID, Repo: repo, Number: "216", Branch: branch, HeadSha: sha, Provider: "gitlab", Host: "gitlab.ufobe.com"})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return yes
	}
	if declined("repo/a", head) || !declined("repo/b", head) {
		t.Fatal("refusal crossed repository")
	}
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,at,actor,target,field,value,project_id) VALUES ('unnumbered',now()-interval '2 minutes','system',$1,'publishing_intent',$2::jsonb,$3)`, "execution:"+writer, jsonBytes(doc{"action": "publish_draft", "branch": branch, "head": newHead}), fleetReviewProject)
	if !declined("repo/b", head) {
		t.Fatal("unnumbered intent hid refusal")
	}
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,project_id,kind,status,handed_out,payload,updated_at) VALUES ('relay', $1,$2,'publishing','completed',true,$3::jsonb,now()-interval '90 seconds')`, writer, fleetReviewProject, jsonBytes(doc{"payload": doc{"sourceExecutionId": writer, "action": "publish_draft", "branch": branch, "expectedHeadSha": newHead, "repo": "repo/b", "provider": "gitlab", "host": "gitlab.ufobe.com"}}))
	if !declined("repo/b", newHead) || declined("repo/b", head) {
		t.Fatal("handed out relay not bound to refusal")
	}
	lifecycleSQL(t, e, `UPDATE command SET updated_at=now() WHERE id='relay'`)
	if !declined("repo/b", newHead) {
		t.Fatal("ambiguous relay timing bypassed refusal")
	}
	lifecycleSQL(t, e, `UPDATE question SET text=$1 WHERE id='refusal-case'`, "Stop at head "+newHead[:8])
	if !declined("repo/b", newHead) || declined("repo/b", head) {
		t.Fatal("short named relay head not respected")
	}
	lifecycleSQL(t, e, `UPDATE question SET text=$1 WHERE id='refusal-case'`, "Stop at head "+head)
	if declined("repo/b", newHead) || !declined("repo/b", head) {
		t.Fatal("named head not respected")
	}
	lifecycleSQL(t, e, `UPDATE question SET text='stop' WHERE id='refusal-case'`)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,data) VALUES ('relay-host-job','host_job','succeeded',$1,jsonb_build_object('createdAt',(extract(epoch from now())*1000)::bigint))`, fleetReviewProject)
	lifecycleSQL(t, e, `UPDATE command SET execution_id='relay-host-job' WHERE id='relay'`)
	receipt("new-receipt", "repo/b", newHead, "-30 seconds")
	if declined("repo/b", newHead) {
		t.Fatal("relay job created after refusal was treated as ambiguous")
	}
	lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_build_object('createdAt',(extract(epoch from now()-interval '2 minutes')*1000)::bigint) WHERE id='relay-host-job'`)
	for _, field := range []string{"repo", "host", "provider", "number"} {
		lifecycleSQL(t, e, `UPDATE command SET payload=jsonb_set(payload,ARRAY['payload',$1],to_jsonb($2::text)) WHERE id='relay'`, field, "unrelated")
		if declined("repo/b", newHead) {
			t.Fatalf("relay with unrelated %s bound refusal", field)
		}
		value := map[string]string{"repo": "repo/b", "host": "gitlab.ufobe.com", "provider": "gitlab", "number": "216"}[field]
		lifecycleSQL(t, e, `UPDATE command SET payload=jsonb_set(payload,ARRAY['payload',$1],to_jsonb($2::text)) WHERE id='relay'`, field, value)
	}
	if !declined("repo/b", newHead) {
		t.Fatal("matching earlier job must remain ambiguous")
	}
}

func TestTaskProgressRefusalDirectAppIntent(t *testing.T) {
	e, taskID, writer, session, _ := budgetReviewFixture(t, testOwnerEmail)
	const a = "71bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90"
	const b = "b2bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90"
	branch := "fleet/" + session
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,at,actor,target,field,value,project_id) VALUES ('direct-receipt',now()-interval '4 minutes','system','publishing:taskqorg/fleet','publish_draft',$1::jsonb,$2)`, jsonBytes(doc{"provider": "github", "host": "github.com", "repo": "taskqorg/fleet", "number": 216, "branch": branch, "headSha": a, "outcome": "completed", "sourceExecutionId": writer}), fleetReviewProject)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,project_id,kind,status,handed_out,payload) VALUES ('direct-start',$1,$2,$3,'start','started',true,'{}')`, writer, session, fleetReviewProject)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,at,actor,target,field,value,project_id) VALUES ('direct-intent',now()-interval '2 minutes','system',$1,'publishing_intent',$2::jsonb,$3)`, "execution:"+writer, jsonBytes(doc{"action": "republish_draft", "commandId": "direct-start", "branch": branch, "number": "216", "head": b}), fleetReviewProject)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,text,project_id,task_id,options,answer,answered_at,data) VALUES ('direct-refusal','operator_decision','answered','stop',$1,$2,'["Allow one writer turn","Keep paused"]'::jsonb,'Keep paused',now()-interval '1 minute','{"escalation":"authority"}')`, fleetReviewProject, taskID)
	declined := func(repo, sha string) bool {
		var yes bool
		err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			var err error
			yes, err = q.db().TaskProgressOwnerDeclined(q.ctx(), db.TaskProgressOwnerDeclinedParams{TaskID: taskID, Repo: repo, Number: "216", Branch: branch, HeadSha: sha, Provider: "github", Host: "github.com"})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return yes
	}
	if !declined("taskqorg/fleet", b) || declined("taskqorg/fleet", a) || declined("other/repo", b) {
		t.Fatal("direct App intent refusal bound incorrectly")
	}
	lifecycleSQL(t, e, `UPDATE command SET kind='input' WHERE id='direct-start'`)
	if !declined("taskqorg/fleet", b) {
		t.Fatal("input command intent was ignored")
	}
}

func TestTaskProgressAuthorizationBindsRepoAndPR(t *testing.T) {
	e, taskID, writer, session, _ := budgetReviewFixture(t, testOwnerEmail)
	const head = "b2bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90"
	branch := "fleet/" + session
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,at,actor,target,field,value,project_id) VALUES ('scoped-intent',now(),'system',$1,'publishing_intent',$2::jsonb,$3)`, "execution:"+writer, jsonBytes(doc{"action": "republish_draft", "branch": branch, "number": "216", "head": head}), fleetReviewProject)
	check := func(provider, host, repo, number string) bool {
		var ok bool
		err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			var err error
			ok, err = q.db().TaskProgressAuthorizedHead(q.ctx(), db.TaskProgressAuthorizedHeadParams{TaskID: taskID, WriterSessionID: session, Branch: branch, HeadSha: head, Number: number, Provider: provider, Host: host, Repo: repo})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !check("github", "github.com", "taskqorg/fleet", "216") {
		t.Fatal("matching direct intent denied")
	}
	if check("gitlab", "gitlab.ufobe.com", "gradus/cyprusbz-next", "216") || check("github", "github.com", "other/repo", "216") || check("github", "github.com", "taskqorg/fleet", "217") {
		t.Fatal("foreign PR or repository accepted by direct intent")
	}
	lifecycleSQL(t, e, `DELETE FROM audit_log WHERE id='scoped-intent'`)
	payload := doc{"payload": doc{"sourceExecutionId": writer, "action": "publish_draft", "branch": branch, "expectedHeadSha": head, "number": "216", "provider": "github", "host": "github.com", "repo": "taskqorg/fleet"}}
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,project_id,kind,status,handed_out,payload) VALUES ('scoped-relay',$1,$2,'publishing','completed',true,$3::jsonb)`, writer, fleetReviewProject, jsonBytes(payload))
	if !check("github", "github.com", "taskqorg/fleet", "216") {
		t.Fatal("matching relay denied")
	}
	if check("github", "github.com", "other/repo", "216") || check("github", "github.com", "taskqorg/fleet", "217") || check("gitlab", "github.com", "taskqorg/fleet", "216") {
		t.Fatal("foreign PR or repository accepted by relay")
	}
	lifecycleSQL(t, e, `UPDATE command SET payload=jsonb_set(payload,'{payload,number}','"0"'::jsonb) WHERE id='scoped-relay'`)
	if check("github", "github.com", "taskqorg/fleet", "216") {
		t.Fatal("unnumbered relay accepted without PR binding")
	}
	lifecycleSQL(t, e, `UPDATE command SET payload=jsonb_set(payload,'{payload,number}','"216"'::jsonb) WHERE id='scoped-relay'`)
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,task_id) VALUES('foreign-progress-writer',$1,$2)`, fleetReviewProject, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,session_id) VALUES('foreign-progress-run','agent_run','succeeded',$1,$2,'foreign-progress-writer')`, fleetReviewProject, taskID)
	lifecycleSQL(t, e, `UPDATE command SET payload=jsonb_set(payload,'{payload,sourceExecutionId}','"foreign-progress-run"'::jsonb) WHERE id='scoped-relay'`)
	if check("github", "github.com", "taskqorg/fleet", "216") {
		t.Fatal("other writer session authorized current writer")
	}
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,at,actor,target,field,value,project_id) VALUES ('foreign-direct',now(),'system','execution:foreign-progress-run','publishing_intent',$1::jsonb,$2)`, jsonBytes(doc{"action": "republish_draft", "branch": branch, "number": "216", "head": head}), fleetReviewProject)
	if check("github", "github.com", "taskqorg/fleet", "216") {
		t.Fatal("other writer direct intent authorized current writer")
	}
}
