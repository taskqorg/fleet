package main

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestAgentRequestTaskAcceptance(t *testing.T) {
	e := openTestCoordinator(t, false)
	headers := e.ownerHeaders()
	for _, project := range []string{"accept-auto", "accept-off", "accept-unset"} {
		integration := doc{"mode": "pr", "autoMerge": true}
		if project != "accept-unset" {
			integration["autoAccept"] = project == "accept-auto"
		}
		e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
			"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"}, "integration": integration,
				"repos": []doc{{"remote": "https://github.com/example/acceptance-fixture.git"}}},
			"contextFiles": []doc{{"path": "rules.md", "text": "Acceptance fixture."}},
		}}, headers, &doc{})
	}
	for _, tc := range []struct {
		name, project, requirements, destination                  string
		wantAccepted, person, pending, invalidArtifact, delivered bool
		wantConflict, existingOffer, rejected                     bool
	}{
		{name: "automatic", requirements: `{"visualImpact":"nonvisual"}`, wantAccepted: true},
		{name: "legacy-impact", requirements: `{}`, wantAccepted: true},
		{name: "project-disabled", project: "accept-off"},
		{name: "project-unset", project: "accept-unset"},
		{name: "visual", requirements: `{"visualImpact":"visual"}`},
		{name: "human-flag", requirements: `{"requireHumanAcceptance":true}`},
		{name: "human-mode", requirements: `{"acceptance":"human"}`},
		{name: "task-opt-out", requirements: `{"autoAccept":false}`},
		{name: "operator-offer", person: true},
		{name: "pending-work", pending: true, wantConflict: true},
		{name: "invalid-artifact", invalidArtifact: true, wantConflict: true},
		{name: "existing-offer", existingOffer: true, wantAccepted: true},
		{name: "rejected-result", existingOffer: true, rejected: true, wantConflict: true},
		{name: "pending-live-check", requirements: `{"liveCheck":true}`, wantConflict: true},
		{name: "pending-pr", destination: "https://github.com/example/acceptance-fixture/pull/1", wantConflict: true},
		{name: "delivered-pr", destination: "https://github.com/example/acceptance-fixture/pull/1", delivered: true, wantAccepted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskID := "request-" + tc.name
			sessionID, runID, artifactID := taskID+"-session", taskID+"-run", taskID+"-result"
			project := firstString(tc.project, "accept-auto")
			state := "succeeded"
			if tc.pending {
				state = "running"
			}
			lifecycleTask(t, e, taskID, sessionID, runID, state)
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2, completion_requirements=$3, result_destination=$4 WHERE id=$1`,
				taskID, project, firstString(tc.requirements, "{}"), tc.destination)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sessionID, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, runID, project)
			lifecycleSQL(t, e, `INSERT INTO artifact (id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state)
				VALUES ($1,$2,$3,$4,'prod',$5,6,'text/plain','result.txt','stored')`,
				artifactID, project, taskID, runID, sha256hex([]byte("result")))
			if tc.delivered {
				pr := deliverySnapPR{SnapDelivered: true, deliveryMergedPR: deliveryMergedPR{
					Repo: "example/acceptance-fixture", Number: 1, URL: tc.destination, Stage: "merged",
					HeadSHA: strings.Repeat("a", 40), MergeSHA: strings.Repeat("b", 40),
				}}
				lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key)
					VALUES ($1,$2,$3,$4)`, taskID, project, jsonBytes(pr), deliveryCheckKey(taskID, "", pr.deliveryMergedPR))
			}

			ids := []string{artifactID}
			if tc.invalidArtifact {
				ids = []string{"unrelated-artifact"}
			}
			if tc.existingOffer {
				var prior contract.QuestionRow
				e.opInto(t, "task_request_acceptance", doc{"taskId": taskID}, headers, &prior)
				if tc.rejected {
					e.opInto(t, "questions_answer", doc{"questionId": prior.Id, "answer": "rejected"}, headers, &contract.QuestionRow{})
				}
			}
			var reply any
			err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				q.person = &Person{Email: testOwnerEmail, Owner: true}
				if !tc.person {
					q.agent = "execution:fixture-requester"
				}
				var err error
				reply, err = e.app.runOp(q, "task_request_acceptance", jsonBytes(doc{"taskId": taskID, "artifactIds": ids}), nil)
				return err
			})
			var task contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": taskID}, headers, &task)
			var open contract.QuestionsListReply
			e.opInto(t, "questions_list", doc{"taskId": taskID, "kind": "acceptance", "state": "open", "forPeople": true}, headers, &open)
			if tc.wantConflict {
				var conflict *HTTPError
				if !errors.As(err, &conflict) || conflict.Code != 409 || task.State == "completed" || len(open.Questions) != 0 {
					t.Fatalf("want conflict without completion or an open question, got %v, %s and %d questions", err, task.State, len(open.Questions))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			question := reply.(contract.QuestionRow)
			if deref(question.ExecutionId) != runID || !slices.Equal(jsonStrings(question.ArtifactIds), ids) {
				t.Fatalf("wrong result provenance: %+v", question)
			}
			if tc.wantAccepted {
				if question.State != "answered" || deref(question.Answer) != "accepted" || deref(question.AnsweredBy) != "fleet" ||
					deref(question.AskedBy) != "execution:fixture-requester" || task.State != "completed" ||
					deref(task.AcceptedBy) != "fleet" || !slices.Equal(task.AcceptedArtifactIds, ids) || len(open.Questions) != 0 {
					t.Fatalf("want settled acceptance, got question %s/%s, task %s with artifacts %v and %d open questions",
						question.State, deref(question.Answer), task.State, task.AcceptedArtifactIds, len(open.Questions))
				}
			} else if question.State != "open" || task.State == "completed" || len(open.Questions) != 1 || open.Questions[0].Id != question.Id {
				t.Fatalf("want an open offer for people, got question %s, task %s and %d open questions", question.State, task.State, len(open.Questions))
			}
		})
	}
}

