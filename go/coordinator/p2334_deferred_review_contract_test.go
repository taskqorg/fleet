package main

import (
	"encoding/json"
	"testing"
	"time"

	"fleet/contract"
)

// A fresh poll may schedule reconsideration of an already authenticated review
// request. It may not itself create a review, spend progress, or invent approval.
func TestP2334DeferredReviewFreshPollSchedulesOnce(t *testing.T) {
	testP2334DeferredReview(t, false, false, false)
}

func TestP2334DeferredReplacementPRKeepsSameBranchAndHead(t *testing.T) {
	t.Run("replacement has fresh observation", func(t *testing.T) {
		testP2334DeferredReview(t, true, true, false)
	})
	t.Run("replacement still awaits observation", func(t *testing.T) {
		testP2334DeferredReview(t, true, false, false)
	})
}

func TestP2334RetainedReviewDirectRetry(t *testing.T) {
	t.Run("same publication and replay", func(t *testing.T) {
		testP2334DeferredReview(t, false, false, true)
	})
	t.Run("replacement publication", func(t *testing.T) {
		testP2334DeferredReview(t, true, true, true)
	})
}

func TestP2350RetainedReviewDirectRetryEligibility(t *testing.T) {
	for _, condition := range []string{"dependency", "schedule", "pause", "hold", "closed", "budget raised", "budget off", "personal approval", "progress exhausted", "stale observation"} {
		t.Run(condition, func(t *testing.T) {
			testP2334DeferredReview(t, false, false, true, condition)
		})
	}
}

