package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestProblemRecoverOfferAcceptance(t *testing.T) {
	e := openTestCoordinator(t, false)
	const (
		bot         = "fixture-offer-duty"
		dutyRun     = "fixture-offer-duty-run"
		dutyHost    = "fixture-offer-host"
		dutyCommand = "fixture-offer-command"
		repo        = "example/recovery-fixture"
		prURL       = "https://github.com/" + repo + "/pull/1"
		liveCheck   = "Check installed fixture"
		reason      = "Recovered a retained result."
	)
	headers := e.ownerHeaders()
	for _, project := range []string{"recovery-auto", "recovery-manual", "recovery-unset"} {
		integration := doc{"mode": "pr", "autoMerge": true}
		if project != "recovery-unset" {
			integration["autoAccept"] = project == "recovery-auto"
		}
		e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
			"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"}, "integration": integration,
				"repos": []doc{{"remote": "https://github.com/" + repo + ".git"}}},
			"contextFiles": []doc{{"path": "rules.md", "text": "Recovery fixture."}},
		}}, headers, &doc{})
	}
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ($1,'recovery-auto',$2,1)`, bot, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
		VALUES ($1,1,'Duty','Recovery','pm','','','','UTC',true,'{"problems":{"system":true}}')`, bot)
	hostHeaders := map[string]string{"Authorization": "Bearer " + e.registerHost(t, dutyHost)}
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,bot_id,directed_by,host_id)
		VALUES ($1,'agent_run','running','confirmed',$2,$3,$4)`, dutyRun, bot, testOwnerEmail, dutyHost)
	lifecycleSQL(t, e, `INSERT INTO command (id,execution_id,host_id,kind,status,handed_out)
		VALUES ($1,$2,$3,'start','started',true)`, dutyCommand, dutyRun, dutyHost)

	readRecovery := func(t *testing.T, problem string) *contract.ProblemRecoveryEligibility {
		t.Helper()
		code, rpc := e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{
			HostId: dutyHost, CommandId: dutyCommand, ExecutionId: ptr(dutyRun),
			Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{
				"name": "problem_get", "arguments": doc{"id": problem},
			}}),
		}, hostHeaders)
		var envelope struct{ Content []struct{ Text string } }
		if code != 200 || json.Unmarshal(jsonBytes(rpc["result"]), &envelope) != nil || len(envelope.Content) != 1 {
			t.Fatalf("problem_get via duty MCP: %d %v", code, rpc)
		}
		var reply contract.ProblemGetReply
		if err := json.Unmarshal([]byte(envelope.Content[0].Text), &reply); err != nil {
			t.Fatal(err)
		}
		if reply.Recovery == nil {
			t.Fatal("assigned duty bot received no recovery guidance")
		}
		return reply.Recovery
	}

	for _, tc := range []struct {
		name, project, requirements, destination  string
		accepted, delivered, earlier              bool
		recoveryState, offerStatus, blockedReason string
		closeBeforeRead, closeAfterRead, stale    bool
	}{
		{name: "diagnostic", requirements: `{"requireHumanAcceptance":false}`, accepted: true},
		{name: "merged", destination: prURL, delivered: true, accepted: true},
		{name: "unverified-pr", destination: prURL, offerStatus: "needs_evidence", blockedReason: awaitingDeliveryProof},
		{name: "missing-live-check", destination: prURL, delivered: true, requirements: string(jsonBytes(doc{"liveCheck": liveCheck})),
			offerStatus: "needs_evidence", blockedReason: awaitingLiveCheckProof},
		{name: "closed", closeBeforeRead: true, recoveryState: "closed", blockedReason: "Expected an open task recovery Problem"},
		{name: "closes-after-preview", closeAfterRead: true, blockedReason: "Expected an open task recovery Problem"},
		{name: "stale", stale: true, recoveryState: "stale", blockedReason: "The Problem describes an earlier execution"},
		{name: "project-disabled", project: "recovery-manual"},
		{name: "project-unset", project: "recovery-unset"},
		{name: "explicit-human", requirements: `{"acceptance":"human"}`},
		{name: "task-opt-out", requirements: `{"autoAccept":false}`},
		{name: "visual", requirements: `{"visualImpact":"visual"}`},
		{name: "earlier-result", earlier: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskID, sid, run := newID(), newID(), newID()
			project := firstString(tc.project, "recovery-auto")
			lifecycleTask(t, e, taskID, sid, run, "succeeded")
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,completion_requirements=$3,result_destination=$4 WHERE id=$1`,
				taskID, project, firstString(tc.requirements, "{}"), tc.destination)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run, project)
			latest := run
			if tc.earlier || tc.stale {
				newer := newID()
				lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,task_id,session_id,project_id,started_at,ended_at)
					VALUES ($1,'agent_run','failed','confirmed',$2,$3,$4,now(),now())`, newer, taskID, sid, project)
				if tc.earlier {
					latest = newer
				}
			}
			artifactID := newID()
			lifecycleSQL(t, e, `INSERT INTO artifact (id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state)
				VALUES ($1,$2,$3,$4,'prod',$5,6,'text/plain','result.txt','stored')`,
				artifactID, project, taskID, run, sha256hex([]byte("result")))
			if tc.delivered {
				pr := deliverySnapPR{SnapDelivered: true, deliveryMergedPR: deliveryMergedPR{
					Repo: repo, Number: 1, URL: prURL, Stage: "merged",
					DeliveredAt: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
					HeadSHA:     strings.Repeat("a", 40), MergeSHA: strings.Repeat("b", 40),
				}}
				check := ""
				if tc.name == "missing-live-check" {
					check, pr.Stage = liveCheck, "installed"
				}
				lifecycleSQL(t, e, `INSERT INTO task_delivery_result (task_id,project_id,proof,verification_key) VALUES ($1,$2,$3,$4)`,
					taskID, project, jsonBytes(pr), deliveryCheckKey(taskID, check, pr.deliveryMergedPR))
			}
			if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
				task, err := taskLoad(q, taskID)
				if err != nil {
					return err
				}
				return taskRecoveryProblem(q, task, latest, sid, reason, "result")
			}); err != nil {
				t.Fatal(err)
			}
			problem := assertTaskRecoveryProblem(t, e, taskID, "result", reason)
			apply := func(action string) (any, error) {
				var reply any
				err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
					q.person = &Person{Email: testOwnerEmail, Owner: true}
					q.agent = "execution:" + dutyRun
					var err error
					reply, err = e.app.runOp(q, "problem_recover", jsonBytes(doc{"id": problem, "action": action, "reason": reason}), nil)
					return err
				})
				return reply, err
			}
			closeProblem := func() {
				if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
					return problemClose(q, taskRecoveryCause(taskID, "result"))
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.closeBeforeRead {
				closeProblem()
			}
			recovery := readRecovery(t, problem)
			if recovery.State != firstString(tc.recoveryState, "current") {
				t.Fatalf("unexpected recovery guidance: %+v", recovery)
			}
			if recovery.State == "current" {
				if len(recovery.Actions) != 5 {
					t.Fatalf("want five recovery actions, got %+v", recovery.Actions)
				}
				actions := map[string]contract.ProblemRecoveryAction{}
				for _, action := range recovery.Actions {
					actions[action.Action] = action
				}
				if offer := actions["offer"]; offer.Status != firstString(tc.offerStatus, "eligible") ||
					tc.offerStatus != "" && deref(offer.Reason) != tc.blockedReason {
					t.Fatalf("unexpected offer eligibility: %+v", offer)
				}
				retry := actions["retry"]
				if retry.Status != "blocked" || deref(retry.Reason) != "This recovery cause does not authorize a retry" {
					t.Fatalf("unexpected retry eligibility: %+v", retry)
				}
				if tc.name == "diagnostic" {
					_, err := apply("retry")
					var refusal *HTTPError
					if !errors.As(err, &refusal) || refusal.Code != 409 || refusal.Msg != deref(retry.Reason) {
						t.Fatalf("retry apply disagreed with the read: %v", err)
					}
					var direct contract.ProblemGetReply
					e.opInto(t, "problem_get", doc{"id": problem}, headers, &direct)
					if direct.Recovery == nil || direct.Recovery.State != "current" || len(direct.Recovery.Actions) != 4 ||
						slices.ContainsFunc(direct.Recovery.Actions, func(a contract.ProblemRecoveryAction) bool { return a.Action == "supersede" }) {
						t.Fatalf("full-access operator did not receive the scoped recovery preview: %+v", direct.Recovery)
					}
				}
			} else if deref(recovery.Reason) != tc.blockedReason || len(recovery.Actions) != 0 {
				t.Fatalf("unexpected recovery blocker: %+v", recovery)
			}
			if tc.closeAfterRead {
				closeProblem()
			}
			reply, err := apply("offer")

			var task contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": taskID}, headers, &task)
			var open contract.QuestionsListReply
			e.opInto(t, "questions_list", doc{"taskId": taskID, "state": "open", "forPeople": true}, headers, &open)
			if tc.blockedReason != "" {
				var conflict *HTTPError
				if !errors.As(err, &conflict) || conflict.Code != 409 || conflict.Msg != tc.blockedReason || task.State == "completed" || len(open.Questions) != 0 {
					t.Fatalf("want recovery refused with the expected reason, got %v, task %s and %d open offers", err, task.State, len(open.Questions))
				}
				if !tc.closeBeforeRead && !tc.closeAfterRead {
					assertTaskRecoveryProblem(t, e, taskID, "result", reason)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			offered := reply.(contract.ProblemRecoverReply)
			if offered.Problem.State != "closed" || offered.QuestionId == nil {
				t.Fatalf("recovery did not close the Problem and retain the offer: %+v", offered)
			}
			var question contract.QuestionRow
			for _, row := range task.Questions {
				if row.Id == *offered.QuestionId {
					question = row
					break
				}
			}
			if deref(question.ExecutionId) != run || !slices.Equal(jsonStrings(question.ArtifactIds), []string{artifactID}) {
				t.Fatalf("wrong result provenance: %+v", question)
			}
			if tc.accepted {
				if task.State != "completed" || deref(task.AcceptedBy) != "fleet" || !slices.Equal(task.AcceptedArtifactIds, []string{artifactID}) ||
					question.State != "answered" || deref(question.Answer) != "accepted" || len(open.Questions) != 0 {
					t.Fatalf("want completed task and answered receipt without an open card, got %s, %+v, %d open", task.State, question, len(open.Questions))
				}
				return
			}
			var humanOnly bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data ? 'humanOnly' FROM question WHERE id=$1`, question.Id).Scan(&humanOnly); err != nil {
				t.Fatal(err)
			}
			if humanOnly || task.State == "completed" || len(open.Questions) != 1 || open.Questions[0].Id != question.Id {
				t.Fatalf("want an open offer, got humanOnly=%t, task %s, offers %+v", humanOnly, task.State, open.Questions)
			}
		})
	}
}

