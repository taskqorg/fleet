package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Exercise the recovery preview and apply against the same retained delivery.
// A gap changes task disposition without turning into affirmative live evidence.
func TestProblemRecoverInstalledDeliveryGap(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	const check = "Observe the installed route after a real approval"
	const reason = "The installed route had no qualifying approval to observe."
	const bot, dutyRun = "delivery-gap-duty", "delivery-gap-duty-run"
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ($1,$2,$3,1)`, bot, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
		VALUES ($1,1,'Duty','Recovery','pm','','','','UTC',true,'{"problems":{"system":true}}')`, bot)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,bot_id,directed_by)
		VALUES ($1,'agent_run','running','confirmed',$2,$3)`, dutyRun, bot, testOwnerEmail)
	for _, tc := range []struct {
		name, attempt, blocked   string
		publisherOnly, automatic bool
	}{
		{name: "no check admitted", publisherOnly: true},
		{name: "retained receipt and an ordinary later turn", attempt: "accepted", publisherOnly: true, automatic: true},
		{name: "retained receipt through recovery", attempt: "accepted"},
		{name: "unconfirmed without receipt", attempt: "unconfirmed", blocked: "no matching accepted worker report"},
		{name: "regression", attempt: "regression", blocked: "without a recorded evidence gap"},
		{name: "incomplete implementation", attempt: "incomplete", blocked: "incomplete work"},
		{name: "explicit human acceptance", attempt: "human", blocked: "requires human acceptance"},
		{name: "later required original", attempt: "required", blocked: "Newer work needs its own result evidence"},
		{name: "later draft with a different head", attempt: "draft", blocked: "Newer work needs its own result evidence"},
		{name: "no required check", attempt: "no requirement", blocked: "This task has no typed live check; installation already counts as verified. Use offer."},
		{name: "independent result destination", attempt: "independent", publisherOnly: true, blocked: "No successful earlier work result"},
		{name: "rollback", attempt: "rollback", blocked: "delivery proof"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, publisher, tail := newID(), newID(), newID(), newID()
			now := time.Now().UTC().Truncate(time.Second)
			merged := now.Add(-2 * time.Hour)
			pr := installedRecoveryTestPR(session, merged)
			if tc.attempt == "rollback" {
				pr.RollbackConfirmed = true
			}
			key := deliveryCheckKey(task, check, pr)
			req := doc{"liveCheck": check, "visualImpact": "nonvisual"}
			if tc.attempt == "human" {
				req["acceptance"] = "human"
			}
			if tc.attempt == "no requirement" {
				delete(req, "liveCheck")
			}
			dest := pr.URL
			if tc.attempt == "independent" {
				dest = "Retain an independent report on the incident."
			}
			sql := func(query string, args ...any) { lifecycleSQL(t, e, query, args...) }
			sql(`INSERT INTO task (id,title,project_id,state,wait_reason,directed_by,result_destination,completion_requirements)
				VALUES ($1,'Invented installed delivery',$2,'waiting',$3,$4,$5,$6)`,
				task, project, awaitingResult, testOwnerEmail, dest, jsonBytes(req))
			sql(`INSERT INTO session (id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)`, session, task, project, testOwnerEmail)
			addRun := func(id, state string, end *time.Time, data doc) {
				sql(`INSERT INTO execution (id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
					VALUES($1,'agent_run',$2,$3,$4,$5,'confirmed',$6,$7,$8,$9)`,
					id, task, session, project, state, testOwnerEmail, merged.Add(-time.Minute), end, jsonBytes(data))
			}
			work := doc{}
			if !tc.publisherOnly {
				work["report"] = doc{"outcome": "succeeded"}
			}
			addRun(publisher, "succeeded", &merged, work)
			if tc.attempt != "" {
				run := newID()
				addRun(run, "running", nil, doc{})
				sql(`INSERT INTO task_delivery_verification (verification_key,task_id,project_id,execution_id,deadline,attempt)
					VALUES ($1,$2,$3,$4,$5,1)`, key, task, project, run, merged.Add(deliveryCheckWindow))
				report := doc{"outcome": "failed", "liveCheck": key, "liveCheckGap": "missing_fixture", "summary": reason}
				state, observed := "succeeded", "confirmed"
				switch tc.attempt {
				case "accepted":
					if r := reportAsFixtureWorker(t, e, run, report); r.Action != "accepted" {
						t.Fatalf("gap receipt: %+v", r)
					}
					state, observed = "failed", "unconfirmed"
				case "unconfirmed":
					sql(`UPDATE execution SET data=jsonb_build_object('report',$2::jsonb) WHERE id=$1`, run, jsonBytes(report))
					state, observed = "failed", "unconfirmed"
				case "regression":
					sql(`UPDATE execution SET data='{"report":{"outcome":"failed","summary":"Invented regression"}}' WHERE id=$1`, run)
				default:
					sql(`UPDATE execution SET data=jsonb_build_object('report',$2::jsonb) WHERE id=$1`, run, jsonBytes(report))
				}
				sql(`UPDATE execution SET state=$2,observation=$3,ended_at=$4 WHERE id=$1`, run, state, observed, now.Add(-time.Minute))
			}
			tailData := doc{}
			if tc.attempt == "incomplete" {
				tailData["report"] = doc{"outcome": "failed", "summary": "Independent work remains incomplete"}
			}
			addRun(tail, "succeeded", &now, tailData)
			if tc.attempt == "required" || tc.automatic {
				sql(`INSERT INTO artifact (id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state,required)
					VALUES ($1,$2,$3,$4,'prod',$5,6,'text/plain','follow-up.txt','stored',$6)`,
					newID(), project, task, tail, sha256hex([]byte("result")), tc.attempt == "required")
			}
			if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
				if err := audit(q, "forge:"+pr.Repo, "code-review", nil, doc{
					"taskId": task, "repo": pr.Repo, "host": "github.com",
					"branch": pr.Branch, "headSha": pr.HeadSHA, "sourceExecutionId": publisher,
				}, auditExtra{ProjectID: &project}); err != nil {
					return err
				}
				if tc.attempt == "draft" {
					if err := audit(q, "publishing:"+pr.Repo, "publish_draft", nil, doc{
						"sourceExecutionId": tail, "branch": pr.Branch, "headSha": strings.Repeat("d", 40),
					}, auditExtra{ProjectID: &project}); err != nil {
						return err
					}
				}
				row, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				if err := retainTaskDelivery(q, row, pr); err != nil {
					return err
				}
				return taskRecoveryProblem(q, row, tail, session, reason, "delivery")
			}); err != nil {
				t.Fatal(err)
			}
			problem := assertTaskRecoveryProblem(t, e, task, "delivery", reason)
			if tc.attempt == "" {
				status, body := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": task, "action": "fail"}, e.ownerHeaders())
				if status != 409 || !strings.Contains(fmt.Sprint(body["message"]), "installed delivery") {
					t.Fatalf("installed work could be failed before settling its gap: %d %v", status, body)
				}
			}
			if tc.automatic {
				runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
			} else {
				var preview contract.ProblemGetReply
				e.opInto(t, "problem_get", doc{"id": problem}, e.ownerHeaders(), &preview)
				if preview.Recovery == nil {
					t.Fatal("missing recovery eligibility")
				}
				i := slices.IndexFunc(preview.Recovery.Actions, func(a contract.ProblemRecoveryAction) bool {
					return a.Action == "complete_with_gap"
				})
				if i < 0 {
					t.Fatal("missing gap action")
				}
				action := preview.Recovery.Actions[i]
				input := doc{"id": problem, "action": "complete_with_gap", "reason": reason}
				if tc.attempt == "" {
					err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
						q.person = &Person{Email: testOwnerEmail, Owner: true}
						q.agent = "execution:" + dutyRun
						_, err := e.app.runOp(q, "problem_recover", jsonBytes(input), nil)
						return err
					})
					if action.Status != "eligible" || err != nil {
						t.Fatalf("no-admission duty action: preview %+v, apply %v", action, err)
					}
				} else {
					status, body := e.callJSON(t, "POST", "/api/ops/problem_recover", input, e.ownerHeaders())

					if tc.blocked != "" {
						if action.Status == "eligible" || !strings.Contains(deref(action.Reason), tc.blocked) ||
							status != 409 || body["message"] != deref(action.Reason) {
							t.Fatalf("expected refusal %q, preview %+v, apply %d %v", tc.blocked, action, status, body)
						}
						return
					}
					if action.Status != "eligible" || status != 200 {
						t.Fatalf("preview %+v, apply %d %v", action, status, body)
					}
				}
			}

			var state, gapState, requirement, detail, oldState, executionID string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state,p.state,p.data->>'requirement',
				p.data->>'reason',old.state,coalesce(p.data->>'executionId','')
				FROM task t JOIN problem p ON p.cause=$2 JOIN problem old ON old.cause=$3 WHERE t.id=$1`,
				task, deliveryGapCause(task), taskRecoveryCause(task, "delivery")).
				Scan(&state, &gapState, &requirement, &detail, &oldState, &executionID); err != nil {
				t.Fatal(err)
			}
			expectedReason := reason
			if tc.attempt == "" {
				expectedReason = "No live check was admitted. " + reason
			}
			if state != "completed" || gapState != "open" || oldState != "closed" || requirement != check ||
				detail != expectedReason || (executionID == "") != (tc.attempt == "") {
				t.Fatalf("task=%s gap=%s previous=%s requirement=%q reason=%q evidence run=%q",
					state, gapState, oldState, requirement, detail, executionID)
			}
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				row, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				verified, err := taskDeliveryVerified(q, row, check, pr)
				if verified {
					t.Fatal("gap was credited as a passing live check")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestProblemRecoverInstalledDeliveryFailedCheckOffer(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "fleet"
	const bot, dutyRun = "failed-check-offer-duty", "failed-check-offer-duty-run"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos": []doc{{"remote": "https://github.com/taskqorg/fleet.git"}}, "integration": doc{"autoAccept": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented delivery fixture."}},
	}}, e.ownerHeaders(), &doc{})
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ($1,$2,$3,1)`, bot, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
		VALUES ($1,1,'Duty','Recovery','pm','','','','UTC',true,'{"problems":{"system":true}}')`, bot)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,bot_id,directed_by)
		VALUES ($1,'agent_run','running','confirmed',$2,$3)`, dutyRun, bot, testOwnerEmail)
	const failedSummary = "Managed Chromium returned HTTP 500 on System > Triggers.\nAll eight dark/light checks failed."

	for _, tc := range []struct {
		name                  string
		visual                bool
		publisherReport       bool
		longSummary           bool
		typedCheck            string
		registeredCheck       bool
		tailStartedBefore     bool
		tailAbandoned         bool
		tailRequiredOriginal  bool
		tailRuleArtifact      bool
		reviewByOtherRun      bool
		newerRequiredOriginal bool
		newerRepublish        bool
		cancelledMergeObs     bool
		hostlessPublish       bool
		expectOffer           bool
		expectDutyRefused     bool
		verifySecondFailed    bool
	}{
		{name: "prose-only visual", visual: true, expectOffer: true, expectDutyRefused: true, verifySecondFailed: true},
		{name: "prose-only visual with cancelled merge observation", visual: true, cancelledMergeObs: true, expectOffer: true},
		{name: "prose-only non-visual", reviewByOtherRun: true, expectOffer: true, expectDutyRefused: true},
		{name: "prose-only non-visual with publisher report", publisherReport: true, expectOffer: true, expectDutyRefused: true},
		{name: "prose-only non-visual with long summary", publisherReport: true, longSummary: true, expectOffer: true},
		{name: "failed turn started before publisher ended", visual: true, tailStartedBefore: true, expectOffer: false},
		{name: "abandoned verification turn", visual: true, tailAbandoned: true, expectOffer: false},
		{name: "failed turn stored required original", tailRequiredOriginal: true, expectOffer: false},
		{name: "failed turn stored task-rule artifact", tailRuleArtifact: true, expectOffer: false},
		{name: "newer primary run with required original", newerRequiredOriginal: true, expectOffer: false},
		{name: "intervening republish of different head", newerRepublish: true, expectOffer: false},
		{name: "hostless publish_draft receipt", publisherReport: true, hostlessPublish: true, expectOffer: false},
		{name: "typed live check", typedCheck: "Verify the installed route on prod", expectOffer: false},
		{name: "registered live check", visual: true, registeredCheck: true, expectOffer: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, publisher, tail := newID(), newID(), newID(), newID()
			now := time.Now().UTC().Truncate(time.Second)
			merged := now.Add(-2 * time.Hour)
			pr := installedRecoveryTestPR(session, merged)
			req := doc{"visualImpact": "nonvisual"}
			if tc.visual {
				req["visualImpact"] = "visual"
			}
			if tc.typedCheck != "" {
				req["liveCheck"] = tc.typedCheck
			}
			if tc.registeredCheck {
				req["liveCheckRegistration"] = doc{
					"request": doc{"taskId": task},
					"receipt": doc{"executionId": tail},
				}
			}
			if tc.tailRuleArtifact {
				req["artifacts"] = []string{"report.json"}
			}
			sql := func(query string, args ...any) { lifecycleSQL(t, e, query, args...) }
			sql(`INSERT INTO task (id,title,project_id,state,wait_reason,directed_by,expected_outcome,completion_requirements)
				VALUES ($1,'Invented installed prose-check task',$2,'waiting',$3,$4,'Check System > Triggers after deploy.',$5)`,
				task, project, awaitingResult, testOwnerEmail, jsonBytes(req))
			sql(`INSERT INTO session (id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)`, session, task, project, testOwnerEmail)
			if tc.visual {
				sql(`INSERT INTO question (id,kind,project_id,task_id,text,state,answer,answered_by,answered_at,data)
					VALUES ($1,'operator_decision',$2,$3,'Select design option','answered','A',$4,$5,$6)`,
					newID(), project, task, testOwnerEmail, merged.Add(-10*time.Minute),
					jsonBytes(doc{"designOffer": doc{"revision": 1}, "designBuildExecution": publisher}))
			}
			pubData := doc{}
			if tc.publisherReport {
				pubData["report"] = doc{"outcome": "succeeded", "summary": "Published and merged PR. Not checked: mobile layout"}
			}
			sql(`INSERT INTO execution (id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
				VALUES ($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7,$8)`,
				publisher, task, session, project, testOwnerEmail, merged.Add(-5*time.Minute), merged.Add(-time.Minute), jsonBytes(pubData))
			reviewSource := publisher
			if tc.reviewByOtherRun {
				reviewSource = newID()
				sql(`INSERT INTO execution (id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
					VALUES ($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7,'{}')`,
					reviewSource, task, session, project, testOwnerEmail, merged.Add(-45*time.Second), merged.Add(-30*time.Second))
			}
			if tc.newerRequiredOriginal {
				newerRun := newID()
				sql(`INSERT INTO execution (id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
					VALUES ($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7,'{}')`,
					newerRun, task, session, project, testOwnerEmail, merged.Add(10*time.Second), merged.Add(30*time.Second))
				sql(`INSERT INTO artifact (id,project_id,execution_id,task_id,scope,name,media_type,size,content_hash,state,role,required)
					VALUES ($1,$2,$3,$4,'prod','report.json','application/json',2,'sha256:newer','stored','original',true)`,
					newID(), project, newerRun, task)
			}
			var republishRun string
			if tc.newerRepublish {
				republishRun = newID()
				sql(`INSERT INTO execution (id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
					VALUES ($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7,'{}')`,
					republishRun, task, session, project, testOwnerEmail, merged.Add(10*time.Second), merged.Add(30*time.Second))
			}
			var mergeObsRun string
			if tc.cancelledMergeObs {
				mergeObsRun = newID()
				sql(`INSERT INTO execution (id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
					VALUES ($1,'agent_run',$2,$3,$4,'cancelled','confirmed',$5,$6,$7,'{}')`,
					mergeObsRun, task, session, project, testOwnerEmail, merged.Add(10*time.Second), merged.Add(30*time.Second))
			}
			tailStart := merged.Add(time.Minute)
			if tc.tailStartedBefore {
				tailStart = merged.Add(-2 * time.Minute)
			}
			summaryText := failedSummary
			if tc.longSummary {
				summaryText = strings.Repeat("Check failed on line.\n", 240) + "Final failure detail at end of report."
			}
			if tc.tailAbandoned {
				sql(`INSERT INTO execution (id,kind,task_id,session_id,project_id,state,observation,problem,directed_by,started_at,ended_at,data)
					VALUES ($1,'agent_run',$2,$3,$4,'failed','unconfirmed','unknown:abandoned',$5,$6,$7,'{}')`,
					tail, task, session, project, testOwnerEmail, tailStart, now.Add(-time.Minute))
			} else {
				sql(`INSERT INTO execution (id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
					VALUES ($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7,$8)`,
					tail, task, session, project, testOwnerEmail, tailStart, now.Add(-time.Minute),
					jsonBytes(doc{"report": doc{"outcome": "failed", "summary": summaryText}}))
			}
			if tc.tailRequiredOriginal {
				sql(`INSERT INTO artifact (id,project_id,execution_id,task_id,scope,name,media_type,size,content_hash,state,role,required)
					VALUES ($1,$2,$3,$4,'prod','tail-report.json','application/json',2,'sha256:tail','stored','original',true)`,
					newID(), project, tail, task)
			}
			if tc.tailRuleArtifact {
				sql(`INSERT INTO artifact (id,project_id,execution_id,task_id,scope,name,media_type,size,content_hash,state,role,required)
					VALUES ($1,$2,$3,$4,'prod','report.json','application/json',2,'sha256:pub','stored','original',false)`,
					newID(), project, publisher, task)
				sql(`INSERT INTO artifact (id,project_id,execution_id,task_id,scope,name,media_type,size,content_hash,state,role,required)
					VALUES ($1,$2,$3,$4,'prod','report.json','application/json',3,'sha256:tail-new','stored','original',false)`,
					newID(), project, tail, task)
			}
			if tc.cancelledMergeObs {
				sql(`INSERT INTO artifact (id,project_id,execution_id,task_id,scope,name,media_type,size,content_hash,state,role,required)
					VALUES ($1,$2,$3,$4,'prod','verify-diag.png','image/png',4,'sha256:diag','stored','original',false)`,
					newID(), project, tail, task)
			}
			if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
				extra := auditExtra{ProjectID: ptr(project)}
				pubReceipt := doc{
					"sourceExecutionId": publisher, "commandId": "invented", "baseBranch": "main",
					"provider": "github", "host": "github.com", "kind": "pull_request", "state": "OPEN",
					"branch": pr.Branch, "number": pr.Number, "headSha": pr.HeadSHA,
				}
				if tc.hostlessPublish {
					delete(pubReceipt, "host")
				}
				if err := audit(q, "publishing:"+pr.Repo, "publish_draft", nil, pubReceipt, extra); err != nil {
					return err
				}
				if republishRun != "" {
					if err := audit(q, "publishing:"+pr.Repo, "republish_draft", nil, doc{
						"sourceExecutionId": republishRun, "commandId": "invented-republish", "baseBranch": "main",
						"provider": "github", "host": "github.com", "kind": "pull_request", "state": "OPEN",
						"branch": pr.Branch, "number": pr.Number, "headSha": strings.Repeat("d", 40),
					}, extra); err != nil {
						return err
					}
				}
				if mergeObsRun != "" {
					if err := audit(q, "publishing:"+pr.Repo, "status", nil, doc{
						"sourceExecutionId": mergeObsRun, "commandId": "invented-merge-obs", "baseBranch": "main",
						"provider": "github", "host": "github.com", "kind": "pull_request", "state": "MERGED",
						"branch": pr.Branch, "number": pr.Number, "headSha": pr.HeadSHA,
					}, extra); err != nil {
						return err
					}
				}
				if !tc.visual {
					if err := audit(q, "forge:"+pr.Repo, "code-review", nil, doc{
						"taskId": task, "repo": pr.Repo, "host": "github.com",
						"branch": pr.Branch, "headSha": pr.HeadSHA, "sourceExecutionId": reviewSource,
					}, extra); err != nil {
						return err
					}
				}
				row, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				if err := retainTaskDelivery(q, row, pr); err != nil {
					return err
				}
				return taskRecoveryProblem(q, row, tail, session, failedSummary, "delivery")
			}); err != nil {
				t.Fatal(err)
			}

			if tc.typedCheck != "" {
				key := deliveryCheckKey(task, tc.typedCheck, pr)
				sql(`INSERT INTO task_delivery_verification (verification_key,task_id,project_id,execution_id,deadline,attempt)
					VALUES ($1,$2,$3,$4,$5,1)`, key, task, project, tail, merged.Add(deliveryCheckWindow))
			}

			var beforeKey string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT verification_key FROM task_delivery_result WHERE task_id=$1`, task).Scan(&beforeKey); err != nil {
				t.Fatal(err)
			}

			// With no operator, the automatic wake path still refuses to settle or offer.
			runLifecycleWake(t, e, "task:"+task, time.Now().UTC().Add(time.Second))
			var state string
			var openOffers int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state,
				(SELECT count(*) FROM question q WHERE q.task_id=t.id AND q.kind='acceptance' AND q.state='open')
				FROM task t WHERE t.id=$1`, task).Scan(&state, &openOffers); err != nil {
				t.Fatal(err)
			}
			if state != "waiting" || openOffers != 0 {
				t.Fatalf("automatic wake settled without operator: state=%s openOffers=%d", state, openOffers)
			}

			problem := assertTaskRecoveryProblem(t, e, task, "delivery", "")
			var preview contract.ProblemGetReply
			e.opInto(t, "problem_get", doc{"id": problem}, e.ownerHeaders(), &preview)
			if preview.Recovery == nil {
				t.Fatal("missing recovery eligibility")
			}
			offerIdx := slices.IndexFunc(preview.Recovery.Actions, func(a contract.ProblemRecoveryAction) bool {
				return a.Action == "offer"
			})
			if offerIdx < 0 {
				t.Fatal("missing offer action")
			}
			offerAction := preview.Recovery.Actions[offerIdx]

			if !tc.expectOffer {
				if offerAction.Status == "eligible" {
					t.Fatalf("expected offer refused, preview=%+v", offerAction)
				}
				status, body := e.callJSON(t, "POST", "/api/ops/problem_recover",
					doc{"id": problem, "action": "offer", "reason": "Operator offer attempt"}, e.ownerHeaders())
				if status != 409 {
					t.Fatalf("expected 409 for refused offer, got %d %v", status, body)
				}
				if tc.hostlessPublish {
					if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
						q.person = &Person{Email: testOwnerEmail, Owner: true}
						q.agent = "execution:" + dutyRun
						_, err := e.app.runOp(q, "problem_recover", jsonBytes(doc{"id": problem, "action": "offer", "reason": "Duty offer attempt"}), nil)
						return err
					}); err == nil {
						t.Fatal("expected duty bot offer on hostless publish receipt to be refused")
					}
				}
				if tc.registeredCheck {
					gapStatus, gapBody := e.callJSON(t, "POST", "/api/ops/problem_recover",
						doc{"id": problem, "action": "complete_with_gap", "reason": "Check registered gap refusal"}, e.ownerHeaders())
					if gapStatus != 409 || gapBody["message"] != "Expected a delivery live check governed by the ordinary verification policy" {
						t.Fatalf("unexpected complete_with_gap response for registered live check: %d %v", gapStatus, gapBody)
					}
				}
				var afterKey string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT verification_key FROM task_delivery_result WHERE task_id=$1`, task).Scan(&afterKey); err != nil {
					t.Fatal(err)
				}
				if afterKey != beforeKey {
					t.Fatalf("verification_key changed: %q -> %q", beforeKey, afterKey)
				}
				return
			}

			// complete_with_gap must direct the operator to use offer.
			gapStatus, gapBody := e.callJSON(t, "POST", "/api/ops/problem_recover",
				doc{"id": problem, "action": "complete_with_gap", "reason": "Check gap refusal"}, e.ownerHeaders())
			if gapStatus != 409 || gapBody["message"] != "This task has no typed live check; installation already counts as verified. Use offer." {
				t.Fatalf("unexpected complete_with_gap response: %d %v", gapStatus, gapBody)
			}

			// Assigned duty bot and operator-directed non-bot agent runs must not use the operator-only offer.
			if tc.expectDutyRefused {
				for _, callerRun := range []string{dutyRun, publisher} {
					if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
						q.person = &Person{Email: testOwnerEmail, Owner: true}
						q.agent = "execution:" + callerRun
						raw, err := e.app.runOp(q, "problem_get", jsonBytes(doc{"id": problem}), nil)
						if err != nil {
							return err
						}
						var agentPreview contract.ProblemGetReply
						if err := json.Unmarshal(jsonBytes(raw), &agentPreview); err != nil {
							return err
						}
						if agentPreview.Recovery != nil {
							for _, a := range agentPreview.Recovery.Actions {
								if a.Action == "offer" && a.Status == "eligible" {
									return fmt.Errorf("agent run %s saw offer as eligible", callerRun)
								}
							}
						}
						if _, err := e.app.runOp(q, "problem_recover", jsonBytes(doc{"id": problem, "action": "offer", "reason": "Agent offer attempt"}), nil); err == nil {
							return fmt.Errorf("agent run %s offer unexpectedly succeeded", callerRun)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
			}

			if offerAction.Status != "eligible" {
				t.Fatalf("expected offer eligible, preview=%+v reason=%q", offerAction, deref(offerAction.Reason))
			}
			var recoverReply contract.ProblemRecoverReply
			e.opInto(t, "problem_recover",
				doc{"id": problem, "action": "offer", "reason": "Offer installed publisher result"}, e.ownerHeaders(), &recoverReply)
			if recoverReply.QuestionId != nil || recoverReply.Problem.State != "closed" {
				t.Fatalf("expected a retained result without an acceptance question, got %+v", recoverReply)
			}
			readDelivered := func() contract.TaskDeliveredResult {
				t.Helper()
				var detail contract.TaskDetail
				e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &detail)
				if detail.DeliveredResult == nil || deref(detail.DeliveredResult.ExecutionId) != publisher {
					t.Fatalf("expected Delivered for publisher %s, got %+v", publisher, detail.DeliveredResult)
				}
				return *detail.DeliveredResult
			}
			result := readDelivered()
			if !strings.Contains(result.Summary, "not checked: "+summaryText) {
				t.Fatalf("Delivered summary omitted the failed check (length %d)", len(result.Summary))
			}

			if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
				return wakeTask(q, task)
			}); err != nil {
				t.Fatal(err)
			}
			runLifecycleWake(t, e, "task:"+task, time.Now().UTC().Add(2*time.Second))
			if current := readDelivered(); current.ResultId != result.ResultId {
				t.Fatalf("lifecycle wake replaced the original result: %+v", current)
			}

			if tc.verifySecondFailed {
				secondFailed := newID()
				const secondSummary = "Second failed verification turn."
				sql(`INSERT INTO execution (id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
					VALUES ($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7,$8)`,
					secondFailed, task, session, project, testOwnerEmail, now.Add(-30*time.Second), now,
					jsonBytes(doc{"report": doc{"outcome": "failed", "summary": secondSummary}}))
				if code, _ := e.callJSON(t, "POST", "/api/ops/task_accept",
					doc{"taskId": task, "resultId": result.ResultId}, e.ownerHeaders()); code != 409 {
					t.Fatalf("expected 409 accepting stale result after second failed turn, got %d", code)
				}
				if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
					row, err := taskLoad(q, task)
					if err != nil {
						return err
					}
					return taskRecoveryProblem(q, row, secondFailed, session, secondSummary, "delivery")
				}); err != nil {
					t.Fatal(err)
				}
				var secondReply contract.ProblemRecoverReply
				e.opInto(t, "problem_recover",
					doc{"id": problem, "action": "offer", "reason": "Re-offer after second failed turn"}, e.ownerHeaders(), &secondReply)
				next := readDelivered()
				if secondReply.QuestionId != nil || next.ResultId == result.ResultId || !strings.Contains(next.Summary, "not checked: "+secondSummary) {
					t.Fatalf("expected updated Delivered result after the second failed turn, got %+v", next)
				}
				result = next
			}

			// An agent cannot accept the failed-check offer; human acceptance is required.
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				q.person = &Person{Email: testOwnerEmail, Owner: true}
				q.agent = "execution:" + dutyRun
				_, err := e.app.runOp(q, "task_accept", jsonBytes(doc{"taskId": task, "resultId": result.ResultId}), nil)
				return err
			}); err == nil {
				t.Fatal("expected agent acceptance of failed-check offer to be refused")
			} else if denied := (*HTTPError)(nil); !errors.As(err, &denied) || denied.Code != 403 {
				t.Fatalf("expected 403 refusing agent acceptance, got %v", err)
			}

			// Human operator can accept the offer and complete the task.
			if code, body := e.callJSON(t, "POST", "/api/ops/task_accept",
				doc{"taskId": task, "resultId": result.ResultId}, e.ownerHeaders()); code != 200 {
				t.Fatalf("accepting operator offer failed: %d %v", code, body)
			}
			var finalState, afterKey string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state, r.verification_key
				FROM task t JOIN task_delivery_result r ON r.task_id=t.id WHERE t.id=$1`, task).Scan(&finalState, &afterKey); err != nil {
				t.Fatal(err)
			}
			if finalState != "completed" {
				t.Fatalf("expected completed after accepting offer, got %s", finalState)
			}
			if afterKey != beforeKey {
				t.Fatalf("verification_key changed: %q -> %q", beforeKey, afterKey)
			}
		})
	}
}

// Verify historical failed tasks with retained installations distinguish measured regressions
// from structured evidence gaps and no-admission cases across guidance, preview, and locked apply.
func TestHistoricalFailedInstalledDeliveryGap(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	const check = "Verify /system/spend desktop 30-day first content <= 4 s on production"
	const dutyReason = "Confirmed retained installation and remaining live-check gap."
	const bot, dutyRun = "historical-gap-duty", "historical-gap-duty-run"
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ($1,$2,$3,1)`, bot, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
		VALUES ($1,1,'Duty','Recovery','pm','','','','UTC',true,'{"problems":{"system":true}}')`, bot)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,bot_id,directed_by)
		VALUES ($1,'agent_run','running','confirmed',$2,$3)`, dutyRun, bot, testOwnerEmail)

	for _, tc := range []struct {
		name               string
		mode               string
		wantBlocked        string
		wantGapKind        string
		wantDetail         string
		activeWork         bool
		pendingOriginal    bool
		held               bool
		useDutyCaller      bool
		earlierAttestation bool
		earlierKeyedPass   bool
		preUpgradeProblem  bool
	}{
		{
			name:        "measured regression P-2167 case",
			mode:        "regression",
			wantBlocked: "An admitted check has a failure or unknown outcome without a recorded evidence gap",
		},
		{
			name:               "measured regression with earlier affirmative attestation",
			mode:               "regression",
			earlierAttestation: true,
			wantBlocked:        "An admitted check has a failure or unknown outcome without a recorded evidence gap",
		},
		{
			name:             "measured regression with earlier keyed success",
			mode:             "regression",
			earlierKeyedPass: true,
			wantBlocked:      "An admitted check has a failure or unknown outcome without a recorded evidence gap",
		},
		{
			name:              "pre-upgrade open recovery problem refreshed on audit",
			mode:              "regression",
			preUpgradeProblem: true,
			wantBlocked:       "An admitted check has a failure or unknown outcome without a recorded evidence gap",
		},
		{
			name:          "missing_fixture P-2282 case",
			mode:          "missing_fixture",
			wantGapKind:   "missing_fixture",
			wantDetail:    "No qualifying owner-directed start or authorized fixture existed after install.",
			useDutyCaller: true,
		},
		{
			name:        "unavailable_evidence P-2168 case",
			mode:        "unavailable_evidence",
			wantGapKind: "unavailable_evidence",
			wantDetail:  "Subsequent traffic superseded the rejected-call line before observation.",
		},
		{
			name:        "no check admitted",
			mode:        "no_admission",
			wantGapKind: gapHistoricalFailure,
			wantDetail:  "No live check was admitted. " + dutyReason,
		},
		{
			name:            "pending exact publisher original blocks historical gap",
			mode:            "no_admission",
			pendingOriginal: true,
			wantBlocked:     pendingInstalledOriginal,
		},
		{
			name:        "post-merge incomplete implementation report",
			mode:        "post_merge_incomplete",
			wantBlocked: "The worker reported incomplete work at or after merge",
		},
		{
			name:        "active work blocks historical gap",
			mode:        "missing_fixture",
			activeWork:  true,
			wantBlocked: "Task work or an answer continuation is pending",
		},
		{
			name:        "held task blocks historical gap",
			mode:        "missing_fixture",
			held:        true,
			wantBlocked: "The Problem no longer matches an open, unpaused task",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, publisher := newID(), newID(), newID()
			now := time.Now().UTC().Truncate(time.Second)
			merged := now.Add(-2 * time.Hour)
			pr := installedRecoveryTestPR(session, merged)
			key := deliveryCheckKey(task, check, pr)
			req := doc{"liveCheck": check, "visualImpact": "minor-ui"}
			sql := func(query string, args ...any) { lifecycleSQL(t, e, query, args...) }
			sql(`INSERT INTO task (id,title,project_id,state,directed_by,result_destination,completion_requirements)
				VALUES ($1,'Historical installed delivery',$2,'failed',$3,$4,$5)`,
				task, project, testOwnerEmail, pr.URL, jsonBytes(req))
			sql(`INSERT INTO session (id,task_id,project_id,directed_by) VALUES ($1,$2,$3,$4)`, session, task, project, testOwnerEmail)
			sql(`INSERT INTO execution (id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
				VALUES ($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7,'{"report":{"outcome":"succeeded"}}')`,
				publisher, task, session, project, testOwnerEmail, merged.Add(-5*time.Minute), merged.Add(-time.Minute))

			if tc.pendingOriginal {
				publication := doc{"host": "github.com", "branch": pr.Branch, "headSha": pr.HeadSHA,
					"number": pr.Number, "sourceExecutionId": publisher}
				sql(`INSERT INTO audit_log(id,target,field,value,actor,project_id,at)
					VALUES($1,$2,'publish_draft',$3,'fleet',$4,$5)`,
					newID(), "publishing:"+pr.Repo, jsonBytes(publication), project, merged.Add(-2*time.Minute))
			}

			var verifierRun string
			switch tc.mode {
			case "regression":
				attemptNum := 1
				if tc.earlierKeyedPass {
					passRun := newID()
					sql(`INSERT INTO execution (id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
						VALUES ($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7,$8)`,
						passRun, task, session, project, testOwnerEmail, merged.Add(10*time.Minute), merged.Add(12*time.Minute),
						jsonBytes(doc{"report": doc{
							"outcome":   "succeeded",
							"liveCheck": key,
							"summary":   "Earlier check passed before regression.",
						}}))
					sql(`INSERT INTO task_delivery_verification (verification_key,task_id,project_id,execution_id,deadline,attempt)
						VALUES ($1,$2,$3,$4,$5,$6)`, key, task, project, passRun, merged.Add(deliveryCheckWindow), attemptNum)
					attemptNum++
				}
				verifierRun = newID()
				sql(`INSERT INTO execution (id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
					VALUES ($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7,$8)`,
					verifierRun, task, session, project, testOwnerEmail, merged.Add(20*time.Minute), merged.Add(23*time.Minute),
					jsonBytes(doc{"report": doc{
						"outcome": "failed",
						"summary": "Production timing failed on v1.261211.32 (PR #1903): desktop 30-day first content measured 6.411 s and 4.834 s vs 4 s required.",
					}}))
				sql(`INSERT INTO task_delivery_verification (verification_key,task_id,project_id,execution_id,deadline,attempt)
					VALUES ($1,$2,$3,$4,$5,$6)`, key, task, project, verifierRun, merged.Add(deliveryCheckWindow), attemptNum)
			case "missing_fixture", "unavailable_evidence":
				verifierRun = newID()
				summary := tc.wantDetail
				if summary == "" {
					summary = "Missing fixture on installed release."
				}
				sql(`INSERT INTO execution (id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
					VALUES ($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7,$8)`,
					verifierRun, task, session, project, testOwnerEmail, merged.Add(20*time.Minute), merged.Add(23*time.Minute),
					jsonBytes(doc{"report": doc{
						"outcome":      "failed",
						"liveCheck":    key,
						"liveCheckGap": tc.mode,
						"summary":      summary,
					}}))
				sql(`INSERT INTO task_delivery_verification (verification_key,task_id,project_id,execution_id,deadline,attempt)
					VALUES ($1,$2,$3,$4,$5,1)`, key, task, project, verifierRun, merged.Add(deliveryCheckWindow))
			case "post_merge_incomplete":
				sql(`INSERT INTO execution (id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
					VALUES ($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7,'{"report":{"outcome":"failed","summary":"Post-merge work remained incomplete."}}')`,
					newID(), task, session, project, testOwnerEmail, merged.Add(5*time.Minute), merged.Add(6*time.Minute))
			}

			if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
				row, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				if err := retainTaskDelivery(q, row, pr); err != nil {
					return err
				}
				if tc.preUpgradeProblem {
					_, err := problemRaiseID(q, "task-recovery", Problem{
						Cause: taskRecoveryCause(task, "delivery"), ProjectID: project,
						Text: "Historical installed delivery · Fleet recorded a failure despite a retained installation. Review the remaining evidence and complete with a gap. Eligible controls: complete_with_gap.",
						Data: map[string]string{"taskId": task},
					})
					return err
				}
				return wakeTask(q, task)
			}); err != nil {
				t.Fatal(err)
			}
			if tc.earlierAttestation {
				var detail contract.TaskDetail
				e.opInto(t, "task_live_check_attach", doc{
					"taskId":           task,
					"observed":         "Earlier affirmative check after install",
					"checkedAt":        merged.Add(15 * time.Minute).Format(time.RFC3339),
					"installedVersion": pr.Release,
					"outcome":          "affirmative",
					"complete":         true,
				}, e.ownerHeaders(), &detail)
			}
			if tc.preUpgradeProblem {
				sql(`INSERT INTO task_wake (id,kind,source_id,task_id,project_id,disposition)
					VALUES ('task:'||$1,'task',$1,$1,$2,'historical installed delivery needs recovery')
					ON CONFLICT (id) DO UPDATE SET disposition=excluded.disposition`, task, project)
				if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
					t.Fatal(err)
				}
			}
			runLifecycleWake(t, e, "task:"+task, time.Now().UTC().Add(time.Second))

			problem := assertTaskRecoveryProblem(t, e, task, "delivery", "")
			var problemText string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM problem WHERE id=$1`, problem).Scan(&problemText); err != nil {
				t.Fatal(err)
			}
			if tc.mode == "regression" || tc.mode == "post_merge_incomplete" {
				if strings.Contains(problemText, "complete with a gap") || !strings.Contains(problemText, tc.wantBlocked) || !strings.Contains(problemText, "Eligible controls: none") {
					t.Fatalf("unexpected problem guidance for %s: %q", tc.mode, problemText)
				}
			} else if !tc.activeWork && !tc.held {
				if !strings.Contains(problemText, "Eligible controls: complete_with_gap.") {
					t.Fatalf("expected complete_with_gap eligible in problem text for %s: %q", tc.mode, problemText)
				}
			}
			if tc.preUpgradeProblem {
				var listed contract.ProblemsListReply
				e.opInto(t, "problems_list", doc{"projectId": project, "state": "open"}, e.ownerHeaders(), &listed)
				idx := slices.IndexFunc(listed.Problems, func(p contract.ProblemRow) bool { return p.Id == problem })
				if idx < 0 || strings.Contains(listed.Problems[idx].Text, "complete with a gap") || !strings.Contains(listed.Problems[idx].Text, tc.wantBlocked) {
					t.Fatalf("problems_list retained stale guidance: %+v", listed.Problems)
				}
				if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
					t.Fatal(err)
				}
				var disp string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id='task:'||$1`, task).Scan(&disp); err != nil {
					t.Fatal(err)
				}
				if disp != "historical installed delivery ineligible for gap" {
					t.Fatalf("audit re-queued already refreshed historical problem: disposition=%q", disp)
				}
			}

			if tc.activeWork {
				sql(`INSERT INTO execution (id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,data)
					VALUES ($1,'agent_run',$2,$3,$4,'running','confirmed',$5,$6,'{}')`,
					newID(), task, session, project, testOwnerEmail, now)
			}
			if tc.held {
				sql(`UPDATE task SET held_by='owner',held_by_name='Owner' WHERE id=$1`, task)
			}

			var pendingArtifact string
			if tc.pendingOriginal {
				pendingArtifact = reserveInstalledOriginal(t, e, task, publisher, pr, false, "leave-pending", nil)
			}
			var preview contract.ProblemGetReply
			e.opInto(t, "problem_get", doc{"id": problem}, e.ownerHeaders(), &preview)
			if preview.Recovery == nil {
				t.Fatal("missing recovery eligibility")
			}

			input := doc{"id": problem, "action": "complete_with_gap", "reason": dutyReason}
			if tc.held {
				if preview.Recovery.State != "stale" || !strings.Contains(deref(preview.Recovery.Reason), tc.wantBlocked) {
					t.Fatalf("held task preview = %+v, want stale %q", preview.Recovery, tc.wantBlocked)
				}
				status, body := e.callJSON(t, "POST", "/api/ops/problem_recover", input, e.ownerHeaders())
				if status != 409 || body["message"] != deref(preview.Recovery.Reason) {
					t.Fatalf("held task apply = %d %v, want 409 %q", status, body, deref(preview.Recovery.Reason))
				}
				return
			}

			i := slices.IndexFunc(preview.Recovery.Actions, func(a contract.ProblemRecoveryAction) bool {
				return a.Action == "complete_with_gap"
			})
			if i < 0 {
				t.Fatal("missing complete_with_gap action in preview")
			}
			action := preview.Recovery.Actions[i]

			if tc.wantBlocked != "" {
				if action.Status == "eligible" || !strings.Contains(deref(action.Reason), tc.wantBlocked) {
					t.Fatalf("preview = %+v, want blocked containing %q", action, tc.wantBlocked)
				}
				status, body := e.callJSON(t, "POST", "/api/ops/problem_recover", input, e.ownerHeaders())
				if status != 409 || body["message"] != deref(action.Reason) {
					t.Fatalf("apply = %d %v, want 409 %q", status, body, deref(action.Reason))
				}
				var state string
				var gapProblems int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,(SELECT count(*) FROM problem WHERE cause=$2) FROM task WHERE id=$1`,
					task, deliveryGapCause(task)).Scan(&state, &gapProblems); err != nil {
					t.Fatal(err)
				}
				if state != "failed" || gapProblems != 0 {
					t.Fatalf("blocked case mutated task: state=%s gapProblems=%d", state, gapProblems)
				}
				if tc.pendingOriginal {
					var unresolved bool
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.accepted_at IS NULL
						AND EXISTS (SELECT 1 FROM problem p WHERE p.id=$3 AND p.state='open')
						AND EXISTS (SELECT 1 FROM artifact a JOIN artifact_copy c ON c.artifact_id=a.id
							WHERE a.id=$2 AND a.execution_id=$4 AND a.required AND a.role='original'
							  AND a.state='pending' AND c.state IN ('pending','copying')
							  AND c.lease_expires_at>now())
						FROM task t WHERE t.id=$1`, task, pendingArtifact, problem, publisher).Scan(&unresolved); err != nil || !unresolved {
						t.Fatalf("historical refusal must leave the problem open and retain the unaccepted upload: %t, %v", unresolved, err)
					}
				}
				return
			}

			if action.Status != "eligible" {
				t.Fatalf("preview = %+v, want eligible", action)
			}
			if tc.useDutyCaller {
				if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
					q.person = &Person{Email: testOwnerEmail, Owner: true}
					q.agent = "execution:" + dutyRun
					_, err := e.app.runOp(q, "problem_recover", jsonBytes(input), nil)
					return err
				}); err != nil {
					t.Fatalf("duty problem_recover failed: %v", err)
				}
			} else {
				status, body := e.callJSON(t, "POST", "/api/ops/problem_recover", input, e.ownerHeaders())
				if status != 200 {
					t.Fatalf("operator problem_recover failed: %d %v", status, body)
				}
			}

			var state, gapState, gapKind, detail, oldState, executionID string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state,p.state,coalesce(p.data->>'gapKind',''),
				coalesce(p.data->>'reason',''),old.state,coalesce(p.data->>'executionId','')
				FROM task t JOIN problem p ON p.cause=$2 JOIN problem old ON old.cause=$3 WHERE t.id=$1`,
				task, deliveryGapCause(task), taskRecoveryCause(task, "delivery")).
				Scan(&state, &gapState, &gapKind, &detail, &oldState, &executionID); err != nil {
				t.Fatal(err)
			}
			if state != "completed" || gapState != "open" || oldState != "closed" || gapKind != tc.wantGapKind || detail != tc.wantDetail || executionID != verifierRun {
				t.Fatalf("state=%s gapState=%s oldState=%s gapKind=%q (want %q) detail=%q (want %q) executionID=%q (want %q)",
					state, gapState, oldState, gapKind, tc.wantGapKind, detail, tc.wantDetail, executionID, verifierRun)
			}
		})
	}
}

// Verify automatic expired-lease settlement does not turn a measured regression into expired_recovery_lease
// when a later native binding failure triggers settleInstalledRecoveryLease.
func TestInstalledBindingFailureLeaseDoesNotSettleRegression(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	const check = "Verify /system/spend desktop 30-day first content <= 4 s on production"
	for _, tc := range []struct {
		name           string
		withRegression bool
		wantState      string
		wantGapCount   int
	}{
		{name: "regression before binding failure stays open", withRegression: true, wantState: "waiting", wantGapCount: 0},
		{name: "no regression settles with expired recovery lease", withRegression: false, wantState: "completed", wantGapCount: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, sid, bindingRun := newID(), newID(), newID()
			now := time.Now().UTC().Truncate(time.Second)
			merged := now.Add(-20 * time.Minute)
			pr := installedRecoveryTestPR(sid, merged)
			key := deliveryCheckKey(task, check, pr)
			sql := func(query string, args ...any) { lifecycleSQL(t, e, query, args...) }
			sql(`INSERT INTO task(id,title,project_id,state,wait_reason,completion_requirements,directed_by)
				VALUES($1,$1,$2,'waiting','awaiting recovery',$3,$4)`,
				task, project, jsonBytes(doc{"liveCheck": check, "visualImpact": "nonvisual"}), testOwnerEmail)
			sql(`INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)`, sid, task, project, testOwnerEmail)
			if tc.withRegression {
				verifier := newID()
				sql(`INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,started_at,ended_at,directed_by,data)
					VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6,$7,$8)`,
					verifier, task, sid, project, merged.Add(time.Minute), merged.Add(2*time.Minute), testOwnerEmail,
					jsonBytes(doc{"report": doc{"outcome": "failed", "summary": "Desktop 30-day first content measured 6.411 s vs 4 s."}}))
				sql(`INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt)
					VALUES($1,$2,$3,$4,$5,1)`, key, task, project, verifier, merged.Add(deliveryCheckWindow))
			}
			sql(`INSERT INTO execution(id,kind,state,observation,problem,task_id,session_id,project_id,ended_at,directed_by,data)
				VALUES($1,'agent_run','failed','confirmed',$2,$3,$4,$5,$6,$7,'{}')`,
				bindingRun, nativeBindingPreparationFailure, task, sid, project, merged.Add(3*time.Minute), testOwnerEmail)
			sql(`INSERT INTO task_recovery(task_id,project_id,deadline,turns,execution_id)
				VALUES($1,$2,$3,1,$4)`, task, project, now.Add(-time.Minute), bindingRun)
			if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
				row, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				if err := retainTaskDelivery(q, row, pr); err != nil {
					return err
				}
				return wakeTask(q, task)
			}); err != nil {
				t.Fatal(err)
			}
			runLifecycleWake(t, e, "task:"+task, time.Now().UTC().Add(time.Second))

			var state string
			var gapCount int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,(SELECT count(*) FROM problem WHERE cause=$2 AND state='open') FROM task WHERE id=$1`,
				task, deliveryGapCause(task)).Scan(&state, &gapCount); err != nil {
				t.Fatal(err)
			}
			if state != tc.wantState || gapCount != tc.wantGapCount {
				t.Fatalf("state=%s (want %s) gapCount=%d (want %d)", state, tc.wantState, gapCount, tc.wantGapCount)
			}
		})
	}
}