func testP2334DeferredReview(t *testing.T, replacePR, observeReplacement, retryDirectly bool, block ...string) {
	t.Helper()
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
	const receipt = "p2334-review-key"
	requestReview := func() (int, map[string]any) {
		t.Helper()
		return e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{HostId: host, CommandId: command, ExecutionId: &writer, AgentToolKey: ptr(receipt), Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{"name": "session_start", "arguments": doc{"role": "reviewer", "requestId": "p2334-original", "reviewHeadSha": head, "reviewBranch": branch, "text": "Review this exact requested head."}}})}, headers)
	}
	status, _ := requestReview()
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
	wantDisposition, wantRuns := "progress review admitted", 1
	if replacePR {
		// The original MR already armed the wake. A later publication reuses its branch and commit.
		lifecycleSQL(t, e, `INSERT INTO audit_log(id,at,actor,target,field,value,project_id) VALUES ('replacement-publication',now(),'system','publishing:gradus/cyprusbz-next','publish_draft',$1::jsonb,$2)`, jsonBytes(doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": repo, "number": 418, "branch": branch, "baseBranch": "main", "headSha": head, "state": "OPEN", "outcome": "completed", "sourceExecutionId": writer}), fleetReviewProject)
		if observeReplacement {
			deliveryMu.Lock()
			current := deliveryLast.repos["p2334"]
			current.items[0].Number = 418
			current.ci.OpenListStartedAt = time.Now().UTC()
			deliveryMu.Unlock()
		}
		// A refusal captured before the replacement also cannot park a new wake for the old MR.
		const lateRequest = "p2334-replacement-during-retention"
		oldBinding := progressObservationPending{TaskID: taskID, Project: fleetReviewProject, Provider: "gitlab", Host: "gitlab.ufobe.com", Repo: repo, Number: 417, Branch: branch, Head: head, Writer: session}
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			person, err := resolvePersonLive(q, testOwnerEmail)
			if err != nil {
				return err
			}
			q.person, q.host, q.agent, q.agentRunProject = person, &authHost{}, "execution:"+writer, fleetReviewProject
			q.body = jsonBytes(doc{"projectId": fleetReviewProject, "callerSessionId": session, "callerExecutionId": writer, "role": "reviewer", "requestId": lateRequest, "reviewHeadSha": head, "reviewBranch": branch})
			return retainProgressReconsideration(q, oldBinding)
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress-pending' AND value->'request'->'body'->>'requestId'=$2`, taskID, lateRequest).Scan(&requests); err != nil || requests != 0 {
			t.Errorf("original MR retained after replacement: requests=%d err=%v", requests, err)
		}
		wantDisposition, wantRuns = "progress reconsideration blocked: eligibility changed", 0
	}
	if len(block) > 0 {
		wantDisposition, wantRuns = "progress reconsideration blocked: eligibility changed", 0
		switch block[0] {
		case "dependency":
			dep := newID()
			lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state) VALUES ($1,$2,'Incomplete prerequisite','queued')`, dep, fleetReviewProject)
			lifecycleSQL(t, e, `INSERT INTO task_dependency(task_id,depends_on_task_id,kind) VALUES ($1,$2,'blocks')`, taskID, dep)
			wantDisposition = "progress reconsideration blocked: dependency"
		case "schedule":
			lifecycleSQL(t, e, `UPDATE task SET not_before=now()+interval '1 day' WHERE id=$1`, taskID)
			wantDisposition = "progress reconsideration blocked: task unavailable"
		case "pause", "hold", "closed":
			switch block[0] {
			case "pause":
				lifecycleSQL(t, e, `UPDATE task SET state='paused' WHERE id=$1`, taskID)
			case "hold":
				lifecycleSQL(t, e, `UPDATE task SET held_by=$2 WHERE id=$1`, taskID, testOwnerEmail)
			case "closed":
				lifecycleSQL(t, e, `UPDATE task SET state='completed' WHERE id=$1`, taskID)
			}
			wantDisposition = "progress reconsideration blocked: task unavailable"
		case "budget raised", "budget off":
			var project projectWriteResult
			budget := 2
			if block[0] == "budget off" {
				budget = 0
			}
			content := doc{"settings": doc{"id": fleetReviewProject, "name": "Fleet", "contextFiles": []string{"rules.md"}, "execution": doc{"forge": true, "profiles": []string{"coding-worker"}}, "roles": doc{"worker": "coding-worker", "reviewer": codexReviewProfile, "pm": "pm"}, "environments": []doc{{"hostId": host, "checkoutPath": "/tmp/invented"}}, "repos": []doc{{"id": "main", "forge": "gitlab", "remote": "https://gitlab.ufobe.com/gradus/cyprusbz-next.git", "defaultBranch": "main"}}, "taskRunBudget": budget}, "contextFiles": []doc{{"path": "rules.md", "text": "Invented fixture."}}}
			e.opInto(t, "project_update", doc{"projectId": fleetReviewProject, "requestId": "budget-change", "baseRevision": 1, "content": content}, e.ownerHeaders(), &project)
		case "personal approval":
			qid := newID()
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,text,project_id,task_id,addressed_to,options,data) VALUES ($1,'operator_decision',$2,$3,$4,$5,$6,'{"escalation":"authority"}')`, qid, "Approve exactly "+head+".", fleetReviewProject, taskID, testOwnerEmail, jsonBytes([]string{singleRunReviewAnswer, "Keep paused"}))
			e.opInto(t, "question_answer", doc{"questionId": qid, "answer": singleRunReviewAnswer}, e.ownerHeaders(), &contract.QuestionAnswerReply{})
		case "progress exhausted":
			for range 4 {
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,at,actor,target,field,value,project_id) VALUES ($1,now(),'system','task:'||$2,'run-budget-progress',$3::jsonb,$4)`, newID(), taskID, jsonBytes(doc{"head": newID(), "kind": "writer"}), fleetReviewProject)
			}
		case "stale observation":
			deliveryMu.Lock()
			deliveryLast.repos["p2334"].ci.OpenListStartedAt = now.Add(-reviewLiveMaxAge - time.Second)
			deliveryMu.Unlock()
			wantDisposition = "progress observation pending"
		}
	}
	if retryDirectly {
		code, reply := requestReview()
		var receipts, approvals int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM agent_tool_receipt WHERE id=$2 AND execution_id=$3),(SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-single-run')`, taskID, receipt, writer).Scan(&receipts, &runs, &spends, &approvals); err != nil {
			t.Fatal(err)
		}
		if wantRuns == 0 {
			expectedSpends := 0
			if len(block) > 0 && block[0] == "progress exhausted" {
				expectedSpends = 4
			}
			if code != 409 || receipts != 0 || runs != 0 || spends != expectedSpends || approvals != 0 {
				t.Fatalf("blocked retry: status=%d receipts=%d reviews=%d progress=%d approvals=%d reply=%v", code, receipts, runs, spends, approvals, reply)
			}
		} else {
			if code != 200 || receipts != 1 || runs != 1 || spends != 1 {
				t.Fatalf("retry on same publication: status=%d receipts=%d reviews=%d spends=%d reply=%v", code, receipts, runs, spends, reply)
			}
			normalizeReply := func(reply map[string]any) string {
				var envelope struct {
					Result struct{ Content []struct{ Text string } }
				}
				if err := json.Unmarshal(jsonBytes(reply), &envelope); err != nil || len(envelope.Result.Content) != 1 {
					t.Fatalf("invalid review response %v: %v", reply, err)
				}
				return string(jsonNorm([]byte(envelope.Result.Content[0].Text)))
			}
			if replayCode, replay := requestReview(); replayCode != 200 || normalizeReply(replay) != normalizeReply(reply) {
				t.Fatalf("replay: status=%d reply=%v, want original %v", replayCode, replay, reply)
			}
			wantDisposition = "progress reconsideration blocked: eligibility changed"
		}
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return applyTaskWake(q, time.Now().Add(time.Second), &kitClaim{Key: wakeID, Guard: []any{revision}})
	}); err != nil {
		t.Fatal(err)
	}
	var disposition string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, wakeID).Scan(&disposition); err != nil || disposition != wantDisposition {
		t.Fatalf("reconsideration %q, want %q: %v", disposition, wantDisposition, err)
	}
	wantSpends := wantRuns
	if len(block) > 0 && block[0] == "progress exhausted" {
		wantSpends = 4
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress')`, taskID).Scan(&runs, &spends); err != nil || runs != wantRuns || spends != wantSpends {
		t.Fatalf("reconsideration reviews=%d spends=%d, want %d/%d: %v", runs, spends, wantRuns, wantSpends, err)
	}
}

