package main

import (
	"fleet/contract"
	"testing"
	"time"
)

func TestP2334DeferredRevokedRequester(t *testing.T) {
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
	var wakeID string
	var revision int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id,revision FROM task_wake WHERE task_id=$1 AND id LIKE 'progress-review:%' AND disposition IS NULL`, taskID).Scan(&wakeID, &revision); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE session SET director_access_revoked_at=now() WHERE id=$1`, session)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return applyTaskWake(q, time.Now().Add(time.Second), &kitClaim{Key: wakeID, Guard: []any{revision}})
	}); err != nil {
		t.Fatal(err)
	}
	var disposition string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, wakeID).Scan(&disposition); err != nil || disposition != "progress reconsideration blocked: requester authority changed" {
		t.Fatalf("reconsideration %q: %v", disposition, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress')`, taskID).Scan(&runs, &spends); err != nil || runs != 0 || spends != 0 {
		t.Fatalf("reconsideration ran work: reviews=%d spends=%d err=%v", runs, spends, err)
	}
}
func TestP2334DeferredSupersededWriter(t *testing.T) {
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
	var wakeID string
	var revision int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id,revision FROM task_wake WHERE task_id=$1 AND id LIKE 'progress-review:%' AND disposition IS NULL`, taskID).Scan(&wakeID, &revision); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,task_id,payload) VALUES ($1,$2,$3,'{"startBaseBranch":"main"}'::jsonb)`, newID(), fleetReviewProject, taskID)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return applyTaskWake(q, time.Now().Add(time.Second), &kitClaim{Key: wakeID, Guard: []any{revision}})
	}); err != nil {
		t.Fatal(err)
	}
	var disposition string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, wakeID).Scan(&disposition); err != nil || disposition != "progress reconsideration blocked: requester authority changed" {
		t.Fatalf("reconsideration %q: %v", disposition, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress')`, taskID).Scan(&runs, &spends); err != nil || runs != 0 || spends != 0 {
		t.Fatalf("reconsideration ran work: reviews=%d spends=%d err=%v", runs, spends, err)
	}
}

func TestP2334DeferredHoldBeforeAssessment(t *testing.T) {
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
	var wakeID string
	var revision int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id,revision FROM task_wake WHERE task_id=$1 AND id LIKE 'progress-review:%' AND disposition IS NULL`, taskID).Scan(&wakeID, &revision); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE task SET state='paused',pause_reason='held',held_by=$2 WHERE id=$1`, taskID, testOwnerEmail)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return applyTaskWake(q, time.Now().Add(time.Second), &kitClaim{Key: wakeID, Guard: []any{revision}})
	}); err != nil {
		t.Fatal(err)
	}
	var disposition string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, wakeID).Scan(&disposition); err != nil || disposition != "progress reconsideration blocked: task unavailable" {
		t.Fatalf("reconsideration %q: %v", disposition, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress')`, taskID).Scan(&runs, &spends); err != nil || runs != 0 || spends != 0 {
		t.Fatalf("reconsideration ran work: reviews=%d spends=%d err=%v", runs, spends, err)
	}
}
func TestP2334DeferredChangedHeadBeforeAssessment(t *testing.T) {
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
	var wakeID string
	var revision int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id,revision FROM task_wake WHERE task_id=$1 AND id LIKE 'progress-review:%' AND disposition IS NULL`, taskID).Scan(&wakeID, &revision); err != nil {
		t.Fatal(err)
	}
	deliveryMu.Lock()
	current := deliveryLast.repos["p2334"]
	newHead := "b2bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90"
	current.items[0].HeadSha = &newHead
	current.ci.OpenListReadAt = time.Now().UTC()
	current.ci.OpenListStartedAt = time.Now().UTC()
	deliveryMu.Unlock()
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return applyTaskWake(q, time.Now().Add(time.Second), &kitClaim{Key: wakeID, Guard: []any{revision}})
	}); err != nil {
		t.Fatal(err)
	}
	var disposition string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, wakeID).Scan(&disposition); err != nil || disposition != "progress reconsideration blocked: eligibility changed" {
		t.Fatalf("reconsideration %q: %v", disposition, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress')`, taskID).Scan(&runs, &spends); err != nil || runs != 0 || spends != 0 {
		t.Fatalf("reconsideration ran work: reviews=%d spends=%d err=%v", runs, spends, err)
	}
}
