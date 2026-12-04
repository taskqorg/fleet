package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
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
		{name: "unverified-pr", destination: prURL, offerStatus: "needs_evidence", blockedReason: "Task is waiting for the required verified delivery"},
		{name: "missing-live-check", destination: prURL, delivered: true, requirements: string(jsonBytes(doc{"liveCheck": liveCheck})),
			offerStatus: "needs_evidence", blockedReason: "Task is waiting for the required live check"},
		{name: "closed", closeBeforeRead: true, recoveryState: "closed", blockedReason: "Expected an open task recovery Problem"},
		{name: "closes-after-preview", closeAfterRead: true, blockedReason: "Expected an open task recovery Problem"},
		{name: "stale", stale: true, recoveryState: "stale", blockedReason: "The Problem describes an earlier execution"},
		{name: "project-disabled", project: "recovery-manual"},
		{name: "project-unset", project: "recovery-unset"},
		{name: "explicit-human", requirements: `{"requireHumanAcceptance":true}`},
		{name: "manual-mode", requirements: `{"acceptance":"human"}`},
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
				if len(recovery.Actions) != 4 {
					t.Fatalf("want four recovery actions, got %+v", recovery.Actions)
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
					if direct.Recovery != nil {
						t.Fatal("person received eligibility reserved for duty")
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
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (data->>'humanOnly')::boolean FROM question WHERE id=$1`, question.Id).Scan(&humanOnly); err != nil {
				t.Fatal(err)
			}
			if !humanOnly || task.State == "completed" || len(open.Questions) != 1 || open.Questions[0].Id != question.Id {
				t.Fatalf("want a human-only offer, got humanOnly=%t, task %s, offers %+v", humanOnly, task.State, open.Questions)
			}
		})
	}
}
