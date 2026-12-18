package main

import (
	"errors"
	"fleet/contract"
	"strings"
	"testing"
	"time"
)

func TestP2334TwoRequestsTimeoutAndTerminalRefusal(t *testing.T) {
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

	status, _ = e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{HostId: host, CommandId: command, ExecutionId: &writer, AgentToolKey: ptr("p2334-second-key"), Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": doc{"name": "session_start", "arguments": doc{"role": "reviewer", "requestId": "p2334-second", "reviewHeadSha": head, "reviewBranch": branch, "text": "Review second request."}}})}, headers)
	if status != 409 {
		t.Fatalf("second status=%d", status)
	}

	var timeoutID string
	var timeoutRevision int64
	var timeoutAt time.Time
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id,revision,next_attempt_at FROM task_wake WHERE id LIKE 'progress-timeout:%' AND project_id=$1 ORDER BY id LIMIT 1`, fleetReviewProject).Scan(&timeoutID, &timeoutRevision, &timeoutAt); err != nil {
		t.Fatal(err)
	}
	applyTimeout := func(now time.Time) error {
		return e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			return applyTaskWake(q, now, &kitClaim{Key: timeoutID, Guard: []any{timeoutRevision}})
		})
	}
	if err := applyTimeout(timeoutAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var problems int
	cause := progressObservationCause(taskID, strings.TrimPrefix(timeoutID, "progress-timeout:"))
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, cause).Scan(&problems); err != nil || problems != 1 {
		t.Fatalf("timeout problems=%d err=%v", problems, err)
	}
	var secondID string
	var secondRevision int64
	var secondAt time.Time
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id,revision,next_attempt_at FROM task_wake WHERE id LIKE 'progress-timeout:%' AND project_id=$1 AND id<>$2`, fleetReviewProject, timeoutID).Scan(&secondID, &secondRevision, &secondAt); err != nil {
		t.Fatal(err)
	}
	secondCause := progressObservationCause(taskID, strings.TrimPrefix(secondID, "progress-timeout:"))
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return applyTaskWake(q, secondAt.Add(time.Second), &kitClaim{Key: secondID, Guard: []any{secondRevision}})
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE state='open' AND cause IN ($1,$2)`, cause, secondCause).Scan(&problems); err != nil || problems != 2 {
		t.Fatalf("separate timeout problems=%d %v", problems, err)
	}
	if err := applyTimeout(timeoutAt.Add(time.Minute)); !errors.Is(err, errKitSkip) {
		t.Fatalf("repeat timeout=%v", err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress')`, taskID).Scan(&runs, &spends); err != nil || runs != 0 || spends != 0 {
		t.Fatalf("timeout runs=%d spends=%d err=%v", runs, spends, err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1`, writer)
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
	if wakes != 2 || runs != 0 || spends != 0 {
		t.Fatalf("fresh poll: wakes=%d reviewers=%d spends=%d; want one reconsideration and no admission", wakes, runs, spends)
	}
	retain(now.Add(time.Second))
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM task_wake WHERE task_id=$1 AND disposition IS NULL`, taskID).Scan(&wakes); err != nil || wakes != 2 {
		t.Fatalf("replayed poll wakes=%d err=%v", wakes, err)
	}
	var wakeID string
	var revision int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id,revision FROM task_wake WHERE task_id=$1 AND id LIKE 'progress-review:%' AND disposition IS NULL AND id=$2`, taskID, strings.TrimPrefix(timeoutID, "progress-timeout:")).Scan(&wakeID, &revision); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return applyTaskWake(q, time.Now().Add(time.Second), &kitClaim{Key: wakeID, Guard: []any{revision}})
	}); err != nil {
		t.Fatal(err)
	}
	var disposition string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, wakeID).Scan(&disposition); err != nil || disposition != "progress review admitted" {
		t.Fatalf("reconsideration %q: %v", disposition, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress')`, taskID).Scan(&runs, &spends); err != nil || runs != 1 || spends != 1 {
		t.Fatalf("reconsideration did not admit exactly one review: reviews=%d spends=%d err=%v", runs, spends, err)
	}
	if runs != 1 || spends != 1 {
		t.Fatalf("finished caller: expected automatic review and one progress spend, got reviews=%d spends=%d", runs, spends)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, cause).Scan(&problems); err != nil || problems != 0 {
		t.Fatalf("late success problems=%d err=%v", problems, err)
	}

	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE state='open' AND cause=$1`, secondCause).Scan(&problems); err != nil || problems != 1 {
		t.Fatalf("other pending problem closed problems=%d %v", problems, err)
	}
	otherID := strings.TrimPrefix(secondID, "progress-timeout:")
	var otherRevision int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT revision FROM task_wake WHERE id=$1 AND disposition IS NULL`, otherID).Scan(&otherRevision); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return applyTaskWake(q, time.Now().Add(time.Second), &kitClaim{Key: otherID, Guard: []any{otherRevision}})
	}); err != nil {
		t.Fatal(err)
	}
	var otherDisposition string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, otherID).Scan(&otherDisposition); err != nil || otherDisposition != "progress reconsideration blocked: eligibility changed" {
		t.Fatalf("second refusal=%s %v", otherDisposition, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE state='open' AND cause=$1`, secondCause).Scan(&problems); err != nil || problems != 0 {
		t.Fatalf("terminal problem not closed %d %v", problems, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress')`, taskID).Scan(&runs, &spends); err != nil || runs != 1 || spends != 1 {
		t.Fatalf("duplicate reviewers=%d spends=%d %v", runs, spends, err)
	}

}