// A scoped operator can use the duty checks for tasks it directs. The
// operator's read, mutation and audit share the same scope.
func TestTaskOperatorProblemRecovery(t *testing.T) {
	e := openTestCoordinator(t, false)
	const machine, project, client = "fleet-machine-recovery", "desiign", "invented-recovery.access"
	lifecycleSQL(t, e, `INSERT INTO person(email,name,roles,owner,loaded_at) VALUES($1,$1,ARRAY['operator'],false,now())`, machine)
	lifecycleSQL(t, e, `INSERT INTO service_grant(name,project_id,request_id,asked_by,role,project_ids,approved_at,adopted_at,expires_at,provider_check,binding_check,client_id)
		VALUES($1,$2,'invented-recovery',$3,'operator',ARRAY[$2],now(),now(),now()+interval '1 hour','','',$4)`, machine, project, testOwnerEmail, client)
	if err := e.app.loadMachinePeople(e.ctx); err != nil {
		t.Fatal(err)
	}
	h := e.ownerHeaders()
	h["X-Fleet-Person"] = client
	newProblem := func(t *testing.T, project, director, state, cause string) (string, string, string) {
		t.Helper()
		task, sid, run := newID(), newID(), newID()
		wait := awaitingRecovery
		if state == "succeeded" {
			wait = awaitingResult
		}
		lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,directed_by,state,wait_reason)
			VALUES($1,$1,$2,$3,'waiting',$4)`, task, project, director, wait)
		lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)`, sid, task, project, director)
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at,ended_at)
			VALUES($1,'agent_run',$2::execution_state,'confirmed',$3,$4,$5,$6,now()-interval '1 minute',now())`, run, state, task, sid, project, director)
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			row, err := taskLoad(q, task)
			if err != nil {
				return err
			}
			return taskRecoveryProblem(q, row, run, sid, "Recovery authority fixture", cause)
		}); err != nil {
			t.Fatal(err)
		}
		return task, sid, assertTaskRecoveryProblem(t, e, task, cause, "Recovery authority fixture")
	}
	const reason = "Recovered existing task evidence."
	for _, tc := range []struct {
		name, action, state, cause string
	}{
		{"retry", "retry", "failed", "run_failed"},
		{"offer", "offer", "succeeded", "missing_result"},
		{"fail", "fail", "failed", "run_failed"},
		{"fail_with_open_authority", "fail", "succeeded", "worker_incomplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			director := testOwnerEmail
			if tc.action == "retry" {
				director = machine
			}
			task, sid, problem := newProblem(t, project, director, tc.state, tc.cause)
			args := doc{"id": problem, "action": tc.action, "reason": reason}
			var authorityQuestion, authorityCode, partialReport string
			if tc.action == "fail" {
				authorityQuestion = newID()
				parentProblem := newID()
				lifecycleSQL(t, e, `INSERT INTO question (id,kind,text,options,data)
					VALUES ($1,'operator_decision','Authorize measurements','["Authorize","Monitor"]',
					jsonb_build_object('problemId',$2::text,'escalation','only-you'))`, authorityQuestion, parentProblem)
				lifecycleSQL(t, e, `INSERT INTO problem (id,cause,source,phase,text,work,question_id)
					SELECT $1,'test:allocation:'||$1,'test','escalated','Measure allocation',code,$2 FROM task WHERE id=$3`,
					parentProblem, authorityQuestion, task)
				if tc.name == "fail_with_open_authority" {
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM question WHERE id=$1`, authorityQuestion).Scan(&authorityCode); err != nil {
						t.Fatal(err)
					}
					const formerCode = "Q-LGC-598"
					lifecycleSQL(t, e, `INSERT INTO entity_code (code,entity_id,type,superseded_by) VALUES ($1,$2,'Q',$3)`,
						formerCode, authorityQuestion, authorityCode)
					args["authorityQuestionId"] = formerCode
					args["reason"] = "Retry requires the measurements covered by " + authorityCode + "."
					lifecycleSQL(t, e, `UPDATE problem SET work='https://github.com/example/project/pull/1' WHERE id=$1`, parentProblem)
					if status, _ := e.callJSON(t, "POST", "/api/ops/problem_recover", args, h); status != 409 {
						t.Fatalf("unlinked decision returned %d", status)
					}
					lifecycleSQL(t, e, `UPDATE execution e SET data=jsonb_build_object('report',jsonb_build_object(
						'outcome','failed','summary','Awaiting allocation evidence for P-'||p.seq))
						FROM problem p WHERE e.task_id=$1 AND p.id=$2`, task, parentProblem)
					closing, err := e.ownerStore.pool.Begin(e.ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer closing.Rollback(e.ctx) //nolint:errcheck
					if _, err := closing.Exec(e.ctx, `UPDATE problem SET state='closed' WHERE id=$1`, parentProblem); err != nil {
						t.Fatal(err)
					}
					if status, payload := e.callJSON(t, "POST", "/api/ops/problem_recover", args, h); status != 409 ||
						payload["message"] != "The authority decision is changing. Recheck the current decision." {
						t.Fatalf("failure during authority closure returned %d: %+v", status, payload)
					}
					if err := closing.Commit(e.ctx); err != nil {
						t.Fatal(err)
					}
					if status, _ := e.callJSON(t, "POST", "/api/ops/problem_recover", args, h); status != 409 {
						t.Fatalf("failure after authority closure returned %d", status)
					}
					lifecycleSQL(t, e, `UPDATE problem SET state='open' WHERE id=$1`, parentProblem)
					partialReport = newID()
					lifecycleSQL(t, e, `INSERT INTO artifact (id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state,required)
						SELECT $1,project_id,task_id,id,'prod',$2,7,'text/plain','partial.txt','stored',true FROM execution WHERE task_id=$3`,
						partialReport, sha256hex([]byte("partial")), task)
				}
			}
			if tc.action == "offer" {
				lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE task_id=$1`, task)
				args := doc{"id": problem, "action": "fail", "reason": reason}
				status, payload := e.callJSON(t, "POST", "/api/ops/problem_recover", args, h)
				if status != 409 || payload["message"] != "An eligible retained result is available. Offer it to settle the task." {
					t.Fatalf("operator could discard the retained result: %d %+v", status, payload)
				}
			}
			var preview contract.ProblemGetReply
			e.opInto(t, "problem_get", doc{"id": problem}, h, &preview)
			if preview.Recovery == nil || preview.Recovery.State != "current" ||
				!slices.ContainsFunc(preview.Recovery.Actions, func(a contract.ProblemRecoveryAction) bool { return a.Action == tc.action && a.Status == "eligible" }) ||
				slices.ContainsFunc(preview.Recovery.Actions, func(a contract.ProblemRecoveryAction) bool { return a.Action == "supersede" }) {
				t.Fatalf("incorrect recovery preview: %+v", preview.Recovery)
			}
			if tc.action == "fail" {
				args := doc{"id": problem, "action": "supersede", "reason": reason, "sourceTaskId": newID(), "prUrl": "https://github.com/example/project/pull/1"}
				if status, _ := e.callJSON(t, "POST", "/api/ops/problem_recover", args, h); status != 403 {
					t.Fatalf("operator supersession returned %d", status)
				}
				lifecycleSQL(t, e, `UPDATE task SET state='paused' WHERE id=$1`, task)
				if status, _ := e.callJSON(t, "POST", "/api/ops/problem_recover", doc{"id": problem, "action": "fail", "reason": reason}, h); status != 409 {
					t.Fatalf("operator recovery bypassed the pause: %d", status)
				}
				lifecycleSQL(t, e, `UPDATE task SET state='waiting' WHERE id=$1`, task)
			}
			var result contract.ProblemRecoverReply
			e.opInto(t, "problem_recover", args, h, &result)
			if result.Problem.State != "closed" || tc.action == "offer" && result.QuestionId == nil {
				t.Fatalf("recovery did not settle: %+v", result)
			}
			if tc.action == "fail" {
				var detail contract.TaskDetail
				e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &detail)
				if detail.State != "failed" {
					t.Fatalf("recovery did not fail the task: %s", detail.State)
				}
				if authorityCode != "" {
					if len(detail.Questions) != 0 {
						t.Fatalf("linked authority decision already covers the blocked retry: %+v", detail.Questions)
					}
					var questionState, artifactState string
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.state,a.state FROM question q CROSS JOIN artifact a
						WHERE q.id=$1 AND a.id=$2`, authorityQuestion, partialReport).Scan(&questionState, &artifactState); err != nil ||
						questionState != "open" || artifactState != "stored" {
						t.Fatalf("authority decision or partial report changed: %q %q (%v)", questionState, artifactState, err)
					}
				} else if len(detail.Questions) != 1 || detail.Questions[0].State != "open" ||
					!slices.Contains(tgChoices(detail.Questions[0].Options), retryFailedTask) {
					t.Fatalf("eligible retry lost its failure triage: %s, %+v", detail.State, detail.Questions)
				}
			}
			if tc.action == "retry" {
				var actualDirector, actualSession string
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT directed_by,session_id FROM execution WHERE id=$1`, result.ExecutionId).
					Scan(&actualDirector, &actualSession)
				if err != nil || actualDirector != machine || actualSession != sid {
					t.Fatalf("retry did not preserve its director and conversation: %s %s %v", actualDirector, actualSession, err)
				}
			}
			var actor, auditReason, auditNote string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT actor,payload->>'reason',coalesce(payload->>'note','')
				FROM audit_log WHERE target=$1 AND field='recovery'`, "task:"+task).
				Scan(&actor, &auditReason, &auditNote); err != nil || actor != machine || !strings.HasSuffix(auditReason, args["reason"].(string)) {
				t.Fatalf("recovery audit = %q %q (%v)", actor, auditReason, err)
			}
			if authorityCode != "" && auditNote != "Open retry prerequisite: "+authorityCode {
				t.Fatalf("recovery audit lost the authority reference: %q", auditNote)
			}
		})
	}
	for _, tc := range []struct{ project, director string }{{"fleet", testOwnerEmail}, {"fleet", machine}} {
		_, _, problem := newProblem(t, tc.project, tc.director, "failed", "run_failed")
		if status, _ := e.callJSON(t, "POST", "/api/ops/problem_get", doc{"id": problem}, h); status != 404 {
			t.Fatalf("out-of-scope problem read returned %d", status)
		}
		if status, _ := e.callJSON(t, "POST", "/api/ops/problem_recover", doc{"id": problem, "action": "fail", "reason": reason}, h); status != 403 && status != 404 {
			t.Fatalf("out-of-scope recovery returned %d", status)
		}
	}
}

