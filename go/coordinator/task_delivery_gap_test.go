package main

import (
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
		{name: "no required check", attempt: "no requirement", blocked: "no required delivery live check"},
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