const conditionalDiagnosticDestination = "Retained byte-verified report on this task and, if code changes, the reviewed Fleet pull request linked to P-572."

// A diagnostic report can finish bot work without opening a person's result inbox.
func TestNonPRBotDiagnosticAutoAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name, requirements, destination               string
		noBot, projectOptOut, reportless, unconfirmed bool
		want                                          bool
	}{
		{name: "bot diagnostic", requirements: "{}", want: true},
		{name: "human acceptance", requirements: `{"acceptance":"human"}`},
		{name: "explicit human requirement", requirements: `{"visualImpact":"nonvisual","requireHumanAcceptance":true}`},
		{name: "visual result", requirements: `{"visualImpact":"visual"}`},
		{name: "unknown impact", requirements: `{"visualImpact":"unknown"}`},
		{name: "minor UI result", requirements: `{"visualImpact":"minor-ui"}`},
		{name: "task opt-out", requirements: `{"autoAccept":false}`},
		{name: "PR required", requirements: `{"pullRequest":true}`},
		{name: "PR destination", destination: "https://github.com/taskqorg/fleet/pull/1"},
		{name: "PR deliverable", destination: "Reviewed Fleet PR and byte-verified report"},
		{name: "optional PR", destination: "Byte-verified Fleet report and any reviewed PR", want: true},
		{name: "conditional PR", requirements: `{"visualImpact":"nonvisual"}`,
			destination: conditionalDiagnosticDestination, want: true},
		{name: "conditional PR with mandatory PR elsewhere", destination: "The reviewed PR and, if code changes, a second pull request."},
		{name: "live check", requirements: `{"liveCheck":"Read back delivery"}`},
		{name: "project opt-out", projectOptOut: true},
		{name: "human-created and managed", noBot: true},
		{name: "missing worker report", reportless: true},
		{name: "unconfirmed exit", unconfirmed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			destination := firstString(tc.destination, "Internal Fleet diagnostic report")
			task := db.Task{CompletionRequirements: []byte(tc.requirements), ResultDestination: &destination}
			run := db.TaskAcceptanceExecutionRow{Kind: db.ExecutionKindAgentRun,
				State: db.ExecutionStateSucceeded, Observation: db.ObservationConfirmed, Outcome: "succeeded"}
			bot := "diagnostic-bot"
			if tc.noBot {
				bot = ""
			}
			if tc.reportless {
				run.Outcome = ""
			}
			if tc.unconfirmed {
				run.Observation = ""
			}
			if got := canAutoAcceptNonPRBotResult(task, run, bot, !tc.projectOptOut); got != tc.want {
				t.Errorf("auto-accept = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestNonPRBotDiagnosticSettlementPostgres(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, bot = "diagnostics", "diagnostic-bot"
	headers := e.ownerHeaders()
	var created doc
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": "Diagnostics", "contextFiles": []string{"rules.md"},
			"integration": doc{"mode": "pr", "autoAccept": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Diagnostic fixture."}},
	}}, headers, &created)
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ($1,$2,$3,1)`, bot, project, testOwnerEmail)

	for _, tc := range []struct {
		id, requirements                     string
		retained, autoAccept, needsReconcile bool
	}{
		{id: "diagnostic", requirements: `{"visualImpact":"nonvisual"}`, retained: true, autoAccept: true},
		{id: "human", requirements: `{"visualImpact":"nonvisual","requireHumanAcceptance":true}`, retained: true},
		{id: "visual", requirements: `{"visualImpact":"visual"}`, retained: true},
		{id: "no-artifact", requirements: `{"visualImpact":"nonvisual"}`},
		{id: "follow-up", requirements: `{"visualImpact":"nonvisual"}`, needsReconcile: true},
	} {
		t.Run(tc.id, func(t *testing.T) {
			sessionID, runID, artifactID := tc.id+"-session", tc.id+"-run", tc.id+"-report"
			lifecycleTask(t, e, tc.id, sessionID, runID, "succeeded")
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,completion_requirements=$3,result_destination=$4 WHERE id=$1`,
				tc.id, project, tc.requirements, conditionalDiagnosticDestination)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sessionID, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, runID, project)
			lifecycleSQL(t, e, `INSERT INTO bot_task (bot_id,task_id,project_id,link_kind) VALUES ($1,$2,$3,'created')`, bot, tc.id, project)
			if tc.retained {
				lifecycleSQL(t, e, `INSERT INTO artifact (id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state)
					VALUES ($1,$2,$3,$4,'prod',$5,6,'text/plain','diagnosis.txt','stored')`,
					artifactID, project, tc.id, runID, sha256hex([]byte("result")))
			}
			if tc.needsReconcile {
				followUp := runID + "-follow-up"
				lifecycleSQL(t, e, `UPDATE execution SET data='{}' WHERE id=$1`, runID)
				lifecycleSQL(t, e, `INSERT INTO artifact (id,code,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state,required)
					VALUES ($1,'R-FLT-990551',$2,$3,$4,'prod',$5,6,'text/plain','diagnosis.txt','stored',true)`,
					artifactID, project, tc.id, runID, sha256hex([]byte("result")))
				lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,project_id,task_id,session_id,directed_by,ended_at,data)
					VALUES ($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,now(),
					'{"report":{"outcome":"succeeded","summary":"Verified retained diagnosis R-FLT-990551."}}')`,
					followUp, project, tc.id, sessionID, testOwnerEmail)
			}
			lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason='awaiting result' WHERE id=$1`, tc.id)
			settleStartupTasks(e.ctx, e.app)

			var task contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": tc.id}, headers, &task)
			var questions contract.QuestionsListReply
			e.opInto(t, "questions_list", doc{"taskId": tc.id, "kind": "acceptance"}, headers, &questions)
			if tc.autoAccept {
				if task.State != "completed" || !slices.Equal(task.AcceptedArtifactIds, []string{artifactID}) || len(questions.Questions) != 0 {
					t.Fatalf("diagnostic settled as %s with accepted artifacts %v and %d acceptance questions", task.State, task.AcceptedArtifactIds, len(questions.Questions))
				}
			} else if tc.needsReconcile {
				if task.State != "waiting" || len(questions.Questions) != 0 {
					t.Fatalf("want reconciliation wait, got task %s and acceptance questions %+v", task.State, questions.Questions)
				}
				if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
					problem, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(tc.id, "result"))
					if err == nil && !strings.Contains(problem.Text, "Reconcile the earlier required file on this task") {
						t.Fatalf("unexpected recovery Problem: %s", problem.Text)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				status, body := e.callJSON(t, "POST", "/api/ops/task_request_acceptance", doc{"taskId": tc.id}, headers)
				if status != 409 || !strings.Contains(string(jsonBytes(body)), "Reconcile the earlier required file on this task") {
					t.Fatalf("want reconciliation conflict, got %d: %s", status, body)
				}
				legacyQuestion := tc.id + "-legacy"
				lifecycleSQL(t, e, `INSERT INTO question (id,kind,project_id,task_id,execution_id,text,options,asked_by,data)
					VALUES ($1,'acceptance',$2,$3,$4,'Review the result','["accepted","rejected"]','fleet','{"artifactIds":[]}')`,
					legacyQuestion, project, tc.id, runID+"-follow-up")
				settleStartupTasks(e.ctx, e.app)
				e.opInto(t, "questions_list", doc{"taskId": tc.id, "kind": "acceptance", "state": "open"}, headers, &questions)
				if len(questions.Questions) != 1 || questions.Questions[0].Id != legacyQuestion {
					t.Fatalf("legacy card should remain open: %+v", questions.Questions)
				}
				status, body = e.callJSON(t, "POST", "/api/ops/questions_answer", doc{"questionId": legacyQuestion, "answer": "accepted"}, headers)
				if status != 409 || !strings.Contains(string(jsonBytes(body)), "Reconcile the earlier required file on this task") {
					t.Fatalf("want legacy acceptance conflict, got %d: %s", status, body)
				}
				// Once the ordinary result includes its own required original, it can settle.
				currentArtifact := artifactID + "-reconciled"
				lifecycleSQL(t, e, `INSERT INTO artifact (id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state,required)
					VALUES ($1,$2,$3,$4,'prod',$5,10,'text/plain','diagnosis.txt','stored',true)`,
					currentArtifact, project, tc.id, runID+"-follow-up", sha256hex([]byte("reconciled")))
				settleStartupTasks(e.ctx, e.app)
				e.opInto(t, "task_get", doc{"taskId": tc.id}, headers, &task)
				if task.State != "completed" || !slices.Equal(task.AcceptedArtifactIds, []string{currentArtifact}) {
					t.Fatalf("reconciled task settled as %s with artifacts %v", task.State, task.AcceptedArtifactIds)
				}
			} else if task.State != "waiting" || len(questions.Questions) != 1 {
				t.Fatalf("manual result settled as %s with %d acceptance questions", task.State, len(questions.Questions))
			}
		})
	}
}