func TestP2334DeferredReviewMissingPRRemainsUnknown(t *testing.T) {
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
	at := time.Now().UTC()
	snapshot := map[string]*deliveryRepo{"gitlab:gitlab.ufobe.com/" + repo: {projects: []string{fleetReviewProject}, ci: deliveryEvidence{OpenListStartedAt: at, OpenListComplete: true}}}
	deliveryMu.Lock()
	deliveryLast = deliveryState{repos: snapshot}
	deliveryMu.Unlock()
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return observeTaskDeliveries(q, snapshot) }); err != nil {
		t.Fatal(err)
	}
	var wakeID string
	var revision int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id,revision FROM task_wake WHERE task_id=$1 AND id LIKE 'progress-review:%' AND disposition IS NULL`, taskID).Scan(&wakeID, &revision); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return applyTaskWake(q, time.Now(), &kitClaim{Key: wakeID, Guard: []any{revision}})
	}); err != nil {
		t.Fatal(err)
	}
	var disposition string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, wakeID).Scan(&disposition); err != nil || disposition != "progress observation pending" {
		t.Fatalf("missing PR: %q: %v", disposition, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress')`, taskID).Scan(&runs, &spends); err != nil || runs != 0 || spends != 0 {
		t.Fatalf("unexpected work %d spends %d: %v", runs, spends, err)
	}
}

