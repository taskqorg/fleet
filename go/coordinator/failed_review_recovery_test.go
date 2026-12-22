package main

import (
	"context"
	"time"

	"fleet/contract"
	"strings"
	"testing"

	"fleet/coordinator/db"
)

// T-FLT-1213 item 1: Fleet's own stall escalations never block recovery; a real decision still does.
func TestStallEscalationDoesNotBlockRecovery(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name, data, options string
		blocks              bool
	}{
		{"work-stall escalation", `{"escalation":"work-stall","stallEscalation":true}`, `'["Retry","Diagnose","Cancel"]'`, false},
		{"owner deadline only-you card", `{"escalation":"only-you"}`, `'null'`, false},
		{"deadline only-you card with options", `{"escalation":"only-you"}`, `'["Cancel"]'`, false},
		{"stall only-you card with actions", `{"escalation":"only-you","stallEscalation":true}`, `'["Cancel"]'`, false},
		{"owner deadline card with object options", `{"escalation":"only-you"}`, `'{}'`, false},
		{"owner deadline only-you card with empty options", `{"escalation":"only-you"}`, `NULL`, false},
		{"authority decision with options", `{"escalation":"authority"}`, `'["Approve","Decline"]'`, true},
		{"decision without escalation key", `{}`, `'["Approve"]'`, true},
		{"closed-change decision", `{"escalation":"only-you","closedChange":{}}`, `'["Retry"]'`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, run, problem, question := newID(), newID(), newID(), newID(), newID()
			lifecycleTask(t, e, task, session, run, "succeeded")
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,text,options,asked_by,state,data,class)
				VALUES($1,'operator_decision','q',`+tc.options+`::jsonb,'fleet','open',$2::jsonb,'owner_action')`, question, tc.data)
			lifecycleSQL(t, e, `INSERT INTO problem(id,source,cause,state,text,question_id,data)
				VALUES($1,'task-recovery',$2,'open','p',$3,$4::jsonb)`, problem, "c:"+problem, question, `{"taskId":"`+task+`"}`)
			var refused string
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				tk, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &task})
				if err != nil {
					return err
				}
				if err := recoveryControlReadyFor(q, tk, latest, prCIRecovery, "retry", false, false, ""); err != nil {
					refused = err.Error()
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !tc.blocks && refused != "" {
				t.Fatalf("a stall card refused recovery: %q", refused)
			}
			if got := strings.Contains(refused, "human decision is pending"); got != tc.blocks {
				t.Fatalf("blocked by decision = %v (refusal %q), want %v", got, refused, tc.blocks)
			}
		})
	}
}

// T-FLT-1213 item 2: a failed review of the draft's head names its artifact for the writer's fix turn, and the
// stuck-task query lists the task until that fix turn is recorded.
func TestFailedReviewRoutesToWriter(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, session, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, session, run, "succeeded")
	review, reviewSession, artifact := newID(), newID(), newID()
	const head = "0123456789abcdef0123456789abcdef01234567"
	lifecycleSQL(t, e, `INSERT INTO session(id,directed_by) VALUES($1,$2)`, reviewSession, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,review_task_id,session_id,directed_by,started_at,ended_at)
		VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now()-interval '60 seconds',now())`, review, task, reviewSession, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO review_result_work(execution_id,status,artifact_id,delivered_at,attempts,next_attempt_at,review_head,verdict,verdict_summary)
		VALUES($1,'delivered',$2,now(),0,now(),$3,'fail','Fail: F1 breaks the acceptance')`, review, artifact, head)
	storeReviewArtifact(t, e, task, review, artifact)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason=$2 WHERE id=$1`, task, awaitingDeliveryProof)
	lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,proof,verification_key,stage_since)
		VALUES($1,$2::jsonb,'k',now())`, task, `{"headSha":"`+head+`","stage":"pr_open","repo":"invented/stuck","number":7}`)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,actor,project_id,value) VALUES($1,'publishing:invented/stuck','publish_draft','fixture','fleet',
		jsonb_build_object('headSha',$2::text,'number','7','isDraft',true))`, newID(), head)
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		row, err := q.db().TaskFailedDraftReview(q.ctx(), db.TaskFailedDraftReviewParams{TaskID: task, Head: head})
		if err != nil {
			return err
		}
		if row.ArtifactID != artifact || !strings.Contains(failedReviewFixText(row.ArtifactID, row.Summary), artifact) {
			t.Fatalf("failed review = %+v", row)
		}
		stuck, err := q.db().TasksStuckOnFailedReview(q.ctx(), 50)
		if err != nil {
			return err
		}
		if len(stuck) != 1 || stuck[0].TaskID != task {
			t.Fatalf("stuck tasks = %+v, want only %s", stuck, task)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A status receipt that says the change is ready removes it from the draft list; a draft receipt restores it.
	receipt := func(draft bool) {
		lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,actor,project_id,value) VALUES($1,'publishing:invented/stuck','status','fixture','fleet',
			jsonb_build_object('headSha',$2::text,'number','7','isDraft',$3::boolean))`, newID(), head, draft)
	}
	listed := func() int {
		n := 0
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			stuck, err := q.db().TasksStuckOnFailedReview(q.ctx(), 50)
			n = len(stuck)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	receipt(false)
	if n := listed(); n != 0 {
		t.Fatalf("a ready change is listed as a draft: %d", n)
	}
	receipt(true)
	if n := listed(); n != 1 {
		t.Fatalf("a change converted back to draft is not listed: %d", n)
	}
	// A later Pass on the same head clears the Fail.
	later, laterSession := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO session(id,task_id,directed_by) VALUES($1,$2,$3)`, laterSession, task, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,ended_at)
		VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now(),now())`, later, task, laterSession, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO review_result_work(execution_id,status,artifact_id,delivered_at,attempts,next_attempt_at,review_head,verdict)
		VALUES($1,'delivered',$2,now()+interval '1 second',0,now(),$3,'pass')`, later, newID(), head)
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		stuck, err := q.db().TasksStuckOnFailedReview(q.ctx(), 50)
		if err != nil || len(stuck) != 0 {
			t.Fatalf("after a later Pass: %+v, %v", stuck, err)
		}
		if id, _, err := failedReviewForHead(q, task, head); err != nil || id != "" {
			t.Fatalf("failed review after a Pass = %q, %v", id, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func storeReviewArtifact(t *testing.T, e *testCoordEnv, task, run, id string) {
	t.Helper()
	lifecycleSQL(t, e, `INSERT INTO artifact (id,task_id,execution_id,scope,content_hash,size,media_type,name,state,role)
		VALUES ($1,$2,$3,'prod',$4,6,'text/markdown','review-reply.md','stored','original')`, id, task, run, sha256hex([]byte(id)))
}

// T-FLT-1213 item 3: a writer's decision request becomes a question for the task's managing bot.
func TestWriterDecisionRequestBecomesQuestion(t *testing.T) {
	text, ok := writerDecisionRequest("Pushed the fix.\n- Decision needed: fix the flaky wait here, or split it?\n")
	if !ok || text != "fix the flaky wait here, or split it?" {
		t.Fatalf("request = %q, %v", text, ok)
	}
	if _, ok := writerDecisionRequest("No decision is needed."); ok {
		t.Fatal("plain prose is not a request")
	}
	e := openTestCoordinator(t, false)
	task, session, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, session, run, "succeeded")
	summary := "Decision needed: fix here or split?"
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return recordWriterDecision(q, run, task, "", &summary)
	}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND state='open' AND request_id=$2`,
		task, "writer-decision:"+run).Scan(&n); err != nil || n != 1 {
		t.Fatalf("questions = %d, %v", n, err)
	}
}

// T-FLT-1213 item 3 on the real path: worker_done during the active turn becomes a question for the project's PM
// bot, also when the completion itself is refused because the writer's change is still a draft.
func TestActiveWorkerDoneDecisionBecomesQuestion(t *testing.T) {
	for _, draft := range []bool{false, true} {
		name := "no change"
		if draft {
			name = "draft refused"
		}
		t.Run(name, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			bot := newID()
			e.opInto(t, "bot_settings_save", doc{"botId": bot, "projectId": "specq", "baseRevision": 0, "settings": doc{
				"name": "Synthetic PM", "purpose": "fixture", "profileId": "pm", "instructions": "fixture", "soul": "fixture",
			}}, e.ownerHeaders(), &doc{})
			host, task, session, run, command := "wd-host", newID(), newID(), newID(), newID()
			headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
			lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state) VALUES ($1,'specq','Invented decision','in_progress')`, task)
			lifecycleSQL(t, e, `INSERT INTO session(id,project_id,task_id,directed_by) VALUES ($1,'specq',$2,$3)`, session, task, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,project_id,task_id,host_id,started_at,data)
			 VALUES ($1,'agent_run','running','confirmed',$2,'specq',$3,$4,now(),'{}')`, run, session, task, host)
			lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,project_id,kind,status,payload)
			 VALUES ($1,$2,$3,$4,'specq','start','started','{}')`, command, run, session, host)
			if draft {
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					return audit(q, "publishing:invented/decision", "publish_draft", nil, contract.PublishingHostRecord{
						ProjectId: ptr("specq"), SourceExecutionId: &run, Number: 9, State: "OPEN", IsDraft: true,
						Provider: "github", Host: "github.com", Repo: "invented/decision", HeadSha: strings.Repeat("c", 40),
						Branch: "fleet/" + session, BaseBranch: ptr("main"),
					}, auditExtra{ProjectID: ptr("specq")})
				}); err != nil {
					t.Fatal(err)
				}
			}
			status, rpc := e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{
				HostId: host, CommandId: command, ExecutionId: ptr(run), AgentToolKey: ptr("decision"),
				Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{"name": "worker_done",
					"arguments": doc{"executionId": run, "outcome": "succeeded", "summary": "Pushed.\nDecision needed: fix here or split?"}}}),
			}, headers)
			if status != 200 {
				t.Fatalf("worker_done status %d %v", status, rpc)
			}
			if draft && !strings.Contains(string(jsonBytes(rpc)), "delivery-draft") {
				t.Fatalf("the draft completion was not refused: %v", rpc)
			}
			var text, options, addressed string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text, options::text, coalesce(addressed_to,'') FROM question
				WHERE task_id=$1 AND state='open' AND request_id=$2`, task, "writer-decision:"+run).Scan(&text, &options, &addressed); err != nil {
				t.Fatalf("no question for the active turn's decision request: %v", err)
			}
			if text != "fix here or split?" || !strings.Contains(options, "Split the work") || addressed != "bot:"+bot {
				t.Fatalf("question = %q %s addressed to %q, want the PM bot %s", text, options, addressed, bot)
			}
		})
	}
}

// T-FLT-1213 item 2 on the real path: the delivery recovery pass gives the writer one fix turn per failed review
// report, naming its artifact, and a new head gets a turn that asks for a re-review. A draft that also conflicts
// with its base takes the rebase route and keeps the same per-report identity, and a new Fail on the same head
// gets its own turn (review F3, R-FLT-43180).
func TestFailedReviewGetsOneWriterFixTurnPerReport(t *testing.T) {
	t.Run("draft", func(t *testing.T) { failedReviewFixTurns(t, false) })
	t.Run("conflicting draft", func(t *testing.T) { failedReviewFixTurns(t, true) })
}

func failedReviewFixTurns(t *testing.T, conflict bool) {
	e := openTestCoordinator(t, false)
	const project, repo = "invented-failed-review", "invented/failed-review"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos":     []doc{{"remote": "https://github.com/" + repo + ".git", "defaultBranch": "release"}},
			"execution": doc{"forge": true}, "integration": doc{"mode": "pr"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented delivery fixture."}},
	}}, e.ownerHeaders(), &doc{})
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting delivery proof' WHERE id=$1", id, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2,payload='{"access":"write","branch":true,"agentConfig":{"id":"coding-worker"}}' WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", run, project)
	lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,turns,execution_id)
	 VALUES($1,$2,now()-interval '1 minute',2,$3)`, id, project, run)
	branch := "fleet/" + sid
	head := strings.Repeat("a", 40)
	ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: repo}
	publish := func(head string) {
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return audit(q, "publishing:"+repo, "publish_draft", nil, contract.PublishingHostRecord{
				ProjectId: ptr(project), SourceExecutionId: &run, Number: 42, State: "OPEN", IsDraft: true,
				Provider: ref.Provider, Host: ref.Host, Repo: repo, HeadSha: head, Branch: branch, BaseBranch: ptr("release"),
			}, auditExtra{ProjectID: ptr(project)})
		}); err != nil {
			t.Fatal(err)
		}
	}
	read := func(head string) deliveryRecoveryRead {
		return func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			pr := ghPull{Number: 42, Draft: true, State: "open", URL: "https://github.com/" + repo + "/pull/42"}
			pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, branch, repo, "release"
			if conflict {
				pr.Mergeable, pr.MergeState = ptr(false), "dirty"
			}
			*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
			return jsonBytes(pr), nil
		}
	}
	failReview := func(head string) string {
		review, reviewSession, artifact := newID(), newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO session(id,directed_by) VALUES($1,$2)`, reviewSession, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,review_task_id,session_id,directed_by,started_at,ended_at)
			VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now()-interval '60 seconds',now())`, review, id, reviewSession, testOwnerEmail)
		storeReviewArtifact(t, e, id, review, artifact)
		lifecycleSQL(t, e, `INSERT INTO review_result_work(execution_id,status,artifact_id,delivered_at,attempts,next_attempt_at,review_head,verdict,verdict_summary)
			VALUES($1,'delivered',$2,now(),0,now(),$3,'fail','Fail: F1 is open')`, review, artifact, head)
		return artifact
	}
	inputs := func() (admissions int, last string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), coalesce((SELECT x.data->'dispatch'->>'input' FROM execution x
			WHERE x.id = (SELECT value->>'executionId' FROM audit_log WHERE target='task:'||$1 AND field='delivery-recovery-admission' ORDER BY seq DESC LIMIT 1)),'')
			FROM audit_log WHERE target='task:'||$1 AND field='delivery-recovery-admission'`, id).Scan(&admissions, &last); err != nil {
			t.Fatal(err)
		}
		return
	}
	// finish: the admitted writer turn ends without a new head, so only the per-report identity holds the next pass.
	finish := func() {
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now() WHERE task_id=$1 AND state NOT IN ('succeeded','failed','cancelled')`, id)
		lifecycleSQL(t, e, `UPDATE queued_message SET state='delivered' WHERE task_id=$1 AND state='queued'`, id)
	}
	publish(head)
	artifact := failReview(head)
	for range 3 {
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read(head))
		finish()
	}
	n, input := inputs()
	if n != 1 || !strings.Contains(input, artifact) {
		t.Fatalf("admissions = %d, want one turn naming %s; input %q", n, artifact, input)
	}
	// A new Fail on the same head is a new report: it gets its own turn, whatever the earlier ladder did.
	artifact2 := failReview(head)
	for range 2 {
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read(head))
		finish()
	}
	n, input = inputs()
	if n != 2 || !strings.Contains(input, artifact2) {
		t.Fatalf("admissions = %d, want a second turn naming the new report %s; input %q", n, artifact2, input)
	}
	// The writer pushes a fix: a new head gets a turn that asks for an independent re-review.
	head2 := strings.Repeat("b", 40)
	publish(head2)
	deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read(head2))
	n, input = inputs()
	if n != 3 || !strings.Contains(input, "start a new independent review") {
		t.Fatalf("admissions = %d, want a third turn asking for a re-review; input %q", n, input)
	}
}

// A structured review reply carries its report in the report field; its Fail must reach the stored verdict.
func TestStructuredReviewReplyKeepsItsVerdict(t *testing.T) {
	report := "head_sha: " + strings.Repeat("d", 40) + "\n\n## Verdict\n\nFail: F1 is open\n"
	_, verdict, _ := reviewVerdictDetail(reviewReportText(string(jsonBytes(doc{"report": report}))))
	if verdict != reviewFail {
		t.Fatalf("verdict of a structured reply = %q", verdict)
	}
	if _, verdict, _ := reviewVerdictDetail(reviewReportText(report)); verdict != reviewFail {
		t.Fatalf("verdict of a plain reply = %q", verdict)
	}
}
