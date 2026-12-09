package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestRegisterOmittedInstalledVisualCheck(t *testing.T) {
	e := openTestCoordinator(t, false)
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "omitted-check-project", "id": "fleet", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"},
			"repos": []doc{{"remote": "https://github.com/taskqorg/fleet.git"}}, "integration": doc{"autoAccept": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented installed visual delivery."}},
	}}, e.ownerHeaders(), &project)
	write := func(t *testing.T, fn func(q *Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, fn); err != nil {
			t.Fatal(err)
		}
	}

	const criterion = "Show a synthetic pressure window on the host and an overlapping execution."
	const brief = "Release the selected design.\n" + criterion
	for _, scenario := range []string{"omitted", "changed policy", "stale target", "stale selection", "new prose", "prior admission",
		"active work", "unresolved reply", "rejected result"} {
		t.Run(scenario, func(t *testing.T) {
			sql := func(s string, args ...any) {
				t.Helper()
				lifecycleSQL(t, e, s, args...)
			}
			var task contract.TaskDetail
			e.opInto(t, "task_create", doc{"projectId": "fleet", "title": "Show installed pressure", "expectedOutcome": brief,
				"completionRequirements": doc{"visualImpact": "visual"}}, e.ownerHeaders(), &task)
			sql("UPDATE task SET state='waiting',wait_reason='awaiting implementation' WHERE id=$1", task.Id)
			sid, publisher, followup, selection := newID(), newID(), newID(), newID()
			sideSession, sideRun, original, message := newID(), newID(), newID(), newID()
			now := time.Now().UTC().Truncate(time.Second)
			pr := installedRecoveryTestPR(sid, now.Add(-10*time.Minute))
			sql(`INSERT INTO session(id,project_id,task_id,directed_by,payload)
				VALUES($1,'fleet',$2,$3,'{"role":"worker"}'),($4,'fleet',$2,$3,'{"role":"designer"}')`,
				sid, task.Id, testOwnerEmail, sideSession)
			sql(`INSERT INTO execution (id,kind,state,observation,project_id,session_id,task_id,directed_by,started_at,ended_at,problem)
				VALUES ($1,'agent_run','failed','unconfirmed','fleet',$2,$3,$4,$5::timestamptz-interval '15 min',
				 $5::timestamptz-interval '12 min','unknown:abandoned'),
				($6,'agent_run','succeeded','confirmed','fleet',$2,$3,$4,$5::timestamptz-interval '5 min',$5::timestamptz-interval '4 min',NULL),
				($7,'agent_run','succeeded','confirmed','fleet',$8,$3,$4,$5::timestamptz-interval '3 min',$5::timestamptz-interval '2 min',NULL)`,
				publisher, sid, task.Id, testOwnerEmail, now, followup, sideRun, sideSession)
			sql(`INSERT INTO message (id,session_id,execution_id,project_id,text,sent_by,updated_at)
				VALUES ($1,$2,$3,'fleet',$4,$5,$6)`, message, sid, publisher, brief, testOwnerEmail, now.Add(-15*time.Minute))
			sql(`INSERT INTO question (id,kind,project_id,task_id,text,options,state,answer,answered_by,addressed_to,data)
				VALUES ($1,'operator_decision','fleet',$2,'Invented selection','[]','answered',$3,$4,$4,$5)`,
				selection, task.Id, designUnsealedAnswer, testOwnerEmail, jsonBytes(doc{
					"designUnsealedSelection": doc{"unsealed": true, "revision": 1, "repository": githubPublicRepo},
					"designBuildExecution":    followup, "priorDesignBuildExecutions": []string{publisher},
				}))
			sql(`INSERT INTO artifact (id,project_id,scope,content_hash,size,media_type,name,task_id,execution_id,state,required)
				VALUES ($1,'fleet','prod',$2,8,'text/plain','Invented loopback result',$3,$4,'stored',true)`,
				original, sha256hex([]byte(original)), task.Id, publisher)
			write(t, func(q *Request) error {
				t, err := taskLoad(q, task.Id)
				if err != nil {
					return err
				}
				if err := retainTaskDelivery(q, t, pr); err != nil {
					return err
				}
				record := doc{"sourceExecutionId": publisher, "commandId": "invented-publish", "baseBranch": "main",
					"provider": "github", "host": "github.com", "repo": githubPublicRepo, "state": "OPEN", "kind": "pull_request",
					"branch": pr.Branch, "number": pr.Number, "headSha": pr.HeadSHA, "taskId": task.Id}
				if err := audit(q, "publishing:"+githubPublicRepo, "publish_draft", nil, record, auditExtra{ProjectID: t.ProjectID}); err != nil {
					return err
				}
				return audit(q, "forge:invented", "code-review", nil, record, auditExtra{ProjectID: t.ProjectID})
			})

			request := doc{"taskId": task.Id, "criterion": criterion, "briefMessageId": message, "prUrl": pr.URL, "headSha": pr.HeadSHA,
				"mergeSha": pr.MergeSHA, "release": pr.Release, "releaseTarget": pr.ReleaseTarget,
				"publisherExecutionId": publisher, "designSelectionId": selection}
			switch scenario {
			case "omitted", "changed policy":
				e.opInto(t, "task_update", doc{"taskId": task.Id, "expectedOutcome": brief + "\nLanding: wait — live check: " + criterion},
					e.ownerHeaders(), &contract.TaskDetail{})
				// A fresh observation of the same installation must keep its original check binding.
				write(t, func(q *Request) error { return retainTaskDelivery(q, db.Task{ID: task.Id}, pr) })
				runLifecycleWake(t, e, "task:"+task.Id, time.Now().Add(time.Second))
				var disposition string
				err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT disposition FROM task_wake WHERE id=$1", "task:"+task.Id).Scan(&disposition)
				if err != nil || disposition != "live check policy changed" {
					t.Fatalf("ordinary edit produced %q instead of a policy refusal: %v", disposition, err)
				}
				if scenario == "omitted" {
					e.opInto(t, "task_update", doc{"taskId": task.Id, "expectedOutcome": brief}, e.ownerHeaders(), &contract.TaskDetail{})
				}
			case "stale target":
				request["releaseTarget"] = strings.Repeat("c", 40)
			case "stale selection":
				request["designSelectionId"] = newID()
			case "new prose":
				const laterCriterion = "Check a new condition added after installation."
				e.opInto(t, "task_update", doc{"taskId": task.Id, "expectedOutcome": brief + "\n" + laterCriterion}, e.ownerHeaders(), &contract.TaskDetail{})
				request["criterion"] = laterCriterion
			case "prior admission":
				sql(`INSERT INTO task_delivery_verification (task_id,project_id,verification_key,execution_id,deadline,attempt)
					VALUES ($1,'fleet',$2,$3,now()+interval '10 minutes',1)`, task.Id, strings.Repeat("d", 64), followup)
			case "active work":
				sql("UPDATE execution SET state='running',ended_at=NULL WHERE id=$1", sideRun)
			case "unresolved reply":
				sql(`INSERT INTO task_wake(id,kind,source_id,task_id,project_id,disposition)
					VALUES('reply:'||$1,'reply',$1,$2,'fleet','reply receipt needs recovery')`, selection, task.Id)
			case "rejected result":
				sql(`INSERT INTO question (id,kind,project_id,task_id,execution_id,text,state,answer,answered_by)
					VALUES ($1,'acceptance','fleet',$2,$3,'Invented rejection','answered','rejected',$4)`,
					newID(), task.Id, publisher, testOwnerEmail)
			}

			call := func(input doc) (int, doc) {
				return e.callJSON(t, "POST", "/api/ops/task_reconcile_live_check", input, e.ownerHeaders())
			}
			if scenario == "omitted" {
				agent := scopedRequest(e.ctx, e.app, &Person{Email: testOwnerEmail, Owner: true})
				agent.agent = "execution:" + publisher
				var denied *HTTPError
				if _, err := e.app.runOp(agent, "task_reconcile_live_check", jsonBytes(request), nil); !asHTTP(err, &denied) || denied.Code != 403 {
					t.Fatalf("publisher registered its own live check: %v", err)
				}
				agent.agent = "execution:" + sideRun
				call = func(input doc) (int, doc) {
					result, err := e.app.runOp(agent, "task_reconcile_live_check", jsonBytes(input), nil)
					if err != nil {
						t.Fatal(err)
					}
					return 200, agentView[doc](result)
				}
			}
			status, body := call(request)
			if scenario != "omitted" {
				if status != 409 {
					t.Fatalf("expected preflight conflict, got %d: %v", status, body)
				}
				var key string
				var registration bool
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT d.verification_key, t.completion_requirements ? 'liveCheckRegistration'
					FROM task t JOIN task_delivery_result d ON d.task_id=t.id WHERE t.id=$1`, task.Id).Scan(&key, &registration)
				if err != nil || key != deliveryCheckKey(task.Id, "", pr) || registration {
					t.Fatalf("refusal changed registration or proof: %q, %v, %v", key, registration, err)
				}
				return
			}
			if status != 200 {
				t.Fatalf("registration returned %d: %v", status, body)
			}
			var receipt contract.TaskReconcileLiveCheckReply
			if err := json.Unmarshal(jsonBytes(body), &receipt); err != nil {
				t.Fatal(err)
			}
			if status, replay := call(request); status != 200 || replay["executionId"] != receipt.ExecutionId || replay["liveCheck"] != receipt.LiveCheck {
				t.Fatalf("replay did not return the original receipt: %d %v", status, replay)
			}
			var admissions, audits, offers int
			var source, taskBrief, originalState, publisherState string
			err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
				(SELECT count(*) FROM task_delivery_verification WHERE task_id=t.id AND verification_key=d.verification_key),
				(SELECT count(*) FROM audit_log WHERE target='task:'||t.id AND field='live_check_registered'),
				(SELECT count(*) FROM question WHERE task_id=t.id AND kind='acceptance'),
				(SELECT session_id FROM execution WHERE id=$2),t.expected_outcome,
				(SELECT state FROM artifact WHERE id=$3),(SELECT observation FROM execution WHERE id=$4)
				FROM task t JOIN task_delivery_result d ON d.task_id=t.id WHERE t.id=$1`,
				task.Id, receipt.ExecutionId, original, publisher).Scan(&admissions, &audits, &offers, &source, &taskBrief, &originalState, &publisherState)
			if err != nil || admissions != 1 || audits != 1 || offers != 0 || source != sid || taskBrief != brief ||
				originalState != "stored" || publisherState != "unconfirmed" {
				t.Fatalf("registration readback: admissions %d audits %d offers %d session %s brief %q artifact %s publisher %s, %v",
					admissions, audits, offers, source, taskBrief, originalState, publisherState, err)
			}
			checkEvidence := func(q *Request, want bool) error {
				tk, err := taskLoad(q, task.Id)
				if err != nil {
					return err
				}
				got, err := taskDeliveryVerified(q, tk, criterion, pr)
				if err == nil && got != want {
					t.Fatalf("verified = %v, expected %v", got, want)
				}
				return err
			}

			// The ordinary report names the real key but has no keyed admission.
			sql(`UPDATE execution SET data=jsonb_build_object('report',jsonb_build_object('outcome','succeeded','liveCheck',$2::text))
				WHERE id=$1`, followup, receipt.LiveCheck)
			write(t, func(q *Request) error {
				allowed, _, err := taskAutomaticStartPreview(q, receipt.ExecutionId)
				if err == nil && !allowed {
					t.Fatal("registered check was not eligible for handout")
				}
				return err
			})
			write(t, func(q *Request) error { return checkEvidence(q, false) })
			sql(`UPDATE execution SET state='succeeded',observation='confirmed',started_at=now(),ended_at=now(),
				data=data||jsonb_build_object('report',jsonb_build_object('outcome','failed','liveCheck',$2::text,'liveCheckGap','missing_fixture'))
				WHERE id=$1`, receipt.ExecutionId, receipt.LiveCheck)
			runLifecycleWake(t, e, "task:"+task.Id, time.Now().Add(time.Second))
			err = e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM task_delivery_verification WHERE task_id=$1", task.Id).Scan(&admissions)
			if err != nil || admissions != 1 {
				t.Fatalf("recovery wake replaced the check: %d, %v", admissions, err)
			}

			sql(`UPDATE execution SET data=jsonb_set(data #- '{report,liveCheckGap}','{report,outcome}','"succeeded"') WHERE id=$1`, receipt.ExecutionId)
			write(t, func(q *Request) error { return checkEvidence(q, true) })
			next := pr
			next.ReleaseTarget = strings.Repeat("e", 40)
			write(t, func(q *Request) error {
				if err := retainTaskDelivery(q, db.Task{ID: task.Id}, next); err != nil {
					return err
				}
				return checkEvidence(q, false)
			})
		})
	}
}