func TestP2334DeferredReviewIncompleteListDoesNotArm(t *testing.T) {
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
	at := time.Now().UTC()
	snapshot := map[string]*deliveryRepo{"gitlab:gitlab.ufobe.com/" + repo: {projects: []string{fleetReviewProject}, ci: deliveryEvidence{OpenListStartedAt: at, OpenListComplete: false}}}
	deliveryMu.Lock()
	deliveryLast = deliveryState{repos: snapshot}
	deliveryMu.Unlock()
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return observeTaskDeliveries(q, snapshot) }); err != nil {
		t.Fatal(err)
	}
	var active int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM task_wake WHERE task_id=$1 AND id LIKE 'progress-review:%' AND disposition IS NULL`, taskID).Scan(&active); err != nil || active != 0 {
		t.Fatalf("incomplete list armed %d requests: %v", active, err)
	}
}

func testP2334OwnerApprovalInterleaving(t *testing.T, answerFirst bool) {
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
	if answerFirst {
		answer()
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return applyTaskWake(q, time.Now().Add(time.Second), &kitClaim{Key: progressID, Guard: []any{revision}})
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress')`, taskID).Scan(&runs, &spends); err != nil || (!answerFirst && (runs != 1 || spends != 1)) || (answerFirst && (runs != 0 || spends != 0)) {
		t.Fatalf("unexpected progress wake result: %d/%d %v", runs, spends, err)
	}
	if !answerFirst {
		answer()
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
	if runs != 1 || (answerFirst && (spends != 0 || approvedSpends != 1)) || (!answerFirst && (spends != 1 || approvedSpends != 0)) {
		t.Fatalf("owner approval continuation: reviewers=%d progressSpends=%d approvalSpends=%d", runs, spends, approvedSpends)
	}
}

func TestP2334DeferredOwnerApprovalInterleaving(t *testing.T) {
	for _, answerFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "progress-then-answer", true: "answer-then-progress"}[answerFirst], func(t *testing.T) { testP2334OwnerApprovalInterleaving(t, answerFirst) })
	}
}

func TestP2334DelayedAbsentReadCannotTerminateNewerPositive(t *testing.T) {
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
	// Older empty and newer positive source reads both began after the request;
	// the newer one finishes first, then the older response overwrites the cache.
	lifecycleSQL(t, e, `UPDATE audit_log SET at=now()-interval '5 seconds' WHERE target='task:'||$1 AND field='run-budget-progress-pending'`, taskID)
	now := time.Now().UTC()
	oldStart, newStart := now.Add(-2*time.Second), now.Add(-time.Second)
	key := "gitlab:gitlab.ufobe.com/" + repo
	positive := map[string]*deliveryRepo{key: {projects: []string{fleetReviewProject}, ci: deliveryEvidence{OpenListStartedAt: newStart, OpenListComplete: true}, items: []contract.DeliveryItem{{ProjectId: fleetReviewProject, Provider: ptr("gitlab"), Host: ptr("gitlab.ufobe.com"), Repo: repo, Number: 417, Branch: &branch, HeadSha: ptr(head), Stage: contract.DeliveryStagePrCi}}}}
	absent := map[string]*deliveryRepo{key: {projects: []string{fleetReviewProject}, ci: deliveryEvidence{OpenListStartedAt: oldStart, OpenListComplete: true}}}
	deliveryMu.Lock()
	deliveryLast = deliveryState{repos: positive}
	deliveryLast = deliveryState{repos: absent}
	deliveryMu.Unlock()
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return observeTaskDeliveries(q, absent) }); err != nil {
		t.Fatal(err)
	}
	var id string
	var revision int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id,revision FROM task_wake WHERE task_id=$1 AND id LIKE 'progress-review:%' AND disposition IS NULL`, taskID).Scan(&id, &revision); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return applyTaskWake(q, time.Now(), &kitClaim{Key: id, Guard: []any{revision}})
	}); err != nil {
		t.Fatal(err)
	}
	var disposition string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, id).Scan(&disposition); err != nil || disposition != "progress observation pending" {
		t.Fatalf("delayed absence must remain unknown: %q: %v", disposition, err)
	}
	deliveryMu.Lock()
	deliveryLast = deliveryState{repos: positive}
	deliveryMu.Unlock()
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return observeTaskDeliveries(q, positive) }); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT revision FROM task_wake WHERE id=$1 AND disposition IS NULL`, id).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return applyTaskWake(q, time.Now(), &kitClaim{Key: id, Guard: []any{revision}})
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, id).Scan(&disposition); err != nil || disposition != "progress review admitted" {
		t.Fatalf("newer exact source should recover: %q: %v", disposition, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress')`, taskID).Scan(&runs, &spends); err != nil || runs != 1 || spends != 1 {
		t.Fatalf("unexpected review/spend %d/%d %v", runs, spends, err)
	}
}