func TestProblemGetRecoveryEligibilitySharesReadinessAndScopesInstalledLookups(t *testing.T) {
	e := openTestCoordinator(t, false)
	const (
		project  = "fleet"
		bot      = "fixture-installed-duty"
		dutyRun  = "fixture-installed-duty-run"
		dutyHost = "fixture-installed-host"
		repo     = "taskqorg/fleet"
		taskID   = "fixture-installed-task"
		sessID   = "fixture-installed-sess"
		pubExec  = "fixture-installed-pub"
		failExec = "fixture-installed-fail"
		probID   = "fixture-installed-prob"
		headSHA  = "6d9c7f2dc7f86c2170ded7d8df06980ff34da029"
		mergeSHA = "413815801ec9553d1943ff5a568b56148fe8c7c1"
	)
	headers := e.ownerHeaders()
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{
			"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"integration": doc{"mode": "pr", "autoMerge": true, "autoAccept": true},
			"repos":       []doc{{"remote": "https://github.com/" + repo + ".git"}},
		},
		"contextFiles": []doc{{"path": "rules.md", "text": "Installed recovery fixture."}},
	}}, headers, &doc{})

	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ($1,$2,$3,1)`, bot, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
		VALUES ($1,1,'HAL0','Recovery','pm','','','','UTC',true,'{"problems":{"system":true}}')`, bot)
	e.registerHost(t, dutyHost)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,bot_id,directed_by,host_id,project_id)
		VALUES ($1,'agent_run','running','confirmed',$2,$3,$4,$5)`, dutyRun, bot, testOwnerEmail, dutyHost, project)

	lifecycleSQL(t, e, `INSERT INTO task (id,project_id,title,state,wait_reason,result_destination,completion_requirements,directed_by)
		VALUES ($1,$2,'Installed task','waiting','awaiting recovery','Merged pull request in taskqorg/fleet.','{"visualImpact":"nonvisual"}',$3)`,
		taskID, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session (id,project_id,task_id,directed_by) VALUES ($1,$2,$3,$4)`, sessID, project, taskID, testOwnerEmail)
	now := time.Now().UTC()
	lifecycleSQL(t, e, `INSERT INTO execution (id,project_id,task_id,session_id,kind,state,observation,started_at,ended_at,data)
		VALUES ($1,$2,$3,$4,'agent_run','succeeded','confirmed',$5,$6,'{"report":{"outcome":"succeeded","summary":"done"}}')`,
		pubExec, project, taskID, sessID, now.Add(-20*time.Minute), now.Add(-15*time.Minute))
	lifecycleSQL(t, e, `INSERT INTO execution (id,project_id,task_id,session_id,kind,state,observation,started_at,ended_at,data)
		VALUES ($1,$2,$3,$4,'agent_run','succeeded','confirmed',$5,$6,'{"report":{"outcome":"failed","summary":"no liveCheck"}}')`,
		failExec, project, taskID, sessID, now.Add(-5*time.Minute), now.Add(-1*time.Minute))

	proof := jsonBytes(deliveryMergedPR{
		Repo: repo, Number: 1861, URL: "https://github.com/" + repo + "/pull/1861",
		Branch: "fleet/" + sessID, HeadSHA: headSHA, MergeSHA: mergeSHA,
		MergedAt: now.Add(-12 * time.Minute).Format(time.RFC3339),
		Delivered: true, DeliveredAt: now.Add(-8 * time.Minute).Format(time.RFC3339),
		Stage: "installed", Release: "v1.261210.16",
	})
	lifecycleSQL(t, e, `INSERT INTO task_delivery_result (task_id,project_id,proof,verification_key) VALUES ($1,$2,$3,'key')`, taskID, project, proof)
	lifecycleSQL(t, e, `INSERT INTO task_recovery (task_id,generation,execution_id,deadline) VALUES ($1,1,$2,now())`, taskID, failExec)
	lifecycleSQL(t, e, `INSERT INTO problem (id,cause,source,project_id,text,data,state,owner_bot_id)
		VALUES ($1,$2,'task-recovery',$3,'worker incomplete',$4,'open',$5)`,
		probID, "problem:task-recovery:"+taskID+":worker_incomplete", project,
		jsonBytes(doc{"taskId": taskID, "executionId": failExec}), bot)
	lifecycleSQL(t, e, `INSERT INTO artifact (id,project_id,task_id,execution_id,name,role,scope,state,required,media_type,size,content_hash)
		VALUES ('art-direct',$1,$2,$3,'direct.md','original','prod','stored',true,'text/markdown',4,'h1'),
		       ('art-exec',$1,NULL,$3,'exec.md','original','prod','stored',true,'text/markdown',4,'h2')`,
		project, taskID, pubExec)
	lifecycleSQL(t, e, `INSERT INTO audit_log (id,project_id,actor,target,field,value)
		VALUES ('a-pub',$1,'fleet','publishing:taskqorg/fleet','publish_draft',$2),
		       ('a-rev',$1,'fleet','forge:taskqorg/fleet:`+headSHA+`','code-review',$3)`,
		project,
		jsonBytes(doc{"sourceExecutionId": pubExec, "host": "github.com", "branch": "fleet/" + sessID, "headSha": headSHA, "number": "1861", "state": "OPEN"}),
		jsonBytes(doc{"sourceExecutionId": pubExec, "taskId": taskID, "repo": repo, "host": "github.com", "branch": "fleet/" + sessID, "headSha": headSHA}))

	person := &Person{Email: "site-agents", Owner: false, Roles: []string{"operator"}, ProjectScope: []string{project}}
	person.Grants = append(person.Grants, struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	}{Kind: "project", ID: project})

	rec := &recordingTx{by: map[string]*recordedStatement{}}
	var reply contract.ProblemGetReply
	err := e.app.store.Read(e.ctx, &Request{app: e.app, person: person, agent: "execution:" + dutyRun}, func(q *Request) error {
		rec.Tx = q.tx
		q.tx = rec
		var err error
		reply, err = problemGetOp(q, &contract.ProblemGetRequest{Id: ptr(probID)})
		if err != nil {
			return err
		}
		pub, err := q.db().TaskDeliveryPublisher(q.ctx(), db.TaskDeliveryPublisherParams{
			ProjectID: project, TaskID: taskID, Repo: repo, Host: "github.com",
			Branch: "fleet/" + sessID, HeadSha: headSHA, Number: "1861",
		})
		if err != nil || pub != pubExec {
			t.Fatalf("TaskDeliveryPublisher = %q (%v), want %q", pub, err, pubExec)
		}
		progress, err := q.db().TaskRecoveryProgress(q.ctx(), ptr(taskID))
		if err != nil {
			t.Fatalf("TaskRecoveryProgress: %v", err)
		}
		for _, want := range []string{"artifact:art-direct", "artifact:art-exec", "review:" + headSHA, "delivery:key"} {
			if !slices.Contains(progress, want) {
				t.Fatalf("TaskRecoveryProgress = %v, missing %q", progress, want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if reply.Recovery == nil || reply.Recovery.State != "current" || len(reply.Recovery.Actions) != 5 {
		t.Fatalf("problem_get recovery = %+v, want current with 5 actions", reply.Recovery)
	}
	for _, name := range []string{
		"TaskRecoveryProblems", "TaskHasPendingWork", "TaskHasActiveLinkedExecutions",
		"TaskWakePendingReply", "TaskOpenAcceptances",
	} {
		var calls int64
		for sqlText, st := range rec.by {
			if strings.Contains(sqlText, "-- name: "+name+" ") {
				calls += st.calls
			}
		}
		if calls != 1 {
			t.Fatalf("%s ran %d times during problem_get, want 1", name, calls)
		}
	}

	// Verify TaskHasPendingWork matches session-linked queued messages (empty qm.task_id) and direct task_id.
	lifecycleSQL(t, e, `INSERT INTO queued_message (id,project_id,session_id,task_id,state,text,sent_by)
		VALUES ('qm-sess',$1,$2,'','queued','follow up',$3)`, project, sessID, testOwnerEmail)
	if err := e.app.store.Read(e.ctx, &Request{app: e.app, person: person, agent: "execution:" + dutyRun}, func(q *Request) error {
		pending, err := unscoped(q, func() (bool, error) { return q.db().TaskHasPendingWork(q.ctx(), ptr(taskID)) })
		if err != nil || !pending {
			t.Fatalf("TaskHasPendingWork(session-linked queued_message) = %v (%v), want true", pending, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
