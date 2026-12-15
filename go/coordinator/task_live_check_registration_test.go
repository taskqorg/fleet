package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

	for _, scenario := range []string{"omitted", "time-bound brief", "changed policy", "stale target", "stale selection", "new prose", "prior admission",
		"active work", "unresolved reply", "rejected result"} {
		t.Run(scenario, func(t *testing.T) {
			criterion := "Show a synthetic pressure window on the host and an overlapping execution."
			if scenario == "time-bound brief" {
				criterion = `How to check: for three days the sent summary matches a direct read of the same data at send time; the "only you" list is empty when the owner has done the actions. Result: a merged and installed PR in taskqorg/fleet with home.md and telegram-cards.md updated.`
			}
			brief := "Release the selected design.\n" + criterion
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
			if scenario == "time-bound brief" {
				now = now.AddDate(0, 0, -4)
			}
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
			if scenario == "time-bound brief" {
				// The installed publisher had a confirmed exit and no completion report or artifacts.
				sql(`UPDATE execution SET state='succeeded',observation='confirmed',problem=NULL WHERE id=$1`, publisher)
				sql(`UPDATE artifact SET required=false, execution_id=$2 WHERE id=$1`, original, sideRun)
				sql(`UPDATE execution SET data=jsonb_build_object('report',jsonb_build_object(
					'outcome','succeeded','summary','Three-day live comparison and deployed Home walk pending')) WHERE id=$1`, followup)
			}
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

			assertOpenOffers := func(want int) {
				t.Helper()
				var count int
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question
					WHERE task_id=$1 AND kind='acceptance' AND state='open'`, task.Id).Scan(&count)
				if err != nil || count != want {
					t.Fatalf("open acceptance offers = %d, want %d (%v)", count, want, err)
				}
			}
			if scenario == "time-bound brief" {
				wake := func() {
					t.Helper()
					write(t, func(q *Request) error { return wakeTask(q, task.Id) })
					runLifecycleWake(t, e, "task:"+task.Id, time.Now().Add(time.Second))
				}
				wake()
				assertOpenOffers(0)
				var current contract.TaskDetail
				e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &current)
				if current.State != "waiting" || deref(current.WaitReason) != awaitingObservationPolicy {
					t.Fatalf("missing observation policy did not hold the task: %s, %v", current.State, current.WaitReason)
				}
				withdrawn := newID()
				sql(`INSERT INTO question (id,kind,project_id,task_id,execution_id,text,state,asked_by,data)
					VALUES ($1,'acceptance','fleet',$2,$3,'Invented premature offer','open','fleet:delivery',$4)`,
					withdrawn, task.Id, publisher, jsonBytes(doc{"delivery": pr, "artifactIds": []string{}}))
				wake()
				assertOpenOffers(0)
				var state string
				var audited bool
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.state,
					EXISTS (SELECT 1 FROM audit_log a WHERE a.target='question:'||q.id AND a.field='state' AND a.value='"withdrawn"'::jsonb)
					FROM question q WHERE q.id=$1`, withdrawn).Scan(&state, &audited)
				if err != nil || state != "withdrawn" || !audited {
					t.Fatalf("stale offer reconciliation = %q, audited %v (%v)", state, audited, err)
				}
			}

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
			if scenario != "omitted" && scenario != "time-bound brief" {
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
				(SELECT count(*) FROM question WHERE task_id=t.id AND kind='acceptance' AND state='open'),
				(SELECT session_id FROM execution WHERE id=$2),t.expected_outcome,
				(SELECT state FROM artifact WHERE id=$3),(SELECT observation FROM execution WHERE id=$4)
				FROM task t JOIN task_delivery_result d ON d.task_id=t.id WHERE t.id=$1`,
				task.Id, receipt.ExecutionId, original, publisher).Scan(&admissions, &audits, &offers, &source, &taskBrief, &originalState, &publisherState)
			wantPublisherState := "unconfirmed"
			if scenario == "time-bound brief" {
				wantPublisherState = "confirmed"
			}
			if err != nil || admissions != 1 || audits != 1 || offers != 0 || source != sid || taskBrief != brief ||
				originalState != "stored" || publisherState != wantPublisherState {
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
					t.Fatalf("verified = %v, expected %v, active receipt %+v", got, want, registeredLiveCheck(tk).activeReceipt())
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
				data=data||jsonb_build_object('report',jsonb_build_object('outcome','failed','liveCheck',$2::text,'liveCheckGap','missing_fixture','summary','Invented fixture missing'))
				WHERE id=$1`, receipt.ExecutionId, receipt.LiveCheck)
			write(t, func(q *Request) error {
				outcomes, err := taskOutcomes(q, []string{task.Id})
				got := outcomes[task.Id]
				if err == nil && (deref(got.Proof) != "cannot_be_proven" || deref(got.ProofReason) != "Invented fixture missing") {
					t.Fatalf("registered gap without Problem: proof %q reason %q", deref(got.Proof), deref(got.ProofReason))
				}
				return err
			})
			runLifecycleWake(t, e, "task:"+task.Id, time.Now().Add(time.Second))
			err = e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM task_delivery_verification WHERE task_id=$1", task.Id).Scan(&admissions)
			if err != nil || admissions != 1 {
				t.Fatalf("recovery wake replaced the check: %d, %v", admissions, err)
			}
			if scenario == "time-bound brief" {
				assertOpenOffers(0)
			}

			sql(`UPDATE execution SET data=jsonb_set(data #- '{report,liveCheckGap}','{report,outcome}','"succeeded"') WHERE id=$1`, receipt.ExecutionId)
			write(t, func(q *Request) error { return checkEvidence(q, true) })
			if scenario == "time-bound brief" {
				// A matching confirmed check after installation permits a human offer.
				write(t, func(q *Request) error { return wakeTask(q, task.Id) })
				runLifecycleWake(t, e, "task:"+task.Id, time.Now().Add(time.Second))
				assertOpenOffers(0)
				var delivered contract.TaskDetail
				e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &delivered)
				if delivered.DeliveredResult == nil || !delivered.DeliveredResult.CanSettle {
					t.Fatalf("confirmed check did not unlock Delivered: %+v", delivered.DeliveredResult)
				}
				t.Log("incomplete observation blocked acceptance, matching keyed observation retained a human-settleable result")
				return
			}
			sql(`UPDATE execution SET data=data||jsonb_build_object('report',jsonb_build_object(
				'outcome','failed','summary','Invented fixture missing','liveCheck',$2::text,'liveCheckGap','missing_fixture'))
				WHERE id=$1`, receipt.ExecutionId, receipt.LiveCheck)
			recheckRegisteredFixture(t, e, task.Id, pr, selection, receipt, request, checkEvidence, write)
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

func recheckRegisteredFixture(t *testing.T, e *testCoordEnv, taskID string, pr deliveryMergedPR, selection string,
	first contract.TaskReconcileLiveCheckReply, registration doc, check func(*Request, bool) error,
	write func(*testing.T, func(*Request) error)) {
	t.Helper()
	sql := func(s string, args ...any) { t.Helper(); lifecycleSQL(t, e, s, args...) }
	var originalRecord string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->'report' FROM execution WHERE id=$1`, first.ExecutionId).Scan(&originalRecord); err != nil {
		t.Fatal(err)
	}
	source, sourceTask, sourceSession, decision := newID(), newID(), newID(), newID()
	artifact, staleArtifact, mismatchedArtifact := newID(), newID(), newID()
	reportArtifact, misleadingReport, negativeReport := newID(), newID(), newID()
	wrongKeyReport, wrongMatchReport, wrongTagReport := newID(), newID(), newID()
	wrongTargetReport, alternateFormReport := newID(), newID()
	gapEnd := time.Now().UTC().Add(-time.Minute)
	sql("UPDATE execution SET started_at=$2,ended_at=$2 WHERE id=$1", first.ExecutionId, gapEnd)
	sql("INSERT INTO task(id,project_id,title,state) VALUES ($1,'fleet','Invented fixture observations','completed')", sourceTask)
	var sourceCode string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT code FROM task WHERE id=$1", sourceTask).Scan(&sourceCode); err != nil {
		t.Fatal(err)
	}
	sql("INSERT INTO session(id,project_id,task_id,directed_by) VALUES ($1,'fleet',$2,$3)", sourceSession, sourceTask, testOwnerEmail)
	sql(`INSERT INTO execution (id,kind,state,observation,project_id,session_id,task_id,directed_by,started_at,ended_at,data)
		VALUES ($1,'agent_run','succeeded','confirmed','fleet',$2,$3,$4,$5,$5,'{"report":{"outcome":"succeeded"}}')`,
		source, sourceSession, sourceTask, testOwnerEmail, gapEnd.Add(30*time.Second))
	var problem string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM problem WHERE cause=$1 AND state='open'`,
		taskRecoveryCause(taskID, "delivery")).Scan(&problem); err != nil {
		t.Fatal(err)
	}
	sql(`INSERT INTO question (id,kind,project_id,task_id,text,options,state,answer,answered_by,asked_at,answered_at,addressed_to,data)
		VALUES ($1,'operator_decision','fleet',$2,$5,'["Keep one attempt","Allow one fixture recheck"]',
		'answered','Allow one fixture recheck',$3,date_trunc('milliseconds',now()),now(),$3,
		jsonb_build_object('problemId',$4::text,'escalation','product'))`,
		decision, taskID, testOwnerEmail, problem, "Invented fixture recheck using "+sourceCode)
	digest := sha256hex([]byte("Invented signed release archive"))
	fixture := func(commit, archiveHash string) []byte {
		return jsonBytes(doc{"fixture": "Invented isolated release fixture", "archiveSHA256": archiveHash,
			"manifest": doc{"version": releaseVersionOf(pr.Release), "commit": commit}})
	}
	objects := map[string][]byte{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b := objects[r.URL.Path]; r.Method == "GET" && b != nil {
			_, _ = w.Write(b)
		} else {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	oldDir := storeSecretsDir
	storeSecretsDir = dir
	t.Cleanup(func() { storeSecretsDir = oldDir })
	if err := os.WriteFile(filepath.Join(dir, "s-fixture.key"), []byte(`{"accessKeyId":"invented","secretAccessKey":"invented"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	e.registerHost(t, "h-fixture")
	sql("INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES ('s-fixture','h-fixture','fleet',$1,'reachable')", server.URL)
	storeFixture := func(id, mediaType string, b []byte) string {
		t.Helper()
		hash := sha256hex(b)
		objects["/fleet/fleet/prod/"+hash] = b
		sql(`INSERT INTO artifact (id,project_id,scope,content_hash,size,media_type,name,task_id,execution_id,state,created_at)
			VALUES ($1,'fleet','prod',$2,$3,$7,'Invented fixture evidence',$4,$5,'stored',$6)`,
			id, hash, len(b), sourceTask, source, gapEnd.Add(time.Second), mediaType)
		sql("INSERT INTO artifact_copy (artifact_id,store_id,project_id,state) VALUES ($1,'s-fixture','fleet','verified')", id)
		var code string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT code FROM artifact WHERE id=$1", id).Scan(&code); err != nil {
			t.Fatal(err)
		}
		return code
	}
	bindingCode := storeFixture(artifact, "application/json", fixture(pr.ReleaseTarget, digest))
	staleCode := storeFixture(staleArtifact, "application/json", fixture(strings.Repeat("e", 40), digest))
	mismatchedCode := storeFixture(mismatchedArtifact, "application/json", fixture(pr.ReleaseTarget, strings.Repeat("e", 64)))
	reportText := func(tag, target, signature, archiveDigest string) []byte {
		return []byte(fmt.Sprintf("Invented %s target %s. %s %s. Bindings %s %s.",
			tag, target, signature, archiveDigest, bindingCode, mismatchedCode))
	}
	const affirmative = "SHA256SUMS verified with the pinned Fleet Ed25519 release key, and the archive matched the signed digest"
	positive := strings.Replace(string(reportText(pr.Release, pr.ReleaseTarget, affirmative, digest)), ". Bindings", ".\r\nBindings", 1)
	reportCode := storeFixture(reportArtifact, "text/markdown; charset=utf-8", []byte(positive))
	disallowed := []struct {
		id   string
		text []byte
	}{
		{misleadingReport, reportText(pr.Release, pr.ReleaseTarget, affirmative, digest+".extra")},
		{wrongTargetReport, reportText(pr.Release, pr.ReleaseTarget+"c", affirmative, digest)},
		{negativeReport, reportText(pr.Release, pr.ReleaseTarget, strings.Replace(affirmative, "verified", "was not verified", 1), digest)},
		{wrongKeyReport, reportText(pr.Release, pr.ReleaseTarget, strings.Replace(affirmative, "pinned Fleet", "different", 1), digest)},
		{wrongMatchReport, reportText(pr.Release, pr.ReleaseTarget, strings.Replace(affirmative, "archive matched", "archive never matched", 1), digest)},
		{wrongTagReport, reportText(pr.Release+"-other", pr.ReleaseTarget, affirmative, digest)},
		{alternateFormReport, reportText(pr.Release, pr.ReleaseTarget, "SHA256SUMS verified with the pinned Fleet Ed25519 release key, and the Linux archive matched the signed digest", digest)},
	}
	codes := []string{reportCode, bindingCode, staleCode, mismatchedCode}
	for _, report := range disallowed {
		codes = append(codes, storeFixture(report.id, "text/markdown", report.text))
	}
	sql("UPDATE execution SET data=$2 WHERE id=$1", source, jsonBytes(doc{"report": doc{"outcome": "succeeded",
		"at":      gapEnd.Add(20 * time.Second).UnixMilli(),
		"summary": strings.Join(codes, " ")}}))
	input := doc{"taskId": taskID, "originalLiveCheck": first.LiveCheck, "decisionId": decision,
		"fixtureArtifactId": artifact, "fixtureReportArtifactId": reportArtifact}
	call := func(want int, reason string) doc {
		t.Helper()
		status, body := e.callJSON(t, "POST", "/api/ops/task_recheck_live_check", input, e.ownerHeaders())
		if status != want || !strings.Contains(string(jsonBytes(body)), reason) {
			t.Fatalf("recheck = %d %v, want %d %s", status, body, want, reason)
		}
		return body
	}
	agent := scopedRequest(e.ctx, e.app, &Person{Email: testOwnerEmail, Owner: true})
	for _, executionID := range []string{first.ExecutionId, registration["publisherExecutionId"].(string)} {
		agent.agent = "execution:" + executionID
		var denied *HTTPError
		if _, err := e.app.runOp(agent, "task_recheck_live_check", jsonBytes(input), nil); !asHTTP(err, &denied) || denied.Code != 403 {
			t.Fatalf("caller admitted its own fixture recheck: %v", err)
		}
	}
	input["originalLiveCheck"] = strings.Repeat("9", 64)
	call(409, "does not match the registration")
	input["originalLiveCheck"] = first.LiveCheck
	input["fixtureArtifactId"] = staleArtifact
	call(409, "does not match the registered exact release")
	input["fixtureArtifactId"] = mismatchedArtifact
	call(409, "does not corroborate the binding and signed archive")
	input["fixtureArtifactId"] = artifact
	for _, report := range disallowed {
		input["fixtureReportArtifactId"] = report.id
		call(409, "does not corroborate the binding and signed archive")
	}
	input["fixtureReportArtifactId"] = reportArtifact
	sql("UPDATE execution SET ended_at=(SELECT asked_at FROM question WHERE id=$2) WHERE id=$1", source, decision)
	call(409, "approved fixture source did not confirm both originals")
	sql(`UPDATE execution SET ended_at=$2,data=jsonb_set(data,'{report,at}',
		(SELECT to_jsonb((extract(epoch FROM asked_at)*1000)::bigint) FROM question WHERE id=$3)) WHERE id=$1`,
		source, gapEnd.Add(30*time.Second), decision)
	call(409, "approved fixture source did not confirm both originals")
	sql("UPDATE execution SET data=jsonb_set(data,'{report,at}',to_jsonb($2::bigint)) WHERE id=$1",
		source, gapEnd.Add(20*time.Second).UnixMilli())
	sql("UPDATE question SET addressed_to='invented@example.test' WHERE id=$1", decision)
	call(409, "Expected the authorized fixture-recheck decision")
	sql("UPDATE question SET addressed_to=$2 WHERE id=$1", decision, testOwnerEmail)
	sql("UPDATE question SET answered_by='fleet' WHERE id=$1", decision)
	call(409, "Expected the authorized fixture-recheck decision")
	sql("UPDATE question SET answered_by=$2 WHERE id=$1", decision, testOwnerEmail)
	sql("UPDATE execution SET state='running' WHERE id=$1", first.ExecutionId)
	call(409, "original attempt lacks a confirmed missing_fixture report")
	sql("UPDATE execution SET state='succeeded' WHERE id=$1", first.ExecutionId)
	sql("INSERT INTO task_dependency(task_id,depends_on_task_id,kind) VALUES ($1,$2,'blocks')", taskID, sourceTask)
	sql("UPDATE task SET state='waiting' WHERE id=$1", sourceTask)
	call(409, "unresolved dependency")
	sql("UPDATE task SET state='completed' WHERE id=$1", sourceTask)
	sql("UPDATE question SET state='withdrawn' WHERE id=$1", selection)
	call(409, "installation, publisher or selection changed")
	sql("UPDATE question SET state='answered' WHERE id=$1", selection)
	observer := newID()
	sql(`INSERT INTO execution (id,kind,state,observation,project_id,session_id,task_id,directed_by,started_at,ended_at,data)
		SELECT $1,kind,state,observation,project_id,session_id,task_id,directed_by,now(),now(),'{"report":{"outcome":"failed"}}'
		FROM execution WHERE id=$2`, observer, first.ExecutionId)
	call(409, "Newer task work conflicts")
	sql("UPDATE execution SET data='{}' WHERE id=$1", observer)
	if err := os.WriteFile(filepath.Join(dir, "healthy"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	oldReleaseDir, oldVersion := releaseDir, version
	t.Cleanup(func() { releaseDir, version = oldReleaseDir, oldVersion })
	releaseDir = func() string { return dir }
	version = "1.261206.1"
	call(409, "confirmed rollout downgrade")
	version = "1.261209.1"

	result := call(200, "")
	second, key := result["executionId"].(string), result["liveCheck"].(string)
	if second == first.ExecutionId || key == first.LiveCheck {
		t.Fatalf("recheck reused original identity: %v", result)
	}
	call(409, "already has a fixture recheck")
	status, replay := e.callJSON(t, "POST", "/api/ops/task_reconcile_live_check", registration, e.ownerHeaders())
	if status != 200 || replay["executionId"] != first.ExecutionId || replay["liveCheck"] != first.LiveCheck {
		t.Fatalf("recheck changed original registration receipt: %d %v", status, replay)
	}
	var attempts int
	var retainedReport string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->'report',
		(SELECT count(*) FROM task_delivery_verification WHERE task_id=$2)
		FROM execution WHERE id=$1`, first.ExecutionId, taskID).Scan(&retainedReport, &attempts); err != nil ||
		attempts != 2 || retainedReport != originalRecord {
		t.Fatalf("original records not preserved: %d %q %v", attempts, retainedReport, err)
	}
	checkOutcome := func(want, reason string) {
		t.Helper()
		var detail contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": taskID}, e.ownerHeaders(), &detail)
		if got := detail.Outcome; got == nil || got.State != "delivered" || deref(got.Proof) != want || deref(got.ProofReason) != reason {
			t.Fatalf("registered recheck projection = %s, want proof %q reason %q", jsonBytes(got), want, reason)
		}
	}
	checkOutcome("cannot_be_proven", "Invented fixture missing")
	checkHandout := func(want bool) {
		t.Helper()
		write(t, func(q *Request) error {
			allowed, _, err := taskAutomaticStartPreview(q, second)
			if err == nil && allowed != want {
				t.Fatalf("recheck handout allowed = %v, want %v", allowed, want)
			}
			return err
		})
	}
	version = "1.261206.1"
	checkHandout(false)
	version = "1.261209.1"
	checkHandout(true)
	write(t, func(q *Request) error { return check(q, false) })
	report := func(id, reportKey string) contract.WorkerDoneReply {
		t.Helper()
		agent.agent = "execution:" + id
		got, err := e.app.runOp(agent, "worker_done", jsonBytes(doc{"executionId": id, "outcome": "succeeded",
			"summary": "Invented affirmative observation", "liveCheck": reportKey}), nil)
		if err != nil {
			t.Fatal(err)
		}
		return got.(contract.WorkerDoneReply)
	}
	sql("UPDATE execution SET state='running',started_at=now() WHERE id=$1", second)
	if got := report(first.ExecutionId, key); got.Action != "rejected" || deref(got.Code) != "stale_dispatch" {
		t.Fatalf("earlier execution used the new key: %+v", got)
	}
	sql("UPDATE execution SET data='{}' WHERE id=$1", source)
	if got := report(source, key); got.Action != "rejected" || deref(got.Code) != "invalid_live_check" {
		t.Fatalf("sibling execution used the new key: %+v", got)
	}
	write(t, func(q *Request) error { return check(q, false) })
	if got := report(second, first.LiveCheck); got.Action != "rejected" || deref(got.Code) != "invalid_live_check" {
		t.Fatalf("recheck used the old key: %+v", got)
	}
	if got := report(second, key); got.Action != "accepted" {
		t.Fatalf("admitted recheck report refused: %+v", got)
	}
	write(t, func(q *Request) error { return check(q, false) })
	checkOutcome("cannot_be_proven", "Invented fixture missing")
	sql("UPDATE execution SET state='succeeded',observation='confirmed',started_at=coalesce(started_at,now()),ended_at=now() WHERE id=$1", second)
	write(t, func(q *Request) error { return check(q, true) })
	checkOutcome("proven", "")
	// The verified recheck supersedes the original registered attempt's failure under its own key.
	write(t, func(q *Request) error {
		return guardInstalledSelection(q, taskID, registration["publisherExecutionId"].(string))
	})
	version = "1.261206.1"
	write(t, func(q *Request) error { return check(q, false) })
	version = "1.261209.1"
}
