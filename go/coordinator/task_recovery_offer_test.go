package main

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
)

func TestProblemRecoverOfferAcceptance(t *testing.T) {
	e := openTestCoordinator(t, false)
	const (
		bot     = "fixture-offer-duty"
		dutyRun = "fixture-offer-duty-run"
		repo    = "example/recovery-fixture"
		prURL   = "https://github.com/" + repo + "/pull/1"
		reason  = "Recovered a retained result."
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
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,bot_id,directed_by)
		VALUES ($1,'agent_run','running','confirmed',$2,$3)`, dutyRun, bot, testOwnerEmail)

	for _, tc := range []struct {
		name, project, requirements, destination string
		accepted, delivered, earlier, refused    bool
	}{
		{name: "diagnostic", requirements: `{"requireHumanAcceptance":false}`, accepted: true},
		{name: "merged", destination: prURL, delivered: true, accepted: true},
		{name: "unverified-pr", destination: prURL, refused: true},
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
			if tc.earlier {
				latest = newID()
				lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,task_id,session_id,project_id,started_at,ended_at)
					VALUES ($1,'agent_run','failed','confirmed',$2,$3,$4,now(),now())`, latest, taskID, sid, project)
			}
			artifactID := newID()
			lifecycleSQL(t, e, `INSERT INTO artifact (id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state)
				VALUES ($1,$2,$3,$4,'prod',$5,6,'text/plain','result.txt','stored')`,
				artifactID, project, taskID, run, sha256hex([]byte("result")))
			if tc.delivered {
				pr := deliverySnapPR{SnapDelivered: true, deliveryMergedPR: deliveryMergedPR{
					Repo: repo, Number: 1, URL: prURL, Stage: "merged", HeadSHA: strings.Repeat("a", 40), MergeSHA: strings.Repeat("b", 40),
				}}
				lifecycleSQL(t, e, `INSERT INTO task_delivery_result (task_id,project_id,proof,verification_key) VALUES ($1,$2,$3,$4)`,
					taskID, project, jsonBytes(pr), deliveryCheckKey(taskID, "", pr.deliveryMergedPR))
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
			var reply any
			err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				q.person = &Person{Email: testOwnerEmail, Owner: true}
				q.agent = "execution:" + dutyRun
				var err error
				reply, err = e.app.runOp(q, "problem_recover", jsonBytes(doc{"id": problem, "action": "offer", "reason": reason}), nil)
				return err
			})

			var task contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": taskID}, headers, &task)
			var open contract.QuestionsListReply
			e.opInto(t, "questions_list", doc{"taskId": taskID, "state": "open", "forPeople": true}, headers, &open)
			if tc.refused {
				var conflict *HTTPError
				if !errors.As(err, &conflict) || conflict.Code != 409 || task.State == "completed" || len(open.Questions) != 0 {
					t.Fatalf("want recovery refused without verified delivery, got %v, task %s and %d open offers", err, task.State, len(open.Questions))
				}
				assertTaskRecoveryProblem(t, e, taskID, "result", reason)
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
