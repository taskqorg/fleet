package main

import (
	"fleet/contract"
	"strings"
	"testing"
	"time"
)

// The one-shot continuation that fulfils an answered, applied review-replan Narrow decision is that decision's reply,
// classified and fulfilled inside agentEnqueue from stored linkage only. Path table at 14 live + 3 released runs and a
// limit of 15 (docs/contracts/task-lifecycle.md#run-budget).
func TestReplanNarrowReplyAdmission(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)

	type fixture struct{ task, sid, qid, pid string }
	// newFixture: a task with 14 live and 3 released runs, waiting for its replan, with a Narrow decision answered
	// and applied.
	newFixture := func() fixture {
		taskID, sid, eid := seedWriterTask(t, e, "Narrow reply", "Narrowed scope.")
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1`, eid)
		for i := 0; i < 16; i++ {
			id := newID()
			lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, task_id, session_id, directed_by)
				VALUES ($1,'agent_run','succeeded','confirmed','fleet',$2,$3,$4)`, id, taskID, sid, testOwnerEmail)
			if i < 3 {
				lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', started_at=NULL,
					data = data || '{"automaticStop":"superseded","stopDetail":"stopped before dispatch","stopRequested":true}'::jsonb WHERE id=$1`, id)
				lifecycleSQL(t, e, `INSERT INTO command(id, execution_id, kind, status, handed_out) VALUES ($1,$2,'start','stopped',false)`, "cmd-"+id, id)
			}
		}
		lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason=$2 WHERE id=$1`, taskID, awaitingReviewReplan)
		f := fixture{task: taskID, sid: sid, qid: newID()}
		r := reviewReplan{TaskID: taskID, RestartKey: f.qid, Change: reviewConvergenceData{AuthorizedActorEmail: testOwnerEmail}}
		r.AppliedAt = ptr(time.Now().UTC())
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			id, err := problemRaiseID(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet", Text: "Review replan", Data: r})
			f.pid = id
			return err
		}); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, f.pid, f.qid)
		lifecycleSQL(t, e, `INSERT INTO question (id, kind, state, text, project_id, task_id, session_id, options, answer, answered_by, answered_at, data)
			VALUES ($1,'operator_decision','answered','Narrow?','fleet',$2,$3,'[]'::jsonb,$4,$5,now(),$6::jsonb)`,
			f.qid, taskID, sid, reviewReplanNarrow, testOwnerEmail, `{"reviewConvergence":{"replanProblemId":"`+f.pid+`"}}`)
		return f
	}
	runs := func(f fixture) (n int) {
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE task_id=$1 AND kind='agent_run'`, f.task).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	finished := func(f fixture) (done bool) {
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((SELECT (data->>'finished')::bool FROM problem WHERE id=$1), false)`, f.pid).Scan(&done); err != nil {
			t.Fatal(err)
		}
		return
	}
	// submit: the live path, a Fleet wake through agentSubmit; replan marks the coordinator's own replan path.
	submit := func(f fixture, request string, replan bool) error {
		return e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + f.sid}, func(q *Request) error {
			if replan {
				q.reviewReplanTask = f.task
			}
			text := "Turn."
			_, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &f.sid, RequestId: &request, Text: &text}, "wake")
			return err
		})
	}
	park := func(f fixture, request string, at int64) {
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + f.sid}, func(q *Request) error {
			return queuedMessagePut(q, &agentQueued{ID: newID(), SessionID: f.sid, ProjectID: "fleet", TaskID: f.task, RequestID: request,
				Text: "Continue.", State: "queued", CreatedAt: at, SentBy: "Fleet", Source: "wake"})
		}); err != nil {
			t.Fatal(err)
		}
	}
	promote := func(f fixture) {
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + f.sid}, func(q *Request) error {
			return agentPromoteOnly(q, f.sid)
		}); err != nil {
			t.Fatal(err)
		}
	}
	idle := func(f fixture) {
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE task_id=$1 AND state IN ('preparing','running')`, f.task)
	}
	refusedByBudget := func(err error) bool { return taskRunBudgetRefusal(err) }

	t.Run("Narrow reply then current reviewer once", func(t *testing.T) {
		f := newFixture()
		before := runs(f)
		if err := submit(f, "review-replan:continue:"+f.pid, true); err != nil {
			t.Fatal(err)
		}
		if runs(f) != before+1 || !finished(f) {
			t.Fatal("Narrow did not finish once")
		}
		var writer string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM execution WHERE session_id=$1 AND kind='agent_run' ORDER BY seq DESC LIMIT 1`, f.sid).Scan(&writer); err != nil {
			t.Fatal(err)
		}
		host := "joint-review-host"
		secret := e.registerHost(t, host)
		headers := map[string]string{"Authorization": "Bearer " + secret}
		command := newID()
		e.opInto(t, "project_update", doc{"requestId": "joint-project-update", "projectId": "fleet", "baseRevision": 1, "content": doc{"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"}, "execution": doc{"forge": true, "profiles": []string{"coding-worker"}}, "roles": doc{"worker": "coding-worker", "reviewer": codexReviewProfile, "pm": "pm"}, "environments": []doc{{"hostId": host, "checkoutPath": "/tmp/invented"}}, "repos": []doc{{"id": "main", "forge": "gitlab", "remote": "https://gitlab.ufobe.com/gradus/cyprusbz-next.git", "defaultBranch": "main"}}, "taskRunBudget": 15}, "contextFiles": []doc{{"path": "rules.md", "text": "fixture"}}}}, e.ownerHeaders(), &projectWriteResult{})
		if code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), Capabilities: []string{string(contract.CapabilityStartAccessV1), contract.ReviewHarnessCapabilitiesV1, "codex", "git"}}, headers); code != 200 {
			t.Fatalf("host poll %d %v", code, body)
		}
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES('joint-account','joint-account','codex',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": "joint-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}}, "take": doc{"projects": []string{"fleet"}}}))
		reading := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,data) VALUES($1,'agent_run','succeeded','joint-account',$2,'{}')`, reading, host)
		lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload) VALUES($1,$2,false,'limit_reading',1,now(),$3)`, newID(), reading, jsonBytes(doc{"data": doc{"readings": []doc{{"period": "weekly", "pct": 10, "resetsAt": nowMs() + 3600000}}}}))
		head := strings.Repeat("a", 40)
		branch := "fleet/" + f.sid
		repo := "gradus/cyprusbz-next"
		lifecycleSQL(t, e, `UPDATE execution SET host_id=$2 WHERE id=$1`, writer, host)
		lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,project_id,kind,status,payload,handed_out) VALUES($1,$2,$3,'fleet','start','started','{}',true)`, command, writer, host)
		lifecycleSQL(t, e, `INSERT INTO audit_log(id,at,actor,target,field,value,project_id) VALUES('joint-publish',now()-interval '1 minute','system','publishing:gradus/cyprusbz-next','publish_draft',$1::jsonb,'fleet')`, jsonBytes(doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": repo, "number": 417, "branch": branch, "baseBranch": "main", "headSha": head, "state": "OPEN", "outcome": "completed", "sourceExecutionId": writer}))
		now := time.Now().UTC()
		deliveryMu.Lock()
		saved := deliveryLast
		deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"joint": {projects: []string{"fleet"}, ci: deliveryEvidence{OpenListStartedAt: now, OpenListReadAt: now, ReadAt: now}, items: []contract.DeliveryItem{{ProjectId: "fleet", Provider: ptr("gitlab"), Host: ptr("gitlab.ufobe.com"), Repo: repo, Number: 417, Branch: &branch, HeadSha: &head, Stage: contract.DeliveryStagePrCi}}}}}
		deliveryMu.Unlock()
		t.Cleanup(func() { deliveryMu.Lock(); deliveryLast = saved; deliveryMu.Unlock() })
		invoke := func(key, sha string) int {
			requestID := "joint-review-request"
			if sha != head || key == "joint-review-old" {
				requestID = "joint-review-stale"
			}
			status, reply := e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{HostId: host, CommandId: command, ExecutionId: &writer, AgentToolKey: &key, Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{"name": "session_start", "arguments": doc{"role": "reviewer", "reviewer": "codex", "requestId": requestID, "reviewHeadSha": sha, "reviewBranch": branch, "text": "Review current candidate"}}})}, headers)
			t.Logf("review request sha=%s status=%d body=%v", sha, status, reply)
			return status
		}
		// A fresher observation moves the PR to another head; requesting the old one must fail.
		newHead := strings.Repeat("b", 40)
		deliveryMu.Lock()
		deliveryLast.repos["joint"].items[0].HeadSha = &newHead
		deliveryMu.Unlock()
		if status := invoke("joint-review-old", head); status < 400 {
			t.Fatalf("old observed head admitted %d", status)
		}
		var staleRuns, staleSpends int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress')`, f.task).Scan(&staleRuns, &staleSpends); err != nil || staleRuns != 0 || staleSpends != 0 {
			t.Fatalf("old head reviewers=%d spends=%d err=%v", staleRuns, staleSpends, err)
		}
		// Restore the matching test fixture for the independent happy path.
		deliveryMu.Lock()
		deliveryLast.repos["joint"].items[0].HeadSha = &head
		deliveryMu.Unlock()
		if status := invoke("joint-review-1", head); status >= 400 {
			t.Fatalf("reviewer admission status %d", status)
		}
		if status := invoke("joint-review-2", head); status >= 400 {
			t.Fatalf("reviewer replay status %d", status)
		}
		var reviewers, spends int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress' AND value->>'kind'='review' AND value->>'head'=$2)`, f.task, head).Scan(&reviewers, &spends); err != nil || reviewers != 1 || spends != 1 {
			t.Fatalf("reviewers=%d spends=%d err=%v", reviewers, spends, err)
		}
		var matching int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution e JOIN session s ON s.id=e.session_id WHERE e.review_task_id=$1 AND s.created_by_session_id=$2 AND s.payload->>'reviewHead'=$3`, f.task, f.sid, head).Scan(&matching); err != nil || matching != 1 {
			t.Fatalf("review binding count=%d err=%v", matching, err)
		}
		var reviewRun string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM execution WHERE review_task_id=$1 AND kind='agent_run'`, f.task).Scan(&reviewRun); err != nil {
			t.Fatal(err)
		}
		var readiness contract.ProjectReadinessReply
		e.opInto(t, "project_readiness", doc{"projectId": "fleet"}, e.ownerHeaders(), &readiness)
		if len(readiness.Hosts) != 1 || deref(readiness.Hosts[0].ExecutionId) == "" {
			t.Fatalf("readiness job: %+v", readiness)
		}
		readyID := deref(readiness.Hosts[0].ExecutionId)
		var readyCommand string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM command WHERE execution_id=$1 AND kind='readiness'`, readyID).Scan(&readyCommand); err != nil {
			t.Fatal(err)
		}
		if code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), Capabilities: []string{string(contract.CapabilityStartAccessV1), contract.ReviewHarnessCapabilitiesV1, "codex", "git"}}, headers); code != 200 {
			t.Fatalf("ready poll %d %v", code, body)
		}
		ready := contract.Readiness{HostId: host, Ok: true}
		if code, body := e.callJSON(t, "POST", contract.RouteEvents.Path, contract.HostEvents{HostId: host, ExecutionId: readyID, Events: []contract.HostEvent{{Id: readyCommand + "-0", Type: string(contract.FleetEventTypeReadiness), Timestamp: nowMs(), Data: jsonBytes(ready)}}}, headers); code != 200 {
			t.Fatalf("ready event %d %v", code, body)
		}
		if code, body := e.callJSON(t, "POST", contract.RouteReceipts.Path, contract.Receipt{HostId: host, ExecutionId: readyID, CommandId: readyCommand, Status: contract.ReceiptStatusCompleted}, headers); code != 200 {
			t.Fatalf("ready receipt %d %v", code, body)
		}
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
		var reviewCommand string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM command WHERE execution_id=$1 AND host_id=$2 AND kind='start'`, reviewRun, host).Scan(&reviewCommand); err != nil {
			var state string
			var route []byte
			_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM execution WHERE id=$1`, reviewRun).Scan(&state)
			_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT candidates FROM route_decision WHERE execution_id=$1 ORDER BY at DESC LIMIT 1`, reviewRun).Scan(&route)
			t.Fatalf("review dispatch: %v state=%s candidates=%s", err, state, route)
		}
		if code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), Capabilities: []string{string(contract.CapabilityStartAccessV1), contract.ReviewHarnessCapabilitiesV1, "codex", "git"}}, headers); code != 200 {
			t.Fatalf("review host poll %d %v", code, body)
		}
		receipt := contract.Receipt{HostId: host, CommandId: reviewCommand, ExecutionId: reviewRun, Status: contract.ReceiptStatusStarted}
		for i := 0; i < 2; i++ {
			if code, body := e.callJSON(t, "POST", contract.RouteReceipts.Path, receipt, headers); code != 200 {
				t.Fatalf("started receipt %d: %d %v", i, code, body)
			}
		}
		var started bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT started_at IS NOT NULL FROM execution WHERE id=$1`, reviewRun).Scan(&started); err != nil || !started {
			t.Fatalf("review started=%v err=%v", started, err)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1 AND kind='agent_run'),(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-progress' AND value->>'kind'='review' AND value->>'head'=$2)`, f.task, head).Scan(&reviewers, &spends); err != nil || reviewers != 1 || spends != 1 {
			t.Fatalf("after started replay reviewers=%d spends=%d err=%v", reviewers, spends, err)
		}
		if status := invoke("joint-review-stale", strings.Repeat("c", 40)); status < 400 {
			t.Fatalf("stale head admitted status %d", status)
		}
	})

	t.Run("direct submit admits once and fulfils", func(t *testing.T) {
		f := newFixture()
		before := runs(f)
		if err := submit(f, "review-replan:continue:"+f.pid, true); err != nil {
			t.Fatalf("confirmed continuation: %v", err)
		}
		if runs(f) != before+1 || !finished(f) {
			t.Fatalf("runs %d -> %d, finished %v", before, runs(f), finished(f))
		}
		idle(f)
		// Retry of the same id: no second run, no error. The other form of the fulfilled decision is automatic.
		if err := submit(f, "review-replan:continue:"+f.pid, true); err != nil || runs(f) != before+1 {
			t.Fatalf("retry of the same id: err=%v runs=%d", err, runs(f))
		}
		if err := submit(f, "review-replan:continue-branch:"+f.qid, true); !refusedByBudget(err) {
			t.Fatalf("other form after fulfilment: %v", err)
		}
	})
	t.Run("continue-branch first, then continue refused", func(t *testing.T) { // host offline, replan picks the other form
		f := newFixture()
		before := runs(f)
		if err := submit(f, "review-replan:continue-branch:"+f.qid, true); err != nil || runs(f) != before+1 {
			t.Fatalf("continue-branch: %v runs=%d", err, runs(f))
		}
		idle(f)
		if err := submit(f, "review-replan:continue:"+f.pid, true); !refusedByBudget(err) {
			t.Fatalf("second form: %v", err)
		}
	})
	t.Run("parked promotion", func(t *testing.T) {
		f := newFixture()
		before := runs(f)
		park(f, "review-replan:continue-branch:"+f.qid, nowMs())
		promote(f)
		if runs(f) != before+1 || !finished(f) {
			t.Fatalf("runs %d -> %d finished %v", before, runs(f), finished(f))
		}
		idle(f)
		park(f, "review-replan:continue:"+f.pid, nowMs())
		promote(f)
		if runs(f) != before+1 {
			t.Fatalf("the other form of a fulfilled decision started a second writer: %d", runs(f))
		}
	})
	t.Run("parked behind an ordinary message", func(t *testing.T) {
		f := newFixture()
		before := runs(f)
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + f.sid}, func(q *Request) error {
			return queuedMessagePut(q, &agentQueued{ID: newID(), SessionID: f.sid, ProjectID: "fleet", TaskID: f.task, RequestID: "ordinary-ahead",
				Text: "Hello.", State: "queued", CreatedAt: nowMs() - 5000, SentBy: testOwnerEmail, Source: "web"})
		}); err != nil {
			t.Fatal(err)
		}
		park(f, "review-replan:continue:"+f.pid, nowMs())
		promote(f)
		if runs(f) != before+1 {
			t.Fatalf("not admitted behind an ordinary message: %d -> %d", before, runs(f))
		}
	})
	negatives := map[string]string{
		"stale restart": `UPDATE problem SET question_id='old' WHERE id=$1`,
		"unanswered":    `UPDATE question SET state='open', answer=NULL WHERE id=$1`,
		"withdrawn":     `UPDATE question SET state='withdrawn' WHERE id=$1`,
		"other answer":  `UPDATE question SET answer='Cancel' WHERE id=$1`,
		"unapplied":     `UPDATE problem SET data = data - 'appliedAt' WHERE id=$1`,
		"finished":      `UPDATE problem SET data = jsonb_set(data, '{finished}', 'true') WHERE id=$1`,
	}
	for name, mutate := range negatives {
		t.Run("stays automatic: "+name, func(t *testing.T) {
			f := newFixture()
			if strings.Contains(mutate, "UPDATE question") {
				lifecycleSQL(t, e, mutate, f.qid)
			} else {
				lifecycleSQL(t, e, mutate, f.pid)
			}
			before := runs(f)
			if err := submit(f, "review-replan:continue:"+f.pid, true); !refusedByBudget(err) {
				t.Fatalf("live: %v", err)
			}
			park(f, "review-replan:continue-branch:"+f.qid, nowMs())
			promote(f)
			if runs(f) != before {
				t.Fatalf("parked: a run started")
			}
		})
	}
	t.Run("stays automatic: unrelated wake, recovery, auto-replan, foreign id, caller path", func(t *testing.T) {
		f := newFixture()
		for _, id := range []string{"wake:x", "recover:" + f.task + ":1:1", "review-replan:fresh:" + f.pid, "review-replan:continue:other", "verify-delivery:k"} {
			if err := submit(f, id, true); !refusedByBudget(err) {
				t.Fatalf("%s: %v", id, err)
			}
		}
		if err := submit(f, "review-replan:continue:"+f.pid, false); err == nil { // not the coordinator's replan path: the task waits for its replan
			t.Fatalf("caller-owned path admitted")
		}
		if finished(f) {
			t.Fatalf("a refused admission fulfilled the decision")
		}
	})
}
