package main

import (
	"errors"
	"fleet/contract"
	"testing"
	"time"
)

func TestP2334ConcurrentOwnerAnswerAndWake(t *testing.T) {
	e, taskID, writer, session, headers := budgetReviewFixture(t, testOwnerEmail)
	const host = "sr-start-host"
	const head = "71bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90"
	const repo = "gradus/cyprusbz-next"
	branch := "fleet/" + session
	command := newID()
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2 WHERE id=$1`, writer, host)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,project_id,kind,status,payload,handed_out) VALUES ($1,$2,$3,$4,'start','started','{}',true)`, command, writer, host, fleetReviewProject)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,at,actor,target,field,value,project_id) VALUES ('p2334-deferred-publish',now()-interval '1 day','system','publishing:gradus/cyprusbz-next','publish_draft',$1::jsonb,$2)`, jsonBytes(doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": repo, "number": 417, "branch": branch, "baseBranch": "main", "headSha": head, "state": "OPEN", "outcome": "completed", "sourceExecutionId": writer}), fleetReviewProject)
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{}}
	deliveryMu.Unlock()
	t.Cleanup(func() { deliveryMu.Lock(); deliveryLast = saved; deliveryMu.Unlock() })
	status, _ := e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{HostId: host, CommandId: command, ExecutionId: &writer, AgentToolKey: ptr("p2334-review-key"), Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{"name": "session_start", "arguments": doc{"role": "reviewer", "requestId": "p2334-original", "reviewHeadSha": head, "reviewBranch": branch, "text": "Review this exact requested head."}}})}, headers)
	if status != 409 {
		t.Fatalf("initial unconfirmed request status=%d, want 409", status)
	}
	var requests, runs, spends int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-review-request' AND value->'body'->>'requestId'='p2334-original'),(SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress')`, taskID).Scan(&requests, &runs, &spends); err != nil {
		t.Fatal(err)
	}
	if requests != 1 || runs != 0 || spends != 0 {
		t.Fatalf("request=%d reviewers=%d spends=%d", requests, runs, spends)
	}
	pr := deliveryMergedPR{Repo: repo, Number: 417, URL: "https://gitlab.ufobe.com/gradus/cyprusbz-next/-/merge_requests/417", Branch: branch, HeadSHA: head, Stage: "pr_ci"}
	retain := func(at time.Time) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			task, err := taskLoad(q, taskID)
			if err != nil {
				return err
			}
			return retainTaskDelivery(q, task, pr, at)
		}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	retain(now.Add(-2 * time.Minute))
	lifecycleSQL(t, e, `DELETE FROM task_wake WHERE id=$1`, "task:"+taskID)
	deliveryMu.Lock()
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"p2334": {projects: []string{fleetReviewProject}, ci: deliveryEvidence{OpenListStartedAt: now, OpenListReadAt: now, ReadAt: now}, items: []contract.DeliveryItem{{ProjectId: fleetReviewProject, Provider: ptr("gitlab"), Host: ptr("gitlab.ufobe.com"), Repo: repo, Number: 417, Branch: &branch, HeadSha: ptr(head), Stage: contract.DeliveryStagePrCi}}}}}
	deliveryMu.Unlock()
	retain(now)
	var wakes int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM task_wake WHERE task_id=$1 AND disposition IS NULL),(SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress')`, taskID).Scan(&wakes, &runs, &spends); err != nil {
		t.Fatal(err)
	}
	if wakes != 1 || runs != 0 || spends != 0 {
		t.Fatalf("fresh poll: wakes=%d reviewers=%d spends=%d; want one reconsideration and no admission", wakes, runs, spends)
	}
	retain(now.Add(time.Second))
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM task_wake WHERE task_id=$1 AND disposition IS NULL`, taskID).Scan(&wakes); err != nil || wakes != 1 {
		t.Fatalf("replayed poll wakes=%d err=%v", wakes, err)
	}
	var progressID string
	var revision int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id,revision FROM task_wake WHERE task_id=$1 AND id LIKE 'progress-review:%' AND disposition IS NULL`, taskID).Scan(&progressID, &revision); err != nil {
		t.Fatal(err)
	}
	answer := func() {
		t.Helper()
		const qid = "p2334-real-owner-approval"
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,text,project_id,task_id,addressed_to,options,data) VALUES ($1,'operator_decision',$2,$3,$4,$5,$6,'{"escalation":"authority"}')`, qid, "Approve exactly "+head+".", fleetReviewProject, taskID, testOwnerEmail, jsonBytes([]string{singleRunReviewAnswer, "Keep paused"}))
		e.opInto(t, "question_answer", doc{"questionId": qid, "answer": singleRunReviewAnswer}, e.ownerHeaders(), &contract.QuestionAnswerReply{})
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	go func() { <-start; answer(); results <- nil }()
	go func() {
		<-start
		results <- e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			return applyTaskWake(q, time.Now().Add(time.Second), &kitClaim{Key: progressID, Guard: []any{revision}})
		})
	}()
	close(start)
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress')`, taskID).Scan(&runs, &spends); err != nil || !((runs == 0 && spends == 0) || (runs == 1 && spends == 1)) {
		t.Fatalf("unexpected concurrent wake work %d/%d: %v", runs, spends, err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return applyTaskWake(q, time.Now().Add(time.Second), &kitClaim{Key: progressID, Guard: []any{revision}})
	}); !errors.Is(err, errKitSkip) {
		t.Fatalf("replayed claim: %v", err)
	}

	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, writer)
	if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	replyID := "reply:p2334-real-owner-approval"
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		wake, err := q.db().TaskWakeGet(q.ctx(), replyID)
		if err != nil {
			return err
		}
		if wake.Disposition != nil {
			return nil
		}
		return applyTaskWake(q, time.Now().Add(time.Minute), &kitClaim{Key: wake.ID, Guard: []any{wake.Revision}})
	}); err != nil {
		t.Fatal(err)
	}
	var approvedSpends int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-single-run')`, taskID).Scan(&runs, &spends, &approvedSpends); err != nil {
		t.Fatal(err)
	}
	if runs != 1 || spends+approvedSpends != 1 {
		t.Fatalf("owner approval continuation: reviewers=%d progressSpends=%d approvalSpends=%d", runs, spends, approvedSpends)
	}
}
