package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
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
		{name: "human-flag", requirements: `{"acceptance":"human"}`},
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
				var prior contract.TaskDetail
				e.opInto(t, "task_request_acceptance", doc{"taskId": taskID}, headers, &prior)
				if tc.rejected {
					e.opInto(t, "task_reopen", doc{"taskId": taskID, "resultId": prior.DeliveredResult.ResultId}, headers, &contract.TaskDetail{})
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
			result := reply.(contract.TaskDetail)
			if len(open.Questions) != 0 {
				t.Fatalf("acceptance exposed %d question rows", len(open.Questions))
			}
			if tc.wantAccepted {
				if task.State != "completed" || deref(task.AcceptedBy) != "fleet" || !slices.Equal(task.AcceptedArtifactIds, ids) ||
					result.AcceptanceEvidence == nil || result.AcceptanceEvidence.AutomaticBy == nil {
					t.Fatalf("want settled acceptance, got task %s with artifacts %v and evidence %+v",
						task.State, task.AcceptedArtifactIds, result.AcceptanceEvidence)
				}
			} else if offer := result.DeliveredResult; offer == nil || deref(offer.ExecutionId) != runID || !slices.Equal(offer.ArtifactIds, ids) {
				t.Fatalf("want a retained result for people, got %+v", offer)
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
		{name: "explicit human requirement", requirements: `{"visualImpact":"nonvisual","acceptance":"human"}`},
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
		{name: "mandatory PR with conditional diagnosis PR elsewhere",
			destination: "The reviewed migration PR and a separate PR if a defect is reproduced."},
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
		id, requirements, destination        string
		retained, autoAccept, needsReconcile bool
		required, noArtifact                 bool
	}{
		{id: "diagnostic", requirements: `{"visualImpact":"nonvisual"}`, retained: true, autoAccept: true},
		{id: "report-only-T-FLT-854", requirements: `{"visualImpact":"nonvisual"}`,
			destination: "Fleet report with byte-verified original and reviewed PR if a defect is reproduced",
			retained:    true, required: true, autoAccept: true},
		{id: "human", requirements: `{"visualImpact":"nonvisual","acceptance":"human"}`, retained: true},
		{id: "visual", requirements: `{"visualImpact":"visual"}`, retained: true},
		{id: "no-artifact", requirements: `{"visualImpact":"nonvisual"}`, autoAccept: true, noArtifact: true},
		{id: "follow-up", requirements: `{"visualImpact":"nonvisual"}`, needsReconcile: true},
	} {
		t.Run(tc.id, func(t *testing.T) {
			sessionID, runID, artifactID := tc.id+"-session", tc.id+"-run", tc.id+"-report"
			lifecycleTask(t, e, tc.id, sessionID, runID, "succeeded")
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,completion_requirements=$3,result_destination=$4 WHERE id=$1`,
				tc.id, project, tc.requirements, firstString(tc.destination, conditionalDiagnosticDestination))
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sessionID, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, runID, project)
			lifecycleSQL(t, e, `INSERT INTO bot_task (bot_id,task_id,project_id,link_kind) VALUES ($1,$2,$3,'created')`, bot, tc.id, project)
			if tc.retained {
				lifecycleSQL(t, e, `INSERT INTO artifact (id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state,required)
					VALUES ($1,$2,$3,$4,'prod',$5,6,'text/plain','diagnosis.txt','stored',$6)`,
					artifactID, project, tc.id, runID, sha256hex([]byte("result")), tc.required)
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
				var accepted []string
				if !tc.noArtifact {
					accepted = []string{artifactID}
				}
				if task.State != "completed" || task.WaitReason != nil || !slices.Equal(task.AcceptedArtifactIds, accepted) ||
					task.AcceptanceEvidence == nil || task.AcceptanceEvidence.AutomaticBy == nil || len(questions.Questions) != 0 {
					t.Fatalf("diagnostic settled as %s with wait reason %q, accepted artifacts %v and %d acceptance questions",
						task.State, deref(task.WaitReason), task.AcceptedArtifactIds, len(questions.Questions))
				}
			} else if tc.needsReconcile {
				if task.State != "waiting" || len(questions.Questions) != 0 {
					t.Fatalf("want reconciliation wait, got task %s and acceptance questions %+v", task.State, questions.Questions)
				}
				var problemID string
				if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
					problem, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(tc.id, "result"))
					if err != nil {
						return err
					}
					problemID = problem.ID
					if !strings.Contains(problem.Text, "Reconcile the earlier required file on this task") ||
						!strings.Contains(problem.Text, "Eligible controls: complete_with_gap, fail.") {
						t.Fatalf("unexpected recovery Problem: %s", problem.Text)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				var detail contract.ProblemGetReply
				e.opInto(t, "problem_get", doc{"id": problemID}, headers, &detail)
				if detail.Recovery == nil || detail.Recovery.State != "current" {
					t.Fatalf("expected current recovery eligibility, got %+v", detail.Recovery)
				}
				byAction := map[string]contract.ProblemRecoveryAction{}
				for _, a := range detail.Recovery.Actions {
					byAction[a.Action] = a
				}
				if byAction["offer"].Status != "needs_evidence" || !strings.Contains(deref(byAction["offer"].Reason), retainedResultReconciliation) {
					t.Fatalf("offer action = %+v, want needs_evidence with reconciliation reason", byAction["offer"])
				}
				if byAction["retry"].Status != "needs_evidence" || !strings.Contains(deref(byAction["retry"].Reason), retainedResultReconciliation) {
					t.Fatalf("retry action = %+v, want needs_evidence with reconciliation reason", byAction["retry"])
				}
				if byAction["fail"].Status != "eligible" {
					t.Fatalf("fail action = %+v, want eligible floor control", byAction["fail"])
				}
				if len(recoveryActionsEligible(detail.Recovery.Actions)) == 0 {
					t.Fatalf("expected at least one eligible control, got %+v", detail.Recovery.Actions)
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
			} else if task.State != "waiting" || task.DeliveredResult == nil || len(questions.Questions) != 0 {
				t.Fatalf("manual result settled as %s with Delivered %v and %d acceptance questions", task.State, task.DeliveredResult, len(questions.Questions))
			}
		})
	}
}

func TestFormatRecoveryDeliveryEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		pr   deliveryMergedPR
		want string
	}{
		{
			name: "gitlab-deployed",
			pr: deliveryMergedPR{
				Repo: "cs/app", Number: 177, URL: "https://gitlab.example.com/cs/app/-/merge_requests/177",
				MergedAt: "2026-12-10T12:08:00Z", DeliveredAt: "2026-12-10T12:14:00Z", Stage: "installed",
				GitLab: &gitLabInstallation{At: "2026-12-10T12:14:00Z"},
			},
			want: "MR !177 (cs/app), merged 2026-12-10T12:08:00Z, deployed 2026-12-10T12:14:00Z",
		},
		{
			name: "merge-only-never-claims-deployed",
			pr: deliveryMergedPR{
				Repo: "example/repo", Number: 42, URL: "https://github.com/example/repo/pull/42",
				MergedAt: "2026-12-10T12:08:00Z", DeliveredAt: "2026-12-10T12:08:00Z", Stage: "merged",
			},
			want: "PR #42 (example/repo), merged 2026-12-10T12:08:00Z",
		},
		{
			name: "closed-gitlab-mr-keeps-mr-prefix",
			pr: deliveryMergedPR{
				Repo: "cs/app", Number: 180, URL: "https://gitlab.example.com/cs/app/-/merge_requests/180",
				ClosedAt: "2026-12-10T12:30:00Z", Stage: "closed",
			},
			want: "MR !180 (cs/app)",
		},
		{
			name: "fleet-installed-release",
			pr: deliveryMergedPR{
				Repo: "taskqorg/fleet", Number: 1867, URL: "https://github.com/taskqorg/fleet/pull/1867",
				MergedAt: "2026-12-10T13:16:00Z", DeliveredAt: "2026-12-10T13:20:00Z",
				Stage: "installed", Release: "v1.261210.19",
			},
			want: "PR #1867 (taskqorg/fleet), merged 2026-12-10T13:16:00Z, installed v1.261210.19 (published 2026-12-10T13:20:00Z)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatRecoveryDeliveryEvidence(tc.pr); got != tc.want {
				t.Fatalf("formatRecoveryDeliveryEvidence = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRecoveryEligibleControlsNo409AndTelemetryPostgres(t *testing.T) {
	e := openTestCoordinator(t, false)
	const (
		project          = "recovery-controls"
		autoProject      = "recovery-controls-auto"
		dutyBot          = "recovery-controls-duty"
		dutyRun          = "recovery-controls-duty-run"
		sourceTask       = "recovery-controls-source"
		sourcePRURL      = "https://github.com/taskqorg/fleet/pull/178"
		installedVersion = "1.261201.4"
		liveCheckReq     = "Verify live behavior after deploy"
	)
	headers := e.ownerHeaders()
	for _, p := range []struct {
		id         string
		autoAccept bool
	}{{project, false}, {autoProject, true}} {
		e.opInto(t, "project_create", doc{"id": p.id, "requestId": p.id, "content": doc{
			"settings": doc{"id": p.id, "name": p.id, "contextFiles": []string{"rules.md"},
				"integration": doc{"mode": "pr", "autoAccept": p.autoAccept},
				"repos": []doc{
					{"remote": "https://gitlab.example.com/cs/app.git"},
					{"remote": "https://github.com/taskqorg/fleet.git"},
				}},
			"contextFiles": []doc{{"path": "rules.md", "text": "Recovery controls fixture."}},
		}}, headers, &doc{})
	}
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ($1,$2,$3,1)`, dutyBot, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
		VALUES ($1,1,'Duty','Recovery','pm','','','','UTC',true,'{"problems":{"system":true}}')`, dutyBot)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,bot_id,directed_by)
		VALUES ($1,'agent_run','running','confirmed',$2,$3)`, dutyRun, dutyBot, testOwnerEmail)
	// Completed sibling task with verified installed Fleet release PR for the supersede case.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "healthy"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	oldDir, oldVersion := releaseDir, version
	t.Cleanup(func() { releaseDir, version = oldDir, oldVersion })
	releaseDir, version = func() string { return dir }, installedVersion
	lifecycleSQL(t, e, `INSERT INTO host (id,host_id,holder) VALUES ('host:rc-supersede','rc-supersede',$1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ('rc-supersede',now(),jsonb_build_object('version',$1::text))`, installedVersion)
	lifecycleSQL(t, e, `INSERT INTO task (id,project_id,title,state,completion_requirements) VALUES ($1,$2,'Sibling Fix','completed','{}')`, sourceTask, project)
	now := time.Now().UTC()
	mergeSHA := strings.Repeat("b", 40)
	sourcePR := deliveryMergedPR{
		Repo: githubPublicRepo, Number: 178, URL: sourcePRURL,
		HeadSHA: strings.Repeat("a", 40), MergeSHA: mergeSHA, ReleaseTarget: mergeSHA,
		Release: "v" + installedVersion, ReleaseCovered: true,
		MergedAt: now.Add(-2 * time.Minute).Format(time.RFC3339), DeliveredAt: now.Add(-time.Minute).Format(time.RFC3339),
		Stage: "installed", Delivered: true,
		InstalledOn: []taskDeliveryHostProof{{Target: "coordinator", Version: installedVersion}},
	}
	lifecycleSQL(t, e, `INSERT INTO task_delivery_result (task_id,project_id,proof,verification_key) VALUES ($1,$2,$3,$4)`,
		sourceTask, project, jsonBytes(deliverySnapPR{deliveryMergedPR: sourcePR, SnapDelivered: true}), taskDeliveryCheckKey(db.Task{ID: sourceTask}, "", sourcePR))

	setupScenario := func(t *testing.T, id, kind string) string {
		t.Helper()
		sessionID, runID := id+"-session", id+"-run"
		lifecycleTask(t, e, id, sessionID, runID, "succeeded")
		lifecycleSQL(t, e, `UPDATE task SET project_id=$2,completion_requirements='{"visualImpact":"nonvisual"}' WHERE id=$1`, id, project)
		lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sessionID, project)
		lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, runID, project)
		switch kind {
		case "reconciliation", "reconciliation-with-delivery":
			followUp := runID + "-follow-up"
			lifecycleSQL(t, e, `UPDATE execution SET data='{}' WHERE id=$1`, runID)
			lifecycleSQL(t, e, `INSERT INTO artifact (id,code,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state,required)
				VALUES ($1,$2,$3,$4,$5,'prod',$6,6,'text/plain','diagnosis.txt','stored',true)`,
				id+"-art", "R-RC-"+id, project, id, runID, sha256hex([]byte("result")))
			lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,project_id,task_id,session_id,directed_by,ended_at,data)
				VALUES ($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,now(),'{"report":{"outcome":"succeeded","summary":"Follow-up without original"}}')`,
				followUp, project, id, sessionID, testOwnerEmail)
			if kind == "reconciliation-with-delivery" {
				pr := deliveryMergedPR{
					Repo: "cs/app", Number: 177, URL: "https://gitlab.example.com/cs/app/-/merge_requests/177",
					MergedAt: "2026-12-10T12:08:00Z", DeliveredAt: "2026-12-10T12:14:00Z",
					Stage: "installed", Delivered: true,
					HeadSHA: strings.Repeat("b", 40), MergeSHA: strings.Repeat("a", 40),
					GitLab: &gitLabInstallation{
						Policy: "deploy", Branch: "main", SHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
						Pipeline: 42, At: "2026-12-10T12:14:00Z",
					},
				}
				lifecycleSQL(t, e, `INSERT INTO task_delivery_result (task_id,project_id,proof,verification_key) VALUES ($1,$2,$3,$4)`,
					id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: true}), deliveryCheckKey(id, "", pr))
			}
			lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason='awaiting result' WHERE id=$1`, id)
			if err := e.appStore.Write(e.ctx, nil, []string{"task:" + id}, func(q *Request) error {
				row, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				return taskRecoveryProblem(q, row, followUp, sessionID, retainedResultReconciliation, "result")
			}); err != nil {
				t.Fatal(err)
			}
			return taskRecoveryCause(id, "result")
		case "awaiting-recovery":
			lifecycleSQL(t, e, `UPDATE execution SET data='{}' WHERE id=$1`, runID)
			lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason='awaiting recovery' WHERE id=$1`, id)
			if err := e.appStore.Write(e.ctx, nil, []string{"task:" + id}, func(q *Request) error {
				row, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				return taskRecoveryProblem(q, row, runID, sessionID, "The worker ended without a result.", "missing_result")
			}); err != nil {
				t.Fatal(err)
			}
			return taskRecoveryCause(id, "missing_result")
		case "awaiting-result-offer":
			lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded","summary":"Done"}}' WHERE id=$1`, runID)
			lifecycleSQL(t, e, `INSERT INTO artifact (id,code,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state,required)
				VALUES ($1,$2,$3,$4,$5,'prod',$6,6,'text/plain','out.txt','stored',true)`,
				id+"-art", "R-OF-"+id, project, id, runID, sha256hex([]byte("out")))
			lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason='awaiting result' WHERE id=$1`, id)
			if err := e.appStore.Write(e.ctx, nil, []string{"task:" + id}, func(q *Request) error {
				row, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				return taskRecoveryProblem(q, row, runID, sessionID, "Result awaits manual offer.", "result")
			}); err != nil {
				t.Fatal(err)
			}
			return taskRecoveryCause(id, "result")
		case "complete-with-gap":
			pr := deliveryMergedPR{
				Repo: "cs/app", Number: 179, URL: "https://gitlab.example.com/cs/app/-/merge_requests/179",
				HeadSHA: strings.Repeat("c", 40), MergeSHA: strings.Repeat("d", 40),
				MergedAt: "2026-12-10T12:08:00Z", DeliveredAt: "2026-12-10T12:14:00Z",
				Stage: "installed", Delivered: true,
				GitLab: &gitLabInstallation{
					Policy: "deploy", Branch: "main", SHA: strings.Repeat("d", 40),
					Pipeline: 44, At: "2026-12-10T12:14:00Z",
				},
			}
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting recovery',completion_requirements=jsonb_build_object('visualImpact','nonvisual','liveCheck',$3::text),result_destination=$4 WHERE id=$1`,
				id, autoProject, liveCheckReq, pr.URL)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sessionID, autoProject)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,data='{"report":{"outcome":"succeeded","summary":"Deployed MR !179"}}' WHERE id=$1`, runID, autoProject)
			lifecycleSQL(t, e, `INSERT INTO task_delivery_result (task_id,project_id,proof,verification_key) VALUES ($1,$2,$3,$4)`,
				id, autoProject, jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: true}), deliveryCheckKey(id, liveCheckReq, pr))
			if err := e.appStore.Write(e.ctx, nil, []string{"task:" + id}, func(q *Request) error {
				row, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				return taskRecoveryProblem(q, row, runID, sessionID, "Live check could not be admitted.", "delivery")
			}); err != nil {
				t.Fatal(err)
			}
			return taskRecoveryCause(id, "delivery")
		case "supersede":
			lifecycleSQL(t, e, `UPDATE execution SET state='failed',data='{}' WHERE id=$1`, runID)
			lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason='awaiting recovery' WHERE id=$1`, id)
			if err := e.appStore.Write(e.ctx, nil, []string{"task:" + id}, func(q *Request) error {
				row, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				return taskRecoveryProblem(q, row, runID, sessionID, "Duplicate task awaiting supersession.", "delivery")
			}); err != nil {
				t.Fatal(err)
			}
			return taskRecoveryCause(id, "delivery")
		default:
			t.Fatalf("unknown scenario %q", kind)
			return ""
		}
	}

	// Table test: read problem_get and apply problem_recover on the exact same untouched Problem snapshot.
	for _, tc := range []struct {
		name         string
		wantEligible []string
		wantText     []string
		dutyCaller   bool
		sourceTaskID string
		prURL        string
	}{
		{
			name:         "reconciliation",
			wantEligible: []string{"complete_with_gap", "fail"},
			wantText:     []string{"Eligible controls: complete_with_gap, fail."},
		},
		{
			name:         "reconciliation-with-delivery",
			wantEligible: []string{"complete_with_gap"},
			wantText:     []string{"Delivery: MR !177 (cs/app), merged 2026-12-10T12:08:00Z, deployed 2026-12-10T12:14:00Z.", "Eligible controls: complete_with_gap."},
		},
		{
			name:         "awaiting-recovery",
			wantEligible: []string{"retry", "offer", "fail"},
			wantText:     []string{"Eligible controls: retry, offer, fail."},
		},
		{
			name:         "awaiting-result-offer",
			wantEligible: []string{"offer", "complete_with_gap"},
			wantText:     []string{"Eligible controls: offer, complete_with_gap."},
		},
		{
			name:         "complete-with-gap",
			wantEligible: []string{"retry", "complete_with_gap"},
			wantText:     []string{"Delivery: MR !179 (cs/app), merged 2026-12-10T12:08:00Z, deployed 2026-12-10T12:14:00Z.", "Eligible controls: complete_with_gap."},
		},
		{
			name:         "supersede",
			wantEligible: []string{"fail", "supersede"},
			wantText:     []string{"Eligible controls: fail."},
			dutyCaller:   true,
			sourceTaskID: sourceTask,
			prURL:        sourcePRURL,
		},
	} {
		t.Run("eligible-no-409/"+tc.name, func(t *testing.T) {
			for _, targetAction := range tc.wantEligible {
				t.Run("same-snapshot-"+targetAction, func(t *testing.T) {
					taskID := "snap-" + tc.name + "-" + targetAction
					cause := setupScenario(t, taskID, tc.name)
					var problemID, problemText string
					if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
						p, err := q.db().ProblemOpenGet(q.ctx(), cause)
						if err == nil {
							problemID, problemText = p.ID, p.Text
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
					for _, want := range tc.wantText {
						if !strings.Contains(problemText, want) {
							t.Fatalf("problem text missing %q: %s", want, problemText)
						}
					}

					// Read eligibility on THIS exact Problem immediately before applying problem_recover.
					getReq := doc{"id": problemID}
					if tc.sourceTaskID != "" {
						getReq["sourceTaskId"] = tc.sourceTaskID
						getReq["prUrl"] = tc.prURL
					}
					var detail contract.ProblemGetReply
					if tc.dutyCaller {
						if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
							q.person = &Person{Email: testOwnerEmail, Owner: true}
							q.agent = "execution:" + dutyRun
							res, err := e.app.runOp(q, "problem_get", jsonBytes(getReq), nil)
							if err == nil {
								detail = res.(contract.ProblemGetReply)
							}
							return err
						}); err != nil {
							t.Fatal(err)
						}
					} else {
						e.opInto(t, "problem_get", getReq, headers, &detail)
					}
					if detail.Recovery == nil || detail.Recovery.State != "current" {
						t.Fatalf("recovery = %+v, want current", detail.Recovery)
					}
					eligible := recoveryActionsEligible(detail.Recovery.Actions)
					if len(eligible) == 0 {
						t.Fatalf("expected at least one eligible control, got %+v", detail.Recovery.Actions)
					}
					if !slices.Equal(eligible, tc.wantEligible) {
						t.Fatalf("eligible = %v, want %v (all=%+v)", eligible, tc.wantEligible, detail.Recovery.Actions)
					}

					recoverReq := doc{
						"id":     problemID,
						"action": targetAction,
						"reason": "Verified eligible control in same snapshot",
					}
					if targetAction == "supersede" {
						recoverReq["sourceTaskId"] = tc.sourceTaskID
						recoverReq["prUrl"] = tc.prURL
					}
					if tc.dutyCaller {
						if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
							q.person = &Person{Email: testOwnerEmail, Owner: true}
							q.agent = "execution:" + dutyRun
							_, err := e.app.runOp(q, "problem_recover", jsonBytes(recoverReq), nil)
							return err
						}); err != nil {
							t.Fatalf("problem_recover(%s) failed in same snapshot (must not 409): %v", targetAction, err)
						}
					} else {
						status, body := e.callJSON(t, "POST", "/api/ops/problem_recover", recoverReq, headers)
						if status == 409 || status != 200 {
							t.Fatalf("problem_recover(%s) = %d (%s), want 200 (never 409 for eligible action)", targetAction, status, body)
						}
					}
				})
			}
		})
	}

	// Owner rule of 2026-12-13: what problem_get lists as eligible to the Problem's owner bot, that bot applies.
	// Each action takes a fresh Problem of the scenario.
	for _, name := range []string{"reconciliation", "reconciliation-with-delivery", "awaiting-recovery",
		"awaiting-result-offer", "complete-with-gap", "supersede"} {
		t.Run("owner-bot/"+name, func(t *testing.T) {
			var supersede doc
			if name == "supersede" {
				supersede = doc{"sourceTaskId": sourceTask, "prUrl": sourcePRURL}
			}
			problemOf := func(taskID string) string {
				t.Helper()
				var id string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM problem WHERE cause=$1 AND state='open'`,
					setupScenario(t, taskID, name)).Scan(&id); err != nil {
					t.Fatal(err)
				}
				return id
			}
			listed := ownerBotEligible(t, e, problemOf("bot-"+name+"-probe"), dutyRun, supersede)
			if len(listed) == 0 {
				t.Fatal("no action is listed as eligible to the owner bot")
			}
			for _, action := range listed {
				if !applyEligibleAsOwnerBot(t, e, problemOf("bot-"+name+"-"+action), dutyRun, action, supersede) {
					t.Errorf("%s is listed for one Problem of the scenario and not for the next", action)
				}
			}
		})
	}

	// Per-action read failure (including a SQL error inside the read tx) must be reported as unknown
	// without aborting the transaction or failing the whole eligibility read.
	t.Run("failing-action-reported-as-unknown", func(t *testing.T) {
		id := "unknown-action"
		sessionID, runID := id+"-session", id+"-run"
		lifecycleTask(t, e, id, sessionID, runID, "failed")
		lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting recovery' WHERE id=$1`, id, project)
		lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sessionID, project)
		lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, runID, project)
		if err := e.appStore.Write(e.ctx, nil, []string{"task:" + id}, func(q *Request) error {
			row, err := taskLoad(q, id)
			if err != nil {
				return err
			}
			return taskRecoveryProblem(q, row, runID, sessionID, "Action failure isolation fixture.", "run_failed")
		}); err != nil {
			t.Fatal(err)
		}
		var evaluated []contract.ProblemRecoveryAction
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(id, "run_failed"))
			if err != nil {
				return err
			}
			task, latest, kind, err := recoveryTarget(q, p, false)
			if err != nil {
				return err
			}
			evaluated, err = evaluateRecoveryActionsWith(q, p, task, latest, kind,
				[]string{"retry", "offer", "complete_with_gap", "fail"}, true, true, "", "", &recoveryReadinessCache{},
				func(action string) error {
					if action == "retry" {
						// Trigger a real PostgreSQL error inside the read transaction to verify SAVEPOINT isolation.
						_, qerr := q.tx.Exec(q.ctx(), "SELECT 1/0")
						return qerr
					}
					return nil
				})
			return err
		}); err != nil {
			t.Fatalf("eligibility read failed on single-action error: %v", err)
		}
		byAction := map[string]contract.ProblemRecoveryAction{}
		for _, a := range evaluated {
			byAction[a.Action] = a
		}
		if byAction["retry"].Status != "unknown" || deref(byAction["retry"].Reason) == "" {
			t.Fatalf("retry action = %+v, want unknown with error reason", byAction["retry"])
		}
		if byAction["fail"].Status != "eligible" {
			t.Fatalf("fail action = %+v, want eligible despite retry SQL error", byAction["fail"])
		}
		if recoveryActionsDeadEnd([]contract.ProblemRecoveryAction{
			{Action: "retry", Status: "unknown"},
			{Action: "fail", Status: "blocked"},
		}) {
			t.Fatal("unknown action must not be classified as a confirmed dead end")
		}
	})

	// Production work-stall writer (recordWorkStall) also includes eligibility summary and emits dead_end.
	t.Run("work-stall-writer-dead-end", func(t *testing.T) {
		var mu sync.Mutex
		var spans []*obs.Span
		obs.SetSink(func(s *obs.Span) {
			mu.Lock()
			spans = append(spans, s)
			mu.Unlock()
		})
		defer obs.SetSink(nil)

		id := "stall-writer-dead-end"
		sessionID, runID := id+"-session", id+"-run"
		lifecycleTask(t, e, id, sessionID, runID, "running")
		lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting recovery' WHERE id=$1`, id, project)
		lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sessionID, project)
		lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, runID, project)
		now := time.Now().UTC()
		cause := taskRecoveryCause(id, "stalled")
		if err := e.appStore.Write(e.ctx, nil, []string{"task:" + id}, func(q *Request) error {
			return recordWorkStall(q, now, now.Add(-time.Hour), project, "Stall fixture", workStallEvidence{
				Kind: "blocked", TaskID: id, ExecutionID: runID,
				Reason: "Work stall with pending run.",
			})
		}); err != nil {
			t.Fatal(err)
		}
		var problemText string
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			p, err := q.db().ProblemOpenGet(q.ctx(), cause)
			if err == nil {
				problemText = p.Text
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(problemText, "Eligible controls: none (Problems duty).") {
			t.Fatalf("work-stall Problem text missing dead-end summary: %s", problemText)
		}
		mu.Lock()
		defer mu.Unlock()
		found := false
		for _, s := range spans {
			if s.Name == "problem.recovery.dead_end" && s.Kind == obs.KindCheck && deref(s.TaskID) == id && s.Attrs["fleet.recovery.source"] == "problem_raise" {
				found = true
			}
		}
		if !found {
			t.Fatal("expected problem.recovery.dead_end span from production recordWorkStall writer")
		}
	})

	// The delivery writer keeps unavailable observations with duty and does not block recovery with a Cancel-only card.
	t.Run("delivery-writer-unavailable-observation-stays-with-duty", func(t *testing.T) {
		id := "delivery-writer-unread"
		sessionID, runID := id+"-session", id+"-run"
		lifecycleTask(t, e, id, sessionID, runID, "failed")
		lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting recovery' WHERE id=$1`, id, project)
		lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sessionID, project)
		lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, runID, project)
		target := deliveryRecoveryTarget{
			ref:    contract.RepoRef{Provider: "gitlab", Host: "gitlab.example.com", Slug: "cs/app"},
			worker: db.DeliveryCIWorkersRow{ExecutionID: runID, SessionID: &sessionID, Head: strings.Repeat("e", 40), Number: "181"},
		}
		if err := e.appStore.Write(e.ctx, nil, []string{"task:" + id}, func(q *Request) error {
			row, err := taskLoad(q, id)
			if err != nil {
				return err
			}
			return deliveryRecoveryProblem(q, row, target, strings.Repeat("e", 40), deliveryUnread, "Forge observation is unavailable.")
		}); err != nil {
			t.Fatal(err)
		}
		cause := taskRecoveryCause(id, deliveryRecoveryCause)
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			p, err := q.db().ProblemOpenGet(q.ctx(), cause)
			if err != nil {
				return err
			}
			if p.QuestionID != nil || jsonPathString(p.Data, "cardFault") != "no_eligible_controls" {
				t.Fatalf("delivery observation should remain a Fleet fault with no card, got %+v", p)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	// Telemetry: dead_end at problem_raise, eligibility_read, problem_recover refusal, and wake_skipped_unchanged.
	t.Run("telemetry-dead-end-and-wake-skipped", func(t *testing.T) {
		var mu sync.Mutex
		var spans []*obs.Span
		obs.SetSink(func(s *obs.Span) {
			mu.Lock()
			spans = append(spans, s)
			mu.Unlock()
		})
		defer obs.SetSink(nil)

		id := "dead-end-telemetry"
		sessionID, runID := id+"-session", id+"-run"
		lifecycleTask(t, e, id, sessionID, runID, "running")
		lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting recovery' WHERE id=$1`, id, project)
		lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sessionID, project)
		lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, runID, project)
		// Because runID is still running (pending work), every recovery action is blocked -> dead_end.
		raise := func() {
			if err := e.appStore.Write(e.ctx, nil, []string{"task:" + id}, func(q *Request) error {
				row, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				return taskRecoveryProblem(q, row, runID, sessionID, "Pending work blocks all controls.", "stalled")
			}); err != nil {
				t.Fatal(err)
			}
		}
		raise()
		// Second identical raise triggers refreshTaskRecoveryProblem unchanged -> wake_skipped_unchanged.
		raise()

		var problemID, problemText string
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(id, "stalled"))
			if err == nil {
				problemID, problemText = p.ID, p.Text
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(problemText, "Eligible controls: none (Problems duty).") {
			t.Fatalf("expected dead-end fallback text, got: %s", problemText)
		}
		var detail contract.ProblemGetReply
		e.opInto(t, "problem_get", doc{"id": problemID}, headers, &detail)
		status, _ := e.callJSON(t, "POST", "/api/ops/problem_recover", doc{
			"id":     problemID,
			"action": "fail",
			"reason": "Attempt fail while pending work blocks all controls",
		}, headers)
		if status != 409 {
			t.Fatalf("expected 409 on dead-end problem_recover, got %d", status)
		}

		mu.Lock()
		defer mu.Unlock()
		deadEndSources := map[string]int{}
		wakeSkipped := 0
		for _, s := range spans {
			if s.Name == "problem.recovery.dead_end" && s.Kind == obs.KindCheck && deref(s.TaskID) == id {
				deadEndSources[s.Attrs["fleet.recovery.source"]]++
			}
			if s.Name == "problem.recovery.wake_skipped_unchanged" && s.Kind == obs.KindCheck && deref(s.TaskID) == id {
				wakeSkipped++
			}
		}
		for _, src := range []string{"problem_raise", "eligibility_read", "problem_recover"} {
			if deadEndSources[src] == 0 {
				t.Fatalf("missing problem.recovery.dead_end span for source=%s (got %+v)", src, deadEndSources)
			}
		}
		if wakeSkipped == 0 {
			t.Fatalf("expected problem.recovery.wake_skipped_unchanged span on unchanged refresh, got 0")
		}
	})

	// The retry read reports the task run budget hard stop that problem_recover would refuse (409 run budget reached).
	t.Run("run-budget", func(t *testing.T) {
		const fill = 14
		retryListed := func(taskID string, runs int) bool {
			cause := setupScenario(t, taskID, "awaiting-recovery")
			var have int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE (task_id=$1 OR review_task_id=$1) AND kind='agent_run'`, taskID).Scan(&have); err != nil {
				t.Fatal(err)
			}
			for i := have; i < runs; i++ {
				lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,project_id,review_task_id,directed_by,started_at,ended_at)
					VALUES ($1,'agent_run','succeeded','confirmed',$2,$3,$4,now()-interval '2 day',now()-interval '1 day')`, fmt.Sprintf("%s-fill-%d", taskID, i), project, taskID, testOwnerEmail)
			}
			var id string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM problem WHERE cause=$1 AND state='open'`, cause).Scan(&id); err != nil {
				t.Fatal(err)
			}
			listed := ownerBotEligible(t, e, id, dutyRun, nil)
			return slices.Contains(listed, "retry")
		}
		if !retryListed("budget-under", fill) {
			t.Fatal("retry under the run budget must stay eligible")
		}
		if retryListed("budget-exhausted", fill+1) {
			t.Fatal("retry at the run budget must not be listed eligible")
		}
	})
}
