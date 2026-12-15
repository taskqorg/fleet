package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func reportAsFixtureWorker(t *testing.T, e *testCoordEnv, execution string, body doc) contract.WorkerDoneReply {
	t.Helper()
	q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
	q.agent = "execution:" + execution
	body["executionId"] = execution
	out, err := e.app.runOp(q, "worker_done", jsonBytes(body), nil)
	if err != nil {
		t.Fatal(err)
	}
	return out.(contract.WorkerDoneReply)
}

// The bound receipt must retain the issued key and gap only on its admitted execution.
func TestBoundWorkerDoneLiveCheckGap(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, task, session, run, command = "gap-host", "gap-task", "gap-session", "gap-run", "gap-command"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state) VALUES ($1,'specq','Invented live check','in_progress')`, task)
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,task_id,directed_by) VALUES ($1,'specq',$2,$3)`, session, task, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,project_id,task_id,host_id,started_at,data)
	 VALUES ($1,'agent_run','running','confirmed',$2,'specq',$3,$4,now(),'{}')`, run, session, task, host)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,project_id,kind,status,payload)
	 VALUES ($1,$2,$3,$4,'specq','start','started','{}')`, command, run, session, host)
	key := strings.Repeat("a", 64)
	call := func(request, commandID string, args doc) (int, contract.WorkerDoneReply) {
		t.Helper()
		status, rpc := e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{
			HostId: host, CommandId: commandID, ExecutionId: ptr(run), AgentToolKey: ptr(request),
			Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{"name": "worker_done", "arguments": args}}),
		}, headers)
		var reply contract.WorkerDoneReply
		if status == 200 {
			var result struct{ Content []struct{ Text string } }
			if err := json.Unmarshal(jsonBytes(rpc["result"]), &result); err != nil || len(result.Content) != 1 {
				t.Fatalf("bad tool result %v (%v)", rpc, err)
			}
			if err := json.Unmarshal([]byte(result.Content[0].Text), &reply); err != nil {
				t.Fatal(err)
			}
		}
		return status, reply
	}
	args := doc{"executionId": "invented-other-run", "outcome": "failed", "liveCheck": key,
		"liveCheckGap": "missing_fixture", "summary": "Invented fixture unavailable"}
	if status, reply := call("unadmitted", command, args); status != 200 || deref(reply.Code) != "invalid_live_check" {
		t.Fatalf("ordinary continuation recorded a gap: %d %+v", status, reply)
	}
	lifecycleSQL(t, e, `INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt)
	 VALUES ($1,$2,'specq',$3,now()+interval '1 hour',1),
	        ($4,$2,'specq','invented-other-run',now()+interval '1 hour',1)`, key, task, run, strings.Repeat("b", 64))
	for _, tc := range []struct {
		name   string
		field  string
		value  any
		status int
		code   string
	}{
		{"wrong-key", "liveCheck", strings.Repeat("b", 64), 200, "invalid_live_check"},
		{"missing-key", "liveCheck", nil, 200, "invalid_live_check"},
		{"invalid-gap", "liveCheckGap", "invented", 400, ""},
		{"success-with-gap", "outcome", "succeeded", 200, "invalid_live_check"},
		{"empty-evidence", "summary", " ", 200, "invalid_live_check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := maps.Clone(args)
			if tc.value == nil {
				delete(bad, tc.field)
			} else {
				bad[tc.field] = tc.value
			}
			if status, reply := call(tc.name, command, bad); status != tc.status || deref(reply.Code) != tc.code {
				t.Fatalf("got HTTP %d, report action %s and code %q", status, reply.Action, deref(reply.Code))
			}
		})
	}
	status, reply := call("issued-gap", command, args)
	if status != 200 || reply.Action != "accepted" || reply.ExecutionId != run || reply.Report == nil ||
		deref(reply.Report.LiveCheck) != key || valueOr(reply.Report.LiveCheckGap) != contract.LiveCheckGapMissingFixture {
		t.Fatalf("bound receipt lost the issued pair: %d %+v", status, reply)
	}
	if status, retry := call("issued-gap", command, args); status != 200 || deref(retry.Id) != deref(reply.Id) {
		t.Fatalf("receipt replay changed the report: %d %+v", status, retry)
	}
	var retained contract.WorkerReport
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->'report' FROM execution WHERE id=$1`, run).Scan(&retained); err != nil ||
		deref(retained.LiveCheck) != key || valueOr(retained.LiveCheckGap) != contract.LiveCheckGapMissingFixture {
		t.Fatalf("retained report lost the issued pair: %+v (%v)", retained, err)
	}
}

// Installation and exact-head originals can supply a minor UI result after the
// reviewed publisher is abandoned and a follow-up only observes the merge.
func TestInstalledMinorUIWithMissingFixture(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.opInto(t, "project_create", doc{"id": "fleet", "requestId": "installed-minor-ui", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"},
			"repos": []doc{{"remote": "https://github.com/taskqorg/fleet.git"}}, "integration": doc{"autoAccept": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented delivery fixture."}},
	}}, e.ownerHeaders(), &doc{})
	for _, name := range []string{"exact installed result", "stale head", "no review", "missing original", "rejected",
		"regression", "other key", "unrelated follow-up", "distinct original", "active work", "owner decision", "manual acceptance", "full design"} {
		t.Run(name, func(t *testing.T) {
			const requirement = "Verify the corrected label"
			now := time.Now().UTC().Truncate(time.Second)
			merged := now.Add(-30 * time.Minute)
			task, session, publisher, followup := newID(), newID(), newID(), newID()
			pr := installedRecoveryTestPR(session, merged)
			key := deliveryCheckKey(task, requirement, pr)
			insert := func(sql string, args ...any) { lifecycleSQL(t, e, sql, args...) }
			policy := doc{"visualImpact": "minor-ui", "liveCheck": requirement}
			switch name {
			case "manual acceptance":
				policy["acceptance"] = "human"
			case "full design":
				policy["visualImpact"] = "visual"
			}
			insert(`INSERT INTO task(id,title,project_id,state,wait_reason,directed_by,completion_requirements)
				VALUES($1,'Invented minor UI delivery','fleet','waiting','awaiting result',$2,$3)`, task, testOwnerEmail, jsonBytes(policy))
			insert(`INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,'fleet',$3)`, session, task, testOwnerEmail)
			addRun := func(id, state, observation, problem string, end time.Time, data doc) {
				insert(`INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at,ended_at,problem,data)
					VALUES($1,'agent_run',$2,$3,$4,$5,'fleet',$6,$7::timestamptz-interval '10 seconds',
					CASE WHEN $2::execution_state<>'running' THEN $7 END,nullif($8,''),$9)`,
					id, state, observation, task, session, testOwnerEmail, end, problem, jsonBytes(data))
			}
			addRun(publisher, "failed", "unconfirmed", "unknown:abandoned", merged.Add(-time.Minute), doc{})
			addRun(followup, "succeeded", "confirmed", "", merged.Add(30*time.Second), doc{})
			var originals []string
			for _, file := range []struct{ name, media string }{
				{"ui-before-" + pr.HeadSHA + ".png", "image/png"}, {"ui-after-" + pr.HeadSHA + ".png", "image/png"},
				{"ui-regression-" + pr.HeadSHA + ".md", "text/markdown"},
			} {
				hash := sha256hex([]byte(file.name))
				for _, run := range []string{publisher, followup} {
					id := newID()
					state, content := "stored", hash
					if run == publisher {
						originals = append(originals, id)
						if name == "missing original" && file.media == "text/markdown" {
							state = "failed"
						}
					} else if name == "distinct original" && file.media == "text/markdown" {
						content = sha256hex([]byte("new regression report"))
					}
					insert(`INSERT INTO artifact(id,scope,content_hash,size,media_type,name,execution_id,task_id,project_id,state,required)
						VALUES($1,'prod',$2,8,$3,$4,$5,$6,'fleet',$7,true)`, id, content, file.media, file.name, run, task, state)
				}
			}
			latest := ""
			for attempt := 1; attempt <= 2; attempt++ {
				latest = newID()
				report := doc{"outcome": "failed", "liveCheck": key, "liveCheckGap": "missing_fixture", "summary": "Invented fixture unavailable"}
				if attempt == 2 && name == "regression" {
					report = doc{"outcome": "failed", "summary": "Invented regression"}
				}
				if attempt == 2 && name == "other key" {
					report["liveCheck"] = strings.Repeat("c", 64)
				}
				addRun(latest, "succeeded", "confirmed", "", merged.Add(time.Duration(attempt+1)*time.Minute), doc{"report": report})
				insert(`INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt)
					VALUES($1,$2,'fleet',$3,$4,$5)`, key, task, latest, merged.Add(time.Duration(attempt)*deliveryCheckWindow), attempt)
			}
			if name == "active work" {
				addRun(newID(), "running", "confirmed", "", now, doc{})
			}
			if name == "owner decision" {
				insert(`INSERT INTO question(id,kind,project_id,task_id,text,state,asked_by,addressed_to,data)
					VALUES($1,'operator_decision','fleet',$2,'Approve a scope change?','open','fleet',$3,'{"humanOnly":true,"escalation":"product"}')`,
					newID(), task, testOwnerEmail)
			}
			if name == "rejected" {
				insert(`INSERT INTO question(id,kind,project_id,task_id,execution_id,text,state,answer,answered_at,data)
					VALUES($1,'acceptance','fleet',$2,$3,'Accept the installed result?','answered','rejected',$4,$5)`,
					newID(), task, publisher, now, jsonBytes(questionData{Delivery: &pr}))
			}
			insert(`INSERT INTO task_recovery(task_id,project_id,deadline,turns,execution_id)
				VALUES($1,'fleet',$2,1,$3)`, task, merged, publisher)
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				exact := func(source, state, head string) doc {
					return doc{"sourceExecutionId": source, "commandId": "invented", "baseBranch": "main", "provider": "github",
						"host": "github.com", "kind": "pull_request", "state": state, "branch": pr.Branch, "number": pr.Number, "headSha": head}
				}
				head := pr.HeadSHA
				if name == "stale head" {
					head = strings.Repeat("c", 40)
				}
				extra := auditExtra{ProjectID: ptr("fleet")}
				if err := audit(q, "publishing:"+pr.Repo, "publish_draft", nil, exact(publisher, "OPEN", head), extra); err != nil {
					return err
				}
				if name != "no review" {
					review := exact(publisher, "OPEN", pr.HeadSHA)
					review["repo"], review["taskId"] = pr.Repo, task
					if err := audit(q, "forge:"+pr.Repo, "code-review", nil, review, extra); err != nil {
						return err
					}
				}
				if name != "unrelated follow-up" {
					if err := audit(q, "publishing:"+pr.Repo, "status", nil, exact(followup, "MERGED", pr.HeadSHA), extra); err != nil {
						return err
					}
				}
				row, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				if err := taskRecoveryProblem(q, row, latest, session, "Invented earlier refusal", recoveryRetryRefused); err != nil {
					return err
				}
				return retainTaskDelivery(q, row, pr)
			}); err != nil {
				t.Fatal(err)
			}
			runLifecycleWake(t, e, "task:"+task, time.Now().UTC().Add(time.Second))
			var state string
			var accepted []string
			var gap, verified, decision, refusalClosed bool
			var attempts, runs int
			err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,accepted_artifact_ids,
				EXISTS(SELECT 1 FROM problem WHERE cause=$2 AND data->>'liveCheck'=$3 AND data->>'liveCheckGap'='missing_fixture'),
				EXISTS(SELECT 1 FROM execution WHERE task_id=$1 AND data->'report'->>'liveCheck'=$3 AND data->'report'->>'outcome'='succeeded'),
				EXISTS(SELECT 1 FROM question WHERE task_id=$1 AND state='open' AND kind='operator_decision'),
				EXISTS(SELECT 1 FROM problem WHERE cause=$4 AND state='closed'),
				(SELECT count(*) FROM task_delivery_verification WHERE task_id=$1),
				(SELECT count(*) FROM execution WHERE task_id=$1)
				FROM task WHERE id=$1`, task, deliveryGapCause(task), key, taskRecoveryCause(task, recoveryRetryRefused)).
				Scan(&state, &accepted, &gap, &verified, &decision, &refusalClosed, &attempts, &runs)
			if err != nil {
				t.Fatal(err)
			}
			if name == "exact installed result" {
				if state != "completed" || !gap || decision || !refusalClosed || !slices.Equal(accepted, originals) {
					t.Fatalf("task=%s gap=%t decision=%t refusal closed=%t originals=%v, want %v", state, gap, decision, refusalClosed, accepted, originals)
				}
			} else if name == "manual acceptance" {
				if state != "waiting" || !gap || decision || len(accepted) != 0 {
					t.Fatalf("human result state=%s gap=%t decision=%t accepted=%v", state, gap, decision, accepted)
				}
			} else if state == "completed" || gap || name == "owner decision" && !decision {
				t.Fatalf("task=%s gap=%t decision=%t", state, gap, decision)
			}
			wantRuns := 4
			if name == "active work" {
				wantRuns++
			}
			if verified || attempts != 2 || runs != wantRuns {
				t.Fatalf("verified=%t attempts=%d runs=%d, want %d", verified, attempts, runs, wantRuns)
			}
		})
	}
}

// Closed PR and release history outlive both the worker and the recent PR poll.
// A replay must settle the exact result or leave project duty a next action.
func TestArchivedTaskDeliveryAfterWorkerExit(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "archived-delivery"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos": []doc{{"remote": "https://github.com/taskqorg/fleet.git"}}, "integration": doc{"autoAccept": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Delivery fixture."}},
	}}, e.ownerHeaders(), &doc{})
	rollout := taskDeliveryRollout{coordinator: "1.261203.58", coordinatorHealthy: true, hasHostObservation: true,
		hosts: []taskDeliveryHostProof{{Target: "executor", Version: "1.261203.58"}}}
	merged := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
	published := merged.Add(time.Minute)
	write := func(t *testing.T, fn func(*Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	for i, tc := range []struct {
		name, policy, destination string
		human, liveCheck, covered bool
		tailReport                bool
	}{
		{"automatic", `{"visualImpact":"nonvisual"}`, "", false, false, true, false},
		{"human", `{"acceptance":"human","visualImpact":"nonvisual"}`, "Fleet task and its reviewed Fleet PR", true, false, true, false},
		{"human with succeeded tail report", `{"acceptance":"human","visualImpact":"nonvisual"}`, "PR and retained evidence", true, false, true, true},
		{"human plain PR reportless tail", `{"acceptance":"human","visualImpact":"nonvisual"}`, "The reviewed pull request", true, false, true, false},
		{"human plain PR succeeded tail", `{"acceptance":"human","visualImpact":"nonvisual"}`, "The reviewed pull request", true, false, true, true},
		{"delayed first live check", `{"liveCheck":"Read the installed status"}`, "", false, true, true, false},
		{"missing release target", `{}`, "", false, false, false, false},
		{"explicit PR without a review audit", `{"pullRequest":"taskqorg/fleet#90008"}`, "", false, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			lifecycleSQL(t, e, `UPDATE task SET project_id=$5,state='waiting',wait_reason='awaiting result',
				completion_requirements=$2,result_destination=$3,created_at=$4 WHERE id=$1`,
				id, tc.policy, tc.destination, merged.Add(-time.Hour), project)
			lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
			lifecycleSQL(t, e, "UPDATE execution SET project_id=$3,ended_at=$2 WHERE id=$1", run, merged.Add(-time.Second), project)
			required := newID()
			if tc.human {
				tailData := `{}`
				if tc.tailReport {
					tailData = `{"report":{"outcome":"succeeded"}}`
				}
				lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,project_id,task_id,session_id,ended_at,directed_by,data)
					VALUES ($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6,$7::jsonb)`,
					newID(), project, id, sid, published.Add(time.Minute), testOwnerEmail, tailData)
				lifecycleSQL(t, e, `INSERT INTO artifact (id,scope,content_hash,size,media_type,name,execution_id,task_id,project_id,state,required)
					VALUES ($1,'prod',$2,5,'text/plain','required.txt',$3,$4,$5,'stored',true)`,
					required, sha256hex([]byte("proof")), run, id, project)
			}
			head, merge := fmt.Sprintf("%040x", i+1), fmt.Sprintf("%040x", i+11)
			number := int64(90001 + i)
			tag := fmt.Sprintf("v1.261203.%d", 50+i)
			pull := contract.DeliveryPr{Number: number, HeadSha: head, MergeSha: merge, Release: &tag,
				Merged: merged.Format(time.RFC3339), Url: fmt.Sprintf("https://github.com/taskqorg/fleet/pull/%d", number)}
			write(t, func(q *Request) error {
				if tc.name != "explicit PR without a review audit" {
					if err := audit(q, "forge:"+githubPublicRepo+":"+head, "code-review", nil,
						doc{"repo": githubPublicRepo, "host": "github.com", "taskId": id, "headSha": head,
							"branch": "fleet/" + sid, "sourceExecutionId": run}, auditExtra{ProjectID: ptr(project)}); err != nil {
						return err
					}
				}
				if err := dhPut(q, "delivery-pr", fmt.Sprint(number), pull); err != nil {
					return err
				}
				target := merge
				if !tc.covered {
					target = "unknown"
				}
				return dhPut(q, "delivery-release", tag, contract.DeliveryRelease{Tag: tag, Target: target, Published: published.Format(time.RFC3339)})
			})
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				_, err := q.db().TaskDeliveryProof(q.ctx(), id)
				return err
			}); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("expected no task proof after worker exit, got %v", err)
			}
			prs, err := supplementFleetTaskMerges(e.ctx, e.app, []string{project}, nil, rollout)
			if err != nil {
				t.Fatal(err)
			}
			if err := qualifyFleetTaskDeliveries(e.ctx, e.app, []string{project}, prs, rollout); err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(prs, func(pr deliveryMergedPR) bool { return pr.Number == number && pr.Delivered == tc.covered }) {
				t.Fatalf("history did not produce a qualified candidate: %+v", prs)
			}
			write(t, func(q *Request) error {
				snapshot := snapshotOf(deliveryState{repos: map[string]*deliveryRepo{
					githubPublicRepo: {projects: []string{project}, delivered: prs},
				}})
				return q.db().DeliverySnapshotPut(q.ctx(), jsonBytes(snapshot))
			})
			settleStartupTasks(e.ctx, e.app)
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				proof, err := q.db().TaskDeliveryProof(q.ctx(), id)
				if err != nil {
					return err
				}
				pr, err := retainedDelivery(proof)
				if err != nil || pr.Delivered != tc.covered || pr.HeadSHA != head || pr.MergeSHA != merge {
					t.Fatalf("retained delivery = %+v, %v", pr, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if tc.liveCheck {
				lifecycleSQL(t, e, "UPDATE task_delivery_result SET stage_since=$2 WHERE task_id=$1", id, published)
			}
			runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
			var task contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": id}, e.ownerHeaders(), &task)
			switch {
			case !tc.covered:
				assertTaskRecoveryProblem(t, e, id, "delivery", "could not verify delivery")
			case tc.liveCheck:
				var attempt string
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT execution_id FROM task_delivery_verification
					WHERE task_id=$1 AND deadline>now()`, id).Scan(&attempt)
				if err != nil || attempt == run || task.NextAction == nil || task.NextAction.Kind != contract.TaskNextActionKindRun {
					t.Fatalf("first check did not start after a stale observation: %q, %v, %+v", attempt, err, task.NextAction)
				}
			case tc.human:
				if task.State != "waiting" || task.DeliveredResult == nil || task.NextAction != nil {
					t.Fatalf("verified human result missing from Delivered: %+v", task.DeliveredResult)
				}
				first := task.DeliveredResult.ResultId
				settleStartupTasks(e.ctx, e.app)
				runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
				e.opInto(t, "task_get", doc{"taskId": id}, e.ownerHeaders(), &task)
				if offer := task.DeliveredResult; offer == nil || offer.ResultId != first ||
					deref(offer.ExecutionId) != run || !slices.Contains(offer.ArtifactIds, required) {
					t.Fatalf("replay changed the publisher or original: %+v", offer)
				}
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					row, err := taskLoad(q, id)
					if err != nil {
						return err
					}
					for _, pr := range prs {
						if pr.Number == number {
							pr.Delivered, pr.Stage = false, "installing"
							pr.ObservedOn = []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261203.49"}}
							return retainTaskDelivery(q, row, pr)
						}
					}
					return fmt.Errorf("missing qualified PR %d", number)
				}); err != nil {
					t.Fatal(err)
				}
				runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
				assertTaskRecoveryProblem(t, e, id, "delivery", "observed rollout no longer meets")
			default:
				if task.State != "completed" || deref(task.AcceptedBy) != deliveryActor {
					t.Fatalf("verified automatic result was not completed: %s %+v", task.State, task.NextAction)
				}
			}
		})
	}
}

// Replay stale forge observations before the replacement's archived merge and installation arrive.
func TestDeliveryObserverFollowsReplacementPublication(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	task, firstSession, firstRun, secondSession, secondRun := newID(), newID(), newID(), newID(), newID()
	merged := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by,created_at)
		VALUES ($1,'Invented replacement delivery',$2,'waiting','awaiting result',$3,$4)`,
		task, project, testOwnerEmail, merged.Add(-time.Hour))
	for _, worker := range [][2]string{{firstSession, firstRun}, {secondSession, secondRun}} {
		lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by) VALUES ($1,$2,$3,$4)`,
			worker[0], task, project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,task_id,project_id,directed_by,ended_at,data)
			VALUES ($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6,'{"report":{"outcome":"succeeded"}}')`,
			worker[1], worker[0], task, project, testOwnerEmail, merged.Add(2*time.Minute))
	}
	current := installedRecoveryTestPR(secondSession, merged)
	current.Branch = "fleet/" + contract.WorkspaceSession(secondSession, "invented-workspace")
	old := deliveryMergedPR{Repo: current.Repo, Number: 41, URL: "https://github.com/taskqorg/fleet/pull/41",
		HeadSHA: strings.Repeat("c", 40), Branch: "fleet/" + firstSession, Stage: "pr_open"}
	stale := deliveryMergedPR{Repo: current.Repo, Number: current.Number, URL: current.URL,
		HeadSHA: strings.Repeat("d", 40), Branch: current.Branch, Stage: "pr_open"}
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	write(func(q *Request) error {
		publish := func(action, source string, pr deliveryMergedPR, observed time.Time, problem *string) error {
			return audit(q, "publishing:"+pr.Repo, action, nil, contract.PublishingHostRecord{
				ProjectId: &project, SourceExecutionId: &source, Repo: pr.Repo, Host: "github.com", Provider: "github",
				Number: pr.Number, Branch: pr.Branch, HeadSha: pr.HeadSHA, Url: pr.URL, State: "OPEN", Error: problem,
				Result: jsonBytes(doc{"observedAt": observed}),
			}, auditExtra{ProjectID: &project})
		}
		previous := merged.Add(-3 * time.Minute)
		return errors.Join(publish("publish_draft", firstRun, old, previous, nil),
			publish("publish_draft", secondRun, stale, merged.Add(-2*time.Minute), nil),
			publish("republish_draft", secondRun, current, merged.Add(-time.Minute), nil),
			publish("publish_draft", firstRun, old, previous, nil), // Redelivered after the replacement.
			publish("republish_draft", firstRun, old, merged, ptr("Invented publication failure")))
	})
	observe := func(prs ...deliveryMergedPR) {
		write(func(q *Request) error {
			return observeTaskDeliveries(q, map[string]*deliveryRepo{
				githubPublicRepo: {projects: []string{project}, delivered: prs},
			})
		})
	}
	for _, pr := range []deliveryMergedPR{old, stale} {
		observe(pr)
		var recorded bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS(SELECT 1 FROM task_delivery_result WHERE task_id=$1)`,
			task).Scan(&recorded); err != nil || recorded {
			t.Fatalf("superseded PR %d head %s recorded a task observation: %t (%v)", pr.Number, pr.HeadSHA, recorded, err)
		}
	}
	write(func(q *Request) error {
		return errors.Join(
			dhPut(q, "delivery-pr", fmt.Sprint(current.Number), contract.DeliveryPr{
				Number: current.Number, HeadSha: current.HeadSHA, MergeSha: current.MergeSHA, Release: &current.Release,
				Merged: current.MergedAt, Url: current.URL,
			}),
			dhPut(q, "delivery-release", current.Release, contract.DeliveryRelease{
				Tag: current.Release, Target: current.MergeSHA, Published: current.DeliveredAt,
			}),
		)
	})
	rollout := taskDeliveryRollout{coordinator: "1.261207.1", coordinatorHealthy: true, hasHostObservation: true}
	prs, err := supplementFleetTaskMerges(e.ctx, e.app, []string{project}, nil, rollout)
	if err != nil {
		t.Fatal(err)
	}
	if err := qualifyFleetTaskDeliveries(e.ctx, e.app, []string{project}, prs, rollout); err != nil {
		t.Fatal(err)
	}
	observe(append(prs, old)...)
	runLifecycleWake(t, e, "task:"+task, time.Now().UTC().Add(time.Second))
	var state, head, number string
	err = e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state,p.proof->>'headSha',p.proof->>'number'
		FROM task t JOIN task_delivery_result p ON p.task_id=t.id WHERE t.id=$1 AND p.proof->>'stage'='installed'`,
		task).Scan(&state, &head, &number)
	if err != nil || state != "completed" || head != current.HeadSHA || number != fmt.Sprint(current.Number) {
		t.Fatalf("replacement delivery: state=%s, head=%s, PR=%s (%v)", state, head, number, err)
	}
}

// A review replan retires the task's published request and the next writer opens a new one on its own
// session branch. The retired request must not stay the task's current publication, whatever its last
// stage, or the observer never links the new request (T-CBZ-169: !213 pr_failed, then !217 unlinked).
func TestDeliveryObserverLinksWriterAfterReplanRetirement(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	now := time.Now().UTC().Truncate(time.Second)
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	for i, tc := range []struct {
		name               string
		retired, published bool
		want               int64
	}{
		{name: "retired failed request, new request unrecorded", retired: true, want: 143},
		{name: "unretired publication stays current", want: 141},
		{name: "retired request, new request recorded", retired: true, published: true, want: 143},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := int64(i * 1000)
			task, firstSession, firstRun, secondSession, secondRun := newID(), newID(), newID(), newID(), newID()
			lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by,created_at)
				VALUES ($1,'Invented replanned delivery',$2,'waiting','awaiting delivery proof (project delivery observer)',$3,$4)`,
				task, project, testOwnerEmail, now.Add(-4*time.Hour))
			for _, worker := range [][2]string{{firstSession, firstRun}, {secondSession, secondRun}} {
				lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by) VALUES ($1,$2,$3,$4)`,
					worker[0], task, project, testOwnerEmail)
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,task_id,project_id,directed_by,ended_at,data)
					VALUES ($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6,'{"report":{"outcome":"succeeded"}}')`,
					worker[1], worker[0], task, project, testOwnerEmail, now.Add(-30*time.Minute))
			}
			old := deliveryMergedPR{Repo: githubPublicRepo, Number: base + 141,
				URL:     fmt.Sprintf("https://github.com/taskqorg/fleet/pull/%d", base+141),
				HeadSHA: strings.Repeat("c", 40), Branch: "fleet/" + firstSession, Stage: "pr_failed"}
			next := deliveryMergedPR{Repo: githubPublicRepo, Number: base + 143,
				URL:     fmt.Sprintf("https://github.com/taskqorg/fleet/pull/%d", base+143),
				HeadSHA: strings.Repeat("e", 40), Branch: "fleet/" + secondSession, Stage: "pr_open"}
			write(func(q *Request) error {
				publish := func(action, source string, pr deliveryMergedPR, observed time.Time) error {
					return audit(q, "publishing:"+pr.Repo, action, nil, contract.PublishingHostRecord{
						ProjectId: &project, SourceExecutionId: &source, Repo: pr.Repo, Host: "github.com", Provider: "github",
						Number: pr.Number, Branch: pr.Branch, HeadSha: pr.HeadSHA, Url: pr.URL, State: "OPEN",
						Result: jsonBytes(doc{"observedAt": observed}),
					}, auditExtra{ProjectID: &project})
				}
				err := errors.Join(publish("publish_draft", firstRun, old, now.Add(-3*time.Hour)),
					publish("republish_draft", firstRun, old, now.Add(-2*time.Hour)))
				if tc.published {
					err = errors.Join(err, publish("publish_draft", secondRun, next, now.Add(-20*time.Minute)))
				}
				return err
			})
			if tc.retired {
				lifecycleSQL(t, e, `INSERT INTO forge_retirement(id, project_id, request_id, provider, forge_host, repo, repo_id,
					provider_repository_id, request_number, source_ref, base_ref, branch_prefix, expected_head_sha, directed_by,
					keep_branch, closing_comment, state, closed_at, closed_by)
					VALUES ($1, $2, $1, 'github', 'github.com', $3, 'main', $4::bigint, $5, $6, 'main', 'fleet', $7, $8,
					true, 'Closed after review replan; the branch is retained.', 'done', $9, 'invented-bot')`,
					"review-convergence:close:replan:"+newID(), project, old.Repo, time.Now().UnixNano(), old.Number,
					old.Branch, old.HeadSHA, testOwnerEmail, now.Add(-time.Hour).Format(time.RFC3339Nano))
			}
			lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES ($1,$2,$3,'invented-key')`,
				task, project, jsonBytes(deliverySnapPR{deliveryMergedPR: old}))
			write(func(q *Request) error {
				return observeTaskDeliveries(q, map[string]*deliveryRepo{
					githubPublicRepo: {projects: []string{project}, delivered: []deliveryMergedPR{next}},
				})
			})
			var number, stage string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT proof->>'number',proof->>'stage' FROM task_delivery_result WHERE task_id=$1`,
				task).Scan(&number, &stage); err != nil {
				t.Fatal(err)
			}
			if want := fmt.Sprint(base + tc.want); number != want {
				t.Fatalf("delivery proof names request %s (stage %s), want %s", number, stage, want)
			}
		})
	}
}

// Requirement: verified delivery completes eligible results without creating a question or PilotQ card.
// Human policy, required live evidence, earlier offers and prior rejections still control acceptance.
func TestDeliveredTaskAcceptance(t *testing.T) {
	e := openTestCoordinator(t, false)
	headers := e.ownerHeaders()
	exec := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	const chat int64 = 918369 // invented
	exec(t, `INSERT INTO telegram_person(email,telegram_user_id,language) VALUES ($1,$2,'en')`, testOwnerEmail, chat)
	exec(t, `INSERT INTO telegram_room(id,chat_id,kind) VALUES ($1,$2,'private')`, telegramRoomID(chat, 0), chat)
	e.opInto(t, "person_settings_set", doc{"telegramNotify": doc{"acceptance": "instant"}}, headers, &contract.PersonSettings{})
	for id, auto := range map[string]any{"delivery-auto": nil, "delivery-manual": false} {
		var created map[string]any
		e.opInto(t, "project_create", map[string]any{"id": id, "requestId": id, "content": map[string]any{
			"settings": map[string]any{"id": id, "name": id, "contextFiles": []string{"rules.md"}, "repos": []map[string]string{{"remote": "https://github.com/taskqorg/fleet.git"}}, "integration": map[string]any{
				"mode": "pr", "autoMerge": true, "autoAccept": auto,
			}},
			"contextFiles": []map[string]string{{"path": "rules.md", "text": "Delivery fixture."}},
		}}, headers, &created)
	}

	landedAt := time.Now().UTC().Truncate(time.Second)
	for i, tc := range []struct {
		name, requirements                                                                                                        string
		gapRecovery                                                                                                               string
		projectManual, forgeLinked, liveCheck, failedCheck, rejected, missingReport, existingOffer, queuedRecovery, earlierReport bool
		humanOffer, settledWake, changedSelection, invalidPolicy                                                                  bool
		displacedCheck                                                                                                            bool
	}{
		{name: "worker report", requirements: "{}"},
		{name: "forge-linked worker report", requirements: "{}", forgeLinked: true},
		{name: "post-delivery verification", requirements: "{}", liveCheck: true},
		{name: "failed post-install verification", requirements: "{}", liveCheck: true, failedCheck: true},
		{name: "exhausted fixture gap after retry refusal", requirements: "{}", gapRecovery: recoveryRetryRefused},
		{name: "exhausted fixture gap after generated recovery decision", requirements: "{}", gapRecovery: "wake_failed"},
		{name: "idle retry after exhausted fixture gap without successful result", requirements: "{}", gapRecovery: "delivery", missingReport: true},
		{name: "idle retry after a newer turn displaces the keyed check", requirements: "{}", gapRecovery: "delivery", missingReport: true, displacedCheck: true},
		{name: "idle retry after exhausted check with malformed acceptance policy", requirements: `{"autoAccept":"invalid"}`, gapRecovery: "delivery", missingReport: true},
		{name: "regression after a fixture gap and retry refusal", requirements: "{}", gapRecovery: recoveryRetryRefused, failedCheck: true},
		{name: "project opt-out", requirements: "{}", projectManual: true, humanOffer: true},
		{name: "human required", requirements: `{"acceptance":"human"}`, humanOffer: true},
		{name: "explicit human acceptance", requirements: `{"acceptance":"human"}`, missingReport: true, humanOffer: true},
		{name: "human required with malformed unrelated metadata", requirements: `{"acceptance":"human","branch":[]}`, invalidPolicy: true},

		{name: "prior rejection", requirements: "{}", rejected: true},
		{name: "verified delivery without work report", requirements: "{}", missingReport: true},
		{name: "nonvisual delivery without work report", requirements: `{"visualImpact":"nonvisual"}`, missingReport: true},
		{name: "reconcile retained nonvisual delivery after startup", requirements: `{"visualImpact":"nonvisual"}`, missingReport: true, settledWake: true},
		{name: "startup preserves new delivery selection", requirements: `{"visualImpact":"nonvisual"}`, missingReport: true, settledWake: true, changedSelection: true},
		{name: "nonvisual delivery still requires human acceptance", requirements: `{"visualImpact":"nonvisual","acceptance":"human"}`, missingReport: true, humanOffer: true},
		{name: "delivery supersedes unhanded recovery", requirements: "{}", missingReport: true, queuedRecovery: true},
		{name: "existing offer without work report", requirements: "{}", missingReport: true, existingOffer: true},
		{name: "manual delivery without work report", requirements: `{"autoAccept":false}`, missingReport: true, humanOffer: true},
		{name: "task requires live check before manual offer", requirements: `{"autoAccept":false}`, missingReport: true, liveCheck: true, humanOffer: true},
		{name: "reportless wrapper cannot supersede verified earlier report", requirements: `{"visualImpact":"nonvisual","verificationEvidence":true}`, liveCheck: true, earlierReport: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := "delivery-auto"
			if tc.projectManual {
				project = "delivery-manual"
			}
			pr := deliveryMergedPR{Repo: "taskqorg/fleet", Number: int64(i + 1), Delivered: true, Stage: "installed",
				HeadSHA: strings.Repeat("a", 40), MergeSHA: strings.Repeat("b", 40),
				ReleaseCovered: true, ReleaseTarget: strings.Repeat("b", 40), InstalledOn: []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261127.50"}},
				MergedAt: landedAt.Add(-time.Minute).Format(time.RFC3339), DeliveredAt: landedAt.Format(time.RFC3339)}
			pr.URL = fmt.Sprintf("https://github.com/%s/pull/%d", pr.Repo, pr.Number)
			id, expected := fmt.Sprintf("delivery-task-%d", i), "Deliver the task."
			if tc.liveCheck || tc.gapRecovery != "" {
				expected += "\nLanding: wait — live check: verify on production."
			}
			destination := pr.URL
			if tc.forgeLinked || tc.queuedRecovery {
				destination = ""
			}
			exec(t, `INSERT INTO task (id,project_id,title,state,expected_outcome,completion_requirements,result_destination)
				VALUES ($1,$2,$3,'in_progress',$4,$5,$6)`, id, project, tc.name, expected, tc.requirements, destination)
			sid := "session-" + id
			exec(t, `INSERT INTO session (id,project_id,task_id,directed_by) VALUES ($1,$2,$3,$4)`, sid, project, id, testOwnerEmail)
			if tc.forgeLinked {
				pr.Branch = "fleet/" + sid
				if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
					return audit(q, "forge:"+pr.Branch, "code-review", nil,
						doc{"taskId": id, "repo": pr.Repo, "branch": pr.Branch, "headSha": pr.HeadSHA}, auditExtra{ProjectID: &project})
				}); err != nil {
					t.Fatal(err)
				}
			}
			report := func(eid string, end time.Time, reportOutcome string, liveKey string) {
				t.Helper()
				exec(t, `INSERT INTO execution (id,kind,state,observation,project_id,task_id,session_id,ended_at,data,directed_by)
					VALUES ($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,jsonb_build_object('finishedAt',$6::bigint),$7)`, eid, project, id, sid, end, end.UnixMilli(), testOwnerEmail)
				if reportOutcome == "" {
					if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
						_, err := settleIdleTask(q, id)
						return err
					}); err != nil {
						t.Fatal(err)
					}
					return
				}
				body := doc{"outcome": reportOutcome, "summary": "Confirmed task result"}
				if liveKey != "" {
					body["liveCheck"] = liveKey
				}
				reply := reportAsFixtureWorker(t, e, eid, body)
				if reply.Action != "accepted" {
					t.Fatalf("worker_done: %+v", reply)
				}
			}
			get := func() contract.TaskDetail {
				t.Helper()
				var task contract.TaskDetail
				e.opInto(t, "task_get", map[string]any{"taskId": id}, headers, &task)
				return task
			}
			offer := func() *contract.TaskDeliveredResult {
				t.Helper()
				var task contract.TaskDetail
				e.opInto(t, "task_request_acceptance", doc{"taskId": id, "text": "Review my result"}, headers, &task)
				if task.DeliveredResult == nil {
					t.Fatal("explicit selection is unavailable on the task")
				}
				return task.DeliveredResult
			}
			open := func() *contract.TaskDeliveredResult {
				t.Helper()
				task := get()
				if task.State != "waiting" || deref(task.WaitReason) != deliveredResult || task.DeliveredResult == nil {
					t.Fatalf("task state = %s (%s), want the delivered result", task.State, deref(task.WaitReason))
				}
				return task.DeliveredResult
			}

			retain := func(pr deliveryMergedPR) {
				t.Helper()
				if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
					return deliverySave(q, deliveryState{repos: map[string]*deliveryRepo{
						pr.Repo: {projects: []string{project}, delivered: []deliveryMergedPR{pr}},
					}})
				}); err != nil {
					t.Fatal(err)
				}
			}
			questionCount := func() int {
				t.Helper()
				var count int
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM question WHERE task_id=$1 AND kind='acceptance' AND state='open'", id).Scan(&count); err != nil {
					t.Fatal(err)
				}
				return count
			}
			assertPilotQCards := func(want int) {
				t.Helper()
				if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
					return telegramPrivateDecisions(q, time.Now())
				}); err != nil {
					t.Fatal(err)
				}
				var count int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM telegram_outbox o JOIN question q ON o.id='qp:'||q.id
					WHERE q.task_id=$1 AND q.kind='acceptance' AND o.chat_id=$2`, id, chat).Scan(&count); err != nil || count != want {
					t.Fatalf("PilotQ acceptance cards = %d, want %d, err = %v", count, want, err)
				}
			}
			outcome := "succeeded"
			if tc.missingReport {
				outcome = ""
			}
			report("run-"+id, landedAt.Add(-time.Second), outcome, "")
			var retainedArtifact string
			if tc.forgeLinked || tc.gapRecovery != "" {
				retainedArtifact = newID()
				exec(t, `INSERT INTO artifact(id,scope,content_hash,size,media_type,name,execution_id,task_id,project_id,state,required)
					VALUES($1,'prod',$2,5,'text/plain','verification.txt',$3,$4,$5,'stored',$6)`,
					retainedArtifact, sha256hex([]byte("proof")), "run-"+id, id, project, tc.gapRecovery != "")
			}
			var original *contract.TaskDeliveredResult
			assertPilotQCards(0)
			if count := questionCount(); count != 0 {
				t.Fatalf("worker report opened %d acceptance questions before delivery", count)
			}
			if tc.projectManual && deref(get().WaitReason) != awaitingDeliveryProof {
				t.Fatal("manual acceptance must wait for delivery proof")
			}
			if tc.existingOffer || tc.rejected {
				retain(pr)
				original = offer()
			}
			if tc.rejected {
				e.opInto(t, "task_reopen", doc{"taskId": id, "resultId": original.ResultId}, e.ownerHeaders(), &contract.TaskDetail{})
			}
			if tc.liveCheck {
				// Generic success after the delivery timestamp cannot satisfy a named live check.
				report("generic-"+id, landedAt.Add(time.Second), "succeeded", "")
				if questionCount() != 0 {
					t.Fatal("generic work report opened an acceptance offer before live verification")
				}
			}
			var automaticExecution string
			if tc.queuedRecovery {
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, id) }); err != nil {
					t.Fatal(err)
				}
				runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT execution_id FROM task_recovery WHERE task_id=$1", id).Scan(&automaticExecution); err != nil {
					t.Fatal(err)
				}
				exec(t, `UPDATE task SET result_destination=$2 WHERE id=$1`, id, pr.URL)
			}
			unknown := pr
			unknown.Delivered, unknown.ReleaseCovered, unknown.InstalledOn = false, false, nil
			if tc.name == "worker report" {
				installing := unknown
				installing.Stage = "installing"
				retain(installing)
				runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
				assertPilotQCards(0)
				if task := get(); task.State == "completed" || questionCount() != 0 {
					t.Fatalf("unverified install moved task to %s with %d open questions", task.State, questionCount())
				}
			}
			retain(pr)
			retain(unknown) // An observer gap cannot revoke the prior exact installation.
			if tc.liveCheck {
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					_, err := settleTask(q, id, "")
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if got := get(); deref(got.WaitReason) != awaitingLiveCheckProof || questionCount() != 0 {
					t.Fatalf("awaiting live proof: wait=%q questions=%d", deref(got.WaitReason), questionCount())
				}
			}
			if tc.settledWake {
				// The previous coordinator retained proof and finished the wake in recovery.
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					task, err := taskLoad(q, id)
					if err != nil {
						return err
					}
					return deliveredTaskDecision(q, task, nil, "The agent process finished without a successful work report.")
				}); err != nil {
					t.Fatal(err)
				}
				exec(t, `UPDATE task_wake SET disposition='delivery requires recovery' WHERE id=$1`, "task:"+id)
				retain(pr)
				if tc.changedSelection {
					exec(t, `UPDATE task SET result_destination=$2 WHERE id=$1`, id, "https://github.com/taskqorg/fleet/pull/999")
				}
				settleStartupTasks(e.ctx, e.app)
			}
			var earlierArtifact, legacyDecision string
			if tc.gapRecovery != "" {
				var key string
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT verification_key FROM task_delivery_result WHERE task_id=$1", id).
					Scan(&key); err != nil || key == "" {
					t.Fatalf("missing retained verification key: %q (%v)", key, err)
				}
				latest := ""
				attemptCount := 2
				if tc.displacedCheck {
					attemptCount = 1
				}
				for attempt := 1; attempt <= attemptCount; attempt++ {
					latest = fmt.Sprintf("check-%d-%s", attempt, id)
					workReport := doc{"outcome": "failed", "liveCheck": key, "liveCheckGap": "missing_fixture", "summary": "Invented fixture unavailable"}
					if tc.failedCheck && attempt == 2 {
						workReport = doc{"outcome": "failed", "summary": "Invented regression"}
					}
					exec(t, `INSERT INTO execution (id,kind,state,observation,project_id,task_id,session_id,ended_at,data,directed_by)
						VALUES ($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6,$7)`,
						latest, project, id, sid, landedAt.Add(time.Duration(attempt)*time.Second), jsonBytes(doc{"report": workReport}), testOwnerEmail)
					exec(t, `INSERT INTO task_delivery_verification (verification_key,task_id,project_id,execution_id,deadline,attempt)
						VALUES ($1,$2,$3,$4,$5,$6)`, key, id, project, latest, landedAt.Add(time.Duration(attempt)*deliveryCheckWindow), attempt)
				}
				reconcileAt := landedAt.Add(2 * deliveryCheckWindow)
				if tc.displacedCheck {
					latest = "newer-" + id
					report(latest, landedAt.Add(2*time.Second), "failed", "")
					reconcileAt = time.Now().Add(time.Second)
				}
				const reason = "Invented prior recovery refusal"
				if !tc.missingReport {
					if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
						task, err := taskLoad(q, id)
						if err != nil {
							return err
						}
						if tc.gapRecovery == recoveryRetryRefused {
							return taskRecoveryProblem(q, task, latest, sid, reason, tc.gapRecovery)
						}
						ask := legacyDeliveryQuestion(task, reason)
						ask.Data = jsonBytes(questionData{Idle: true, TaskRecovery: tc.gapRecovery})
						legacyDecision, err = askQuestionAs(q, ask)
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				runLifecycleWake(t, e, "task:"+id, reconcileAt)
				task := get()
				if tc.missingReport {
					if task.State == "completed" {
						t.Fatal("a fixture gap cannot replace a successful work result")
					}
					deliveryProblem := assertTaskRecoveryProblem(t, e, id, "delivery", "without an affirmative live check")
					const idleReason = "Invented idle alert for the exhausted live check"
					if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
						row, err := taskLoad(q, id)
						if err != nil {
							return err
						}
						return taskRecoveryProblem(q, row, latest, sid, idleReason, "stalled")
					}); err != nil {
						t.Fatal(err)
					}
					problem := assertTaskRecoveryProblem(t, e, id, "stalled", idleReason)
					var preview contract.ProblemGetReply
					e.opInto(t, "problem_get", doc{"id": problem}, headers, &preview)
					if preview.Recovery == nil || preview.Recovery.State != "current" {
						t.Fatalf("missing idle recovery preview: %+v", preview.Recovery)
					}
					var retry contract.ProblemRecoveryAction
					for _, action := range preview.Recovery.Actions {
						if action.Action == "retry" {
							retry = action
						}
					}
					status, payload := e.callJSON(t, "POST", "/api/ops/problem_recover",
						doc{"id": problem, "action": "retry", "reason": idleReason}, headers)
					const blocked = "The required delivery live check exhausted its verification budget."
					refusal := blocked
					if tc.displacedCheck {
						refusal = "The latest worker turn is outside the required delivery live check."
					}
					if retry.Status != "blocked" || deref(retry.Reason) != refusal || status != 409 || payload["message"] != refusal {
						t.Fatalf("exhausted check retry: preview %+v, apply %d (%v)", retry, status, payload["message"])
					}
					if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
						task, err := taskLoad(q, id)
						if err != nil {
							return err
						}
						run, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id})
						if err != nil {
							return err
						}
						_, err = taskResultRetryReady(q, task, run, "run_failed", "")
						if got := stallRetryRefusal(err); got != refusal {
							return fmt.Errorf("stall retry refusal = %q, want %q (error %v)", got, refusal, err)
						}
						for _, summary := range []string{"Worker failed.", "  "} {
							reason := strings.TrimSpace(summary + " Automatic retry refused: " + refusal)
							card := workStallCardText(workStallEvidence{Reason: reason}, task, "en")
							if !strings.Contains(card, refusal) {
								return fmt.Errorf("owner card omitted the stall retry refusal for summary %q: %s", summary, card)
							}
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					var runs, attempts int
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
						(SELECT count(*) FROM execution WHERE task_id=$1),
						(SELECT count(*) FROM task_delivery_verification WHERE task_id=$1 AND verification_key=$2)`,
						id, key).Scan(&runs, &attempts); err != nil || runs != 3 || attempts != attemptCount {
						t.Fatalf("refused retry changed admitted work: runs=%d, attempts=%d, err=%v", runs, attempts, err)
					}
					if !tc.displacedCheck {
						var delivery contract.ProblemGetReply
						e.opInto(t, "problem_get", doc{"id": deliveryProblem}, headers, &delivery)
						// The exhausted budget blocks ordinary retry, not an explicit operator check of the exact delivery.
						var retry contract.ProblemRecoveryAction
						for _, action := range delivery.Recovery.Actions {
							if action.Action == "retry" {
								retry = action
							}
						}
						if retry.Status != "eligible" {
							t.Fatalf("operator retry from the delivery Problem: %+v", retry)
						}
						var reply contract.ProblemRecoverReply
						e.opInto(t, "problem_recover", doc{"id": deliveryProblem, "action": "retry", "reason": "Late scheduled proof"}, headers, &reply)
						if reply.ExecutionId == nil {
							t.Fatalf("operator retry admitted no execution: %+v", reply)
						}
						var carried bool
						if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS(SELECT 1 FROM message WHERE execution_id=$1 AND position($2 IN text)>0)`,
							*reply.ExecutionId, key).Scan(&carried); err != nil || !carried {
							t.Fatalf("operator retry did not carry the exact check key: %v (%v)", carried, err)
						}
						// A late affirmative report for the exact key verifies the delivery after the retry window.
						exec(t, `UPDATE execution SET state='running',observation='confirmed',started_at=$2 WHERE id=$1`,
							*reply.ExecutionId, landedAt.Add(3*deliveryCheckWindow-time.Second))
						accepted := reportAsFixtureWorker(t, e, *reply.ExecutionId, doc{"outcome": "succeeded", "liveCheck": key, "summary": "Invented late scheduled proof"})
						if accepted.Action != "accepted" {
							t.Fatalf("worker_done rejected the late keyed report: %+v", accepted)
						}
						exec(t, `UPDATE execution SET state='succeeded',ended_at=$2 WHERE id=$1`,
							*reply.ExecutionId, landedAt.Add(3*deliveryCheckWindow))
						var verified bool
						if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
							task, err := taskLoad(q, id)
							if err != nil {
								return err
							}
							proof, err := q.db().TaskDeliveryProof(q.ctx(), id)
							if err != nil {
								return err
							}
							pr, err := scopedRetainedDelivery(q, proof)
							if err != nil {
								return err
							}
							requirement, err := taskLiveCheck(task)
							if err != nil {
								return err
							}
							verified, err = taskDeliveryVerified(q, task, requirement, pr)
							return err
						}); err != nil || !verified {
							t.Fatalf("late affirmative report did not verify the delivery: %v (%v)", verified, err)
						}
					}
					return
				}
				if tc.failedCheck {
					if task.State == "completed" {
						t.Fatal("a confirmed regression completed as a verification gap")
					}
					assertTaskRecoveryProblem(t, e, id, tc.gapRecovery, reason)
					return
				}
				if task.State != "completed" || deref(task.AcceptedBy) != deliveryActor {
					t.Fatalf("exhausted fixture gap stayed %s (%s)", task.State, deref(task.WaitReason))
				}
				if !slices.Contains(task.AcceptedArtifactIds, retainedArtifact) {
					t.Fatal("the delivered result lost its required original")
				}
				var runs, attempts int
				var gap, refusal, verified, openDecision bool
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
					(SELECT count(*) FROM execution WHERE task_id=$1),
					(SELECT count(*) FROM task_delivery_verification WHERE task_id=$1 AND verification_key=$3),
					EXISTS(SELECT 1 FROM problem WHERE cause=$2 AND data->>'liveCheck'=$3 AND data->>'liveCheckGap'='missing_fixture'),
					EXISTS(SELECT 1 FROM problem WHERE cause=$4 AND state='closed' AND text LIKE $5),
					EXISTS(SELECT 1 FROM execution WHERE task_id=$1 AND data->'report'->>'liveCheck'=$3 AND data->'report'->>'outcome'='succeeded'),
					EXISTS(SELECT 1 FROM question WHERE id=$6 AND state='open')`,
					id, deliveryGapCause(id), key, taskRecoveryCause(id, tc.gapRecovery), "%"+reason+"%", legacyDecision).
					Scan(&runs, &attempts, &gap, &refusal, &verified, &openDecision); err != nil ||
					runs != 3 || attempts != 2 || !gap || !refusal || verified || openDecision {
					t.Fatalf("settlement records: runs=%d, attempts=%d, gap=%t, closed refusal=%t, verified=%t, open decision=%t, err=%v",
						runs, attempts, gap, refusal, verified, openDecision, err)
				}
				assertPilotQCards(0)
				return
			}
			if tc.liveCheck {
				var proof db.TaskDeliveryResult
				if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) {
					proof, err = q.db().TaskDeliveryProof(q.ctx(), id)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if tc.failedCheck {
					checkRun := "check-" + id
					report(checkRun, landedAt.Add(2*time.Second), "failed", "")
					exec(t, `INSERT INTO task_delivery_verification (verification_key,task_id,project_id,execution_id,deadline)
						VALUES ($1,$2,$3,$4,now())`, proof.VerificationKey, id, project, checkRun)
					runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
					assertPilotQCards(0)
					if task := get(); task.State == "completed" || questionCount() != 0 {
						t.Fatalf("failed live check moved task to %s with %d open questions", task.State, questionCount())
					}
					assertTaskRecoveryProblem(t, e, id, "delivery", "without an affirmative live check")
					return
				}
				// Use the exact retained target. A later watch turn may end without a report.
				report("verified-"+id, landedAt.Add(2*time.Second), "succeeded", proof.VerificationKey)
				if tc.earlierReport {
					earlierArtifact = newID()
					exec(t, `INSERT INTO artifact(id,scope,content_hash,size,media_type,name,execution_id,task_id,project_id,state)
						VALUES($1,'prod',$2,5,'text/plain','verification.txt',$3,$4,$5,'stored')`,
						earlierArtifact, sha256hex([]byte("proof")), "verified-"+id, id, project)
				}
				report("watch-"+id, landedAt.Add(3*time.Second), "", "")
			}
			if tc.earlierReport {
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					task, err := taskLoad(q, id)
					if err != nil {
						return err
					}
					legacyDecision, err = askQuestionAs(q, legacyDeliveryQuestion(task, "The agent process finished without a successful work report"))
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
			if tc.invalidPolicy {
				if got := get(); got.State != "waiting" || deref(got.WaitReason) != awaitingAcceptancePolicy || questionCount() != 0 {
					t.Fatalf("malformed policy must wait for correction, got %s (%s), %d open questions",
						got.State, deref(got.WaitReason), questionCount())
				}
				return
			}
			if tc.changedSelection {
				if got := get(); got.State != "waiting" || questionCount() != 0 {
					t.Fatalf("stale delivery moved task to %s with %d offers", got.State, questionCount())
				}
				assertTaskRecoveryProblem(t, e, id, "delivery", "no longer matches the task requirements")
				return
			}
			if tc.earlierReport {
				first := open()
				if deref(first.ExecutionId) != "verified-"+id || !slices.Equal(first.ArtifactIds, []string{earlierArtifact}) {
					t.Fatalf("offer did not select the verification run and its artifact: %+v", first)
				}
				for range 2 {
					settleStartupTasks(e.ctx, e.app)
					if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, id) }); err != nil {
						t.Fatal(err)
					}
					runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
					if got := open(); got.ResultId != first.ResultId || deref(got.ExecutionId) != "verified-"+id {
						t.Fatalf("startup or replay changed the verified offer: %+v", got)
					}
				}
				var withdrawn string
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM question WHERE id=$1", legacyDecision).Scan(&withdrawn); err != nil || withdrawn != "withdrawn" {
					t.Fatalf("legacy question state = %q, err = %v", withdrawn, err)
				}
				exec(t, `UPDATE execution SET data=data||'{"report":{"outcome":"failed"}}' WHERE id=$1`, "watch-"+id)
				if status, body := e.callJSON(t, "POST", "/api/ops/task_accept", doc{"taskId": id, "resultId": first.ResultId}, headers); status != 409 {
					t.Fatalf("contradictory report should fence acceptance: %d %s", status, body)
				}
				exec(t, "UPDATE execution SET data=data-'report' WHERE id=$1", "watch-"+id)
				e.opInto(t, "task_accept", doc{"taskId": id, "resultId": first.ResultId}, headers, &contract.TaskDetail{})
				if got := get(); got.State != "completed" || deref(got.AcceptedBy) != testOwnerEmail {
					t.Fatalf("earlier result was not settled through acceptance: %+v", got.NextAction)
				}
				return
			}
			if automaticExecution != "" {
				var state, reason string
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state,data->>'automaticStop' FROM execution WHERE id=$1", automaticExecution).Scan(&state, &reason); err != nil {
					t.Fatal(err)
				}
				if state != "cancelled" || reason != "superseded" {
					t.Fatalf("unhanded recovery: %s %s", state, reason)
				}
			}
			retain(pr) // Identical provider evidence is idempotent.
			if tc.rejected {
				if task := get(); task.State == "completed" || questionCount() != 0 {
					t.Fatalf("rejected result was reoffered or accepted: %+v", task)
				}
				assertTaskRecoveryProblem(t, e, id, "delivery", "previously rejected")
				return
			}
			if tc.humanOffer {
				if got := open(); original != nil && got.ResultId != original.ResultId {
					t.Fatalf("reconciliation replaced the same result offer: %s, want %s", got.ResultId, original.ResultId)
				}
				assertPilotQCards(0)
				return
			}
			task := get()
			if task.State != "completed" || deref(task.AcceptedBy) != deliveryActor {
				t.Fatalf("task state = %s, acceptedBy = %q", task.State, deref(task.AcceptedBy))
			}
			if tc.settledWake {
				var problemOpen bool
				var runs int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS(SELECT 1 FROM problem WHERE cause=$2 AND state='open'),
					(SELECT count(*) FROM execution WHERE task_id=$1 AND kind='agent_run')`,
					id, taskRecoveryCause(id, "delivery")).Scan(&problemOpen, &runs); err != nil || problemOpen || runs != 1 {
					t.Fatalf("startup recovery = open problem %v, %d agent runs, err %v", problemOpen, runs, err)
				}
			}
			if retainedArtifact != "" && !slices.Contains(task.AcceptedArtifactIds, retainedArtifact) {
				t.Fatalf("auto-acceptance lost the stored result artifact: %v", task.AcceptedArtifactIds)
			}
			assertPilotQCards(0)
			var count int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question
				WHERE task_id=$1 AND kind='acceptance'`, id).Scan(&count); err != nil || count != 0 {
				t.Fatalf("delivery created or left %d acceptance questions, err = %v", count, err)
			}
			var audits int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='delivery_reconciled'
				AND payload->>'reason'='auto_accepted' AND value->>'url'=$2`, id, pr.URL).Scan(&audits); err != nil || audits != 1 {
				t.Fatalf("delivery audit count = %d, err = %v", audits, err)
			}
		})
	}
	t.Run("explicit earlier result after a failed auxiliary pipeline", func(t *testing.T) {
		for _, tc := range []struct {
			name, wantRecovery string
			selectEarlier      bool
		}{
			{name: "keeps the exact offer", selectEarlier: true},
			{name: "latest failure without an offer", wantRecovery: "Latest work has no confirmed successful result"},
			{name: "offered artifact lost", selectEarlier: true, wantRecovery: "The offer no longer matches the eligible result"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				const project = "delivery-auto"
				id, sid, run, artifact := newID(), newID(), newID(), newID()
				lifecycleTask(t, e, id, sid, run, "succeeded")
				exec(t, "UPDATE task SET project_id=$2 WHERE id=$1", id, project)
				exec(t, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
				exec(t, `UPDATE execution SET project_id=$2,data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run, project)
				exec(t, `INSERT INTO artifact(id,scope,content_hash,size,media_type,name,execution_id,task_id,project_id,state)
					VALUES($1,'prod',$2,5,'text/plain','result.txt',$3,$4,$5,'stored')`, artifact, sha256hex([]byte("bytes")), run, id, project)
				exec(t, `INSERT INTO execution (id,kind,state,observation,project_id,task_id,started_at,ended_at,problem)
					VALUES($1,'pipeline_run','failed','confirmed',$2,$3,now()-interval '1 minute',now(),'authority_denied')`, newID(), project, id)
				write := func(fn func(*Request) error) {
					t.Helper()
					if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
						t.Fatal(err)
					}
				}
				get := func() contract.TaskDetail {
					t.Helper()
					var task contract.TaskDetail
					e.opInto(t, "task_get", doc{"taskId": id}, headers, &task)
					return task
				}

				var offer string
				if tc.selectEarlier {
					write(func(q *Request) error {
						_, err := requestAcceptance(q, acceptTask{ID: id, Title: id, ProjectID: ptr(project), EarlierResult: true}, nil, nil, testOwnerEmail)
						return err
					})
					result := get().DeliveredResult
					if result == nil {
						t.Fatal("expected the earlier result on the task")
					}
					offer = result.ResultId
					if tc.wantRecovery != "" {
						exec(t, "UPDATE artifact SET role='diagnostic' WHERE id=$1", artifact)
					}
				}
				pr := deliveryMergedPR{Repo: "taskqorg/fleet", Number: 90001, URL: "https://github.com/taskqorg/fleet/pull/90001",
					Delivered: true, Stage: "installed", Release: "v1.261127.1",
					HeadSHA: strings.Repeat("a", 40), MergeSHA: strings.Repeat("b", 40),
					ReleaseCovered: true, ReleaseTarget: strings.Repeat("b", 40),
					InstalledOn: []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261127.1"}},
					DeliveredAt: landedAt.Format(time.RFC3339)}
				write(func(q *Request) error {
					task, err := taskLoad(q, id)
					if err != nil {
						return err
					}
					return retainTaskDelivery(q, task, pr)
				})
				for attempt := range 2 {
					if attempt == 1 && tc.wantRecovery == "" {
						// An older coordinator can already have created the conflicting decision.
						write(func(q *Request) error {
							task, err := taskLoad(q, id)
							if err != nil {
								return err
							}
							_, err = askQuestionAs(q, legacyDeliveryQuestion(task, "Latest work has no confirmed successful result"))
							return err
						})
						write(func(q *Request) error { _, err := settleIdleTask(q, id); return err })
					}
					write(func(q *Request) error { return wakeTask(q, id) })
					runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
					task := get()
					if tc.wantRecovery != "" {
						assertTaskRecoveryProblem(t, e, id, "delivery", tc.wantRecovery)
					} else if task.AcceptedAt != nil || task.DeliveredResult == nil || task.DeliveredResult.ResultId != offer {
						t.Fatalf("original offer must stay actionable for an explicit answer: %+v", task.NextAction)
					}
				}
				if tc.wantRecovery == "" {
					e.opInto(t, "task_accept", doc{"taskId": id, "resultId": offer}, headers, &contract.TaskDetail{})
					task := get()
					if task.State != "completed" || deref(task.AcceptedBy) != testOwnerEmail ||
						len(task.AcceptedArtifactIds) != 1 || task.AcceptedArtifactIds[0] != artifact {
						t.Fatalf("explicit acceptance lost the selected result: state=%s artifacts=%v", task.State, task.AcceptedArtifactIds)
					}
				}
			})
		}
	})
	t.Run("sequential GitLab merges with an open acceptance", func(t *testing.T) {
		const project = "delivery-gitlab"
		const repo = "example/project"
		const host = "gitlab.example.com"
		repoURL := "https://" + host + "/" + repo
		e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
			"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
				"repos": []doc{{"remote": repoURL + ".git", "forge": "gitlab"}}, "integration": doc{"autoAccept": false}},
			"contextFiles": []doc{{"path": "rules.md", "text": "Delivery fixture."}},
		}}, headers, &doc{})
		id, sid, firstRun, lastRun, artifact := newID(), newID(), newID(), newID(), newID()
		lifecycleTask(t, e, id, sid, firstRun, "succeeded")
		exec(t, "UPDATE task SET project_id=$2,result_destination='Deliver through GitLab and retain verification in Fleet.',created_at=$3 WHERE id=$1", id, project, landedAt.Add(-time.Hour))
		exec(t, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
		exec(t, "UPDATE execution SET project_id=$2 WHERE id=$1", firstRun, project)
		for _, run := range []string{newID(), newID(), lastRun} {
			exec(t, `INSERT INTO execution (id,kind,state,observation,project_id,task_id,session_id,ended_at)
				VALUES ($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5)`, run, project, id, sid, landedAt)
		}
		exec(t, `UPDATE execution SET data='{"requiredArtifacts":["verification.txt"]}' WHERE id=$1`, lastRun)
		exec(t, `INSERT INTO artifact(id,scope,content_hash,size,media_type,name,execution_id,task_id,project_id,state)
			VALUES($1,'prod',$2,5,'text/plain','verification.txt',$3,$4,$5,'stored')`, artifact, sha256hex([]byte("proof")), lastRun, id, project)
		reportAsFixtureWorker(t, e, lastRun, doc{"outcome": "succeeded", "summary": "Verified the delivered result."})
		get := func() contract.TaskDetail {
			t.Helper()
			var result contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": id}, headers, &result)
			return result
		}
		task := get()
		if task.DeliveredResult == nil {
			t.Fatal("expected the worker's delivered result on the task")
		}
		offer := task.DeliveredResult.ResultId
		branch := "fleet/" + sid
		mr := func(number int64, opened, merged time.Time, hash string) glMR {
			return glMR{IID: number, WebURL: fmt.Sprintf("%s/-/merge_requests/%d", repoURL, number), SourceBranch: branch,
				SourceProjectID: 1, TargetBranch: "main", CreatedAt: opened.Format(time.RFC3339Nano), MergedAt: ptr(merged.Format(time.RFC3339Nano)),
				SHA: strings.Repeat(hash, 40)}
		}
		first := mr(50, landedAt.Add(-30*time.Minute), landedAt.Add(-20*time.Minute), "a")
		last := mr(53, landedAt.Add(-10*time.Minute), landedAt, "b")
		_, deliveries := gitlabDeliveryStages(project, host, repo, glRepo{merged: []glMR{first, last}}, landedAt)
		write := func(fn func(*Request) error) {
			t.Helper()
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
				t.Fatal(err)
			}
		}
		// Reproduce the already-retained ambiguity and fail-only decision on an older coordinator.
		var decision string
		write(func(q *Request) error {
			task, err := taskLoad(q, id)
			if err != nil {
				return err
			}
			old := deliveries[0]
			old.Stage, old.Delivered = "ambiguous", false
			if err := retainTaskDelivery(q, task, old); err != nil {
				return err
			}
			decision, err = askQuestionAs(q, legacyDeliveryQuestion(task, "The task has an ambiguous delivery."))
			return err
		})
		accept := doc{"taskId": id, "resultId": offer}
		if code, body := e.callJSON(t, "POST", "/api/ops/task_accept", accept, headers); code != 409 {
			t.Fatalf("acceptance with old decision: %d %s", code, body)
		}
		write(func(q *Request) error {
			if err := deliverySave(q, deliveryState{repos: map[string]*deliveryRepo{repo: {projects: []string{project}, delivered: deliveries}}}); err != nil {
				return err
			}
			// An auditor replay must reach the same conclusion from the stored snapshot.
			if err := restoreMissedTaskDeliveries(q); err != nil {
				return err
			}
			return wakeTask(q, id)
		})
		runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
		task = get()
		if task.AcceptedAt != nil || task.DeliveredResult == nil || deref(task.DeliveredResult.ExecutionId) != lastRun {
			t.Fatalf("expected the original offer to await an explicit answer, got %+v", task.NextAction)
		}
		for _, question := range task.Questions {
			if question.Id == decision && question.State != "withdrawn" {
				t.Fatalf("stale delivery decision remains %s", question.State)
			}
		}
		accept["resultId"] = task.DeliveredResult.ResultId
		e.opInto(t, "task_accept", accept, headers, &contract.TaskDetail{})
		task = get()
		if task.State != "completed" || deref(task.AcceptedBy) != testOwnerEmail ||
			len(task.AcceptedArtifactIds) != 1 || task.AcceptedArtifactIds[0] != artifact {
			t.Fatalf("expected explicit acceptance with stored verification, got state=%s artifacts=%v", task.State, task.AcceptedArtifactIds)
		}
	})
}

func legacyDeliveryQuestion(task db.Task, reason string) questionAsk {
	return questionAsk{Kind: "operator_decision", TaskID: task.ID, ProjectID: deref(task.ProjectID),
		AskedBy: ptr("fleet"), DirectToOwner: true, Text: reason + " Review retained work before resuming in the task conversation, or choose “fail task”.",
		Options: jsonBytes([]string{idleFail}), Data: jsonBytes(questionData{Idle: true, TaskRecovery: "delivery"})}
}

func TestSequentialGitLabDeliveryKeepsCompetingMatchesAmbiguous(t *testing.T) {
	const (
		repo = "example/project"
		host = "gitlab.example.com"
		sid  = "11111111-2222-4333-8444-555555555555"
	)
	repoURL := "https://" + host + "/" + repo
	start := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	first := glMR{IID: 10, WebURL: repoURL + "/-/merge_requests/10", SourceBranch: "fleet/" + sid, TargetBranch: "main",
		SourceProjectID: 1, CreatedAt: start.Format(time.RFC3339), MergedAt: ptr(start.Add(time.Minute).Format(time.RFC3339)), SHA: strings.Repeat("a", 40)}
	last := glMR{IID: 20, WebURL: repoURL + "/-/merge_requests/20", SourceBranch: first.SourceBranch, TargetBranch: first.TargetBranch,
		SourceProjectID: 1, CreatedAt: start.Add(2 * time.Minute).Format(time.RFC3339), MergedAt: ptr(start.Add(3 * time.Minute).Format(time.RFC3339)), SHA: strings.Repeat("b", 40)}
	for _, tc := range []struct {
		name, opened, target, requirements string
		blocked, fork                      bool
	}{
		{name: "overlapping merge requests", opened: first.CreatedAt},
		{name: "different target branch", target: "release"},
		{name: "same branch name in a fork", fork: true},
		{name: "explicit pull request selection", requirements: `{"prNumber":10}`},
		{name: "blocked request on the branch", blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := last
			next.CreatedAt = firstString(tc.opened, next.CreatedAt)
			next.TargetBranch = firstString(tc.target, next.TargetBranch)
			if tc.fork {
				next.SourceProjectID = 2
			}
			_, candidates := gitlabDeliveryStages("project", host, repo, glRepo{merged: []glMR{next, first}}, start.Add(time.Hour))
			if tc.blocked {
				candidates = append(candidates, deliveryMergedPR{Number: 30, Repo: repo, URL: repoURL + "/-/merge_requests/30",
					Branch: first.SourceBranch, Stage: "pr-failed", HeadSHA: strings.Repeat("c", 40)})
			}
			pr, ok := matchTaskDeliveredPR(db.TaskDeliveryCandidatesRow{CreatedAt: start, CompletionRequirements: []byte(tc.requirements)},
				deliveryProjectPolicy{repos: map[string]bool{host + "/" + repo: true}}, []string{sid}, nil, candidates)
			if !ok || pr.Stage != "ambiguous" || pr.Delivered {
				t.Fatalf("expected ambiguous delivery, got %+v, matched=%t", pr, ok)
			}
		})
	}
}

// Requirement: deliveryMergedPR JSON payload stored on acceptance question data and audit_log omits internal-only flags.
// Risk: internal fields like Delivered leak into public question data or audit records.
func TestDeliveryTaskReconcileAuditEntry(t *testing.T) {
	// Sanity check JSON round-trip of deliveryMergedPR stored inside questionData & audit_log.
	pr := deliveryMergedPR{Repo: "taskqorg/fleet", Number: 787, Title: "Fix", URL: "https://github.com/taskqorg/fleet/pull/787", MergedAt: "2026-11-23T14:53:16Z", Stage: "installed", Release: "v1.261123.1", DeliveredAt: "2026-11-23T15:10:00Z", Delivered: true}
	raw, err := json.Marshal(pr)
	if err != nil || strings.Contains(string(raw), `"Delivered"`) {
		t.Fatalf("unexpected deliveryMergedPR marshal: %s err=%v", raw, err)
	}
}

// Only a confirmed merge of the same-repository branch can authorize teardown.
func TestDeliveryTeardownNeedsMerge(t *testing.T) {
	const sid = "08a24aa8-535b-4aa3-acaf-f7f0433132bf"
	branch, sha := "fleet/"+sid, strings.Repeat("a", 40)
	const at = "2026-11-27T12:00:00Z"
	var evidence []sessionMergeEvidence
	evidence = appendSessionMerge(evidence, "fleet", branch, sha, "", true)
	evidence = appendSessionMerge(evidence, "fleet", branch, sha, at, false)
	evidence = appendSessionMerge(evidence, "fleet", "fleet/not-a-session", sha, at, true)
	evidence = appendSessionMerge(evidence, "fleet", branch, sha, at, true)
	if len(evidence) != 1 || evidence[0].Session != sid || evidence[0].Head != sha {
		t.Fatalf("teardown merge evidence = %v", evidence)
	}
}

func TestDeliveryRollbackRequiresProvenTarget(t *testing.T) {
	proof := deliveryMergedPR{Release: "v1.261127.50", InstalledOn: []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261127.50"}}}
	if confirmedRolloutRollback(proof, []taskDeliveryHostProof{{Target: "new-host", Version: "1.261127.49"}}) {
		t.Fatal("a new host must not revoke an existing proof")
	}
	if !confirmedRolloutRollback(proof, []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261127.49"}}) {
		t.Fatal("a fresh observation on a proven target must revoke a rolled-back version")
	}
}

// Requirement: An abandoned visual publisher turn (failed/unconfirmed unknown:abandoned before merge)
// can be reconciled with a later confirmed successful primary continuation in the same task and
// conversation after verified native installation, while keeping the original publishing audit and
// requiring human acceptance.
// Risk: Valid installed visual continuations get stuck on 409 "Latest work has no confirmed
// successful result", or overly broad reconciliation bypasses review, session, installation, visual
// evidence, rejection, or human acceptance guards.
func TestVisualAbandonedPublisherContinuation(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.opInto(t, "project_create", doc{"id": "fleet", "requestId": "visual-abandoned-pub", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"},
			"repos": []doc{{"remote": "https://github.com/taskqorg/fleet.git"}}, "integration": doc{"autoAccept": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented visual recovery fixture."}},
	}}, e.ownerHeaders(), &doc{})

	for _, name := range []string{
		"reconciled minor-ui",
		"confirmed failure",
		"missing independent review",
		"non-independent review",
		"other session continuation",
		"pre-install continuation",
		"missing installed-verification original",
		"wrong release in report",
		"no work report",
		"missing exact-head minor-ui original",
		"uninstalled delivery",
		"rejected publisher",
		"unadmitted full visual",
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			merged := now.Add(-20 * time.Minute)
			task, session, otherSession := newID(), newID(), newID()
			publisher, reviewerCont, recovery := newID(), newID(), newID()
			pr := installedRecoveryTestPR(session, merged)
			publishedAt, _ := time.Parse(time.RFC3339, pr.DeliveredAt)
			installedAt := publishedAt.Add(time.Minute)
			if name == "uninstalled delivery" {
				pr.Stage = "merged"
				pr.Delivered = false
				pr.ReleaseCovered = false
				pr.InstalledOn = nil
			}
			policy := doc{"visualImpact": "minor-ui"}
			if name == "unadmitted full visual" {
				policy["visualImpact"] = "visual"
			}
			insert := func(sql string, args ...any) { lifecycleSQL(t, e, sql, args...) }
			insert(`INSERT INTO task(id,title,project_id,state,wait_reason,directed_by,completion_requirements)
				VALUES($1,'Invented visual abandoned publisher','fleet','waiting','awaiting result',$2,$3)`,
				task, testOwnerEmail, jsonBytes(policy))
			insert(`INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,'fleet',$3)`, session, task, testOwnerEmail)
			insert(`INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,'fleet',$3)`, otherSession, task, testOwnerEmail)

			addRun := func(id, sid, state, obs, problem string, start, end time.Time, data doc) {
				insert(`INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at,ended_at,problem,data)
					VALUES($1,'agent_run',$2,$3,$4,$5,'fleet',$6,$7,$8,nullif($9,''),$10)`,
					id, state, obs, task, sid, testOwnerEmail, start, end, problem, jsonBytes(data))
			}

			pubObs, pubProblem := "unconfirmed", "unknown:abandoned"
			if name == "confirmed failure" {
				pubObs, pubProblem = "confirmed", "failed"
			}
			addRun(publisher, session, "failed", pubObs, pubProblem, merged.Add(-5*time.Minute), merged.Add(-2*time.Minute), doc{})
			addRun(reviewerCont, session, "succeeded", "confirmed", "", merged.Add(-90*time.Second), merged.Add(10*time.Second), doc{"report": doc{"outcome": "succeeded"}})

			recSession := session
			if name == "other session continuation" {
				recSession = otherSession
			}
			recStart, recEnd := installedAt.Add(time.Minute), installedAt.Add(2*time.Minute)
			if name == "pre-install continuation" {
				recStart, recEnd = publishedAt.Add(time.Second), installedAt.Add(-time.Second)
			}
			release := pr.Release
			if name == "wrong release in report" {
				release = "v1.261207.2"
			}
			addRun(recovery, recSession, "succeeded", "confirmed", "", recStart, recEnd, doc{})

			verificationCode := "R-TEST-MISSING"
			verificationName := "installed-verification-" + pr.HeadSHA + ".md"
			for _, file := range []struct{ name, media string }{
				{"ui-before-" + pr.HeadSHA + ".png", "image/png"},
				{"ui-after-" + pr.HeadSHA + ".png", "image/png"},
				{"ui-regression-" + pr.HeadSHA + ".md", "text/markdown"},
				{verificationName, "text/markdown"},
			} {
				if name == "missing exact-head minor-ui original" && strings.HasPrefix(file.name, "ui-after-") {
					continue
				}
				if name == "missing installed-verification original" && file.name == verificationName {
					continue
				}
				var code string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `INSERT INTO artifact(id,scope,content_hash,size,media_type,name,execution_id,task_id,project_id,state,required,role,created_at)
					VALUES($1,'prod',$2,32,$3,$4,$5,$6,'fleet','stored',true,'original',$7) RETURNING code`,
					newID(), sha256hex([]byte(file.name)), file.media, file.name, recovery, task, recStart.Add(time.Second)).Scan(&code); err != nil {
					t.Fatal(err)
				}
				if file.name == verificationName {
					verificationCode = code
				}
			}
			if name != "no work report" {
				summary := fmt.Sprintf("Verified installed release %s at %s. See %s.", release, pr.ReleaseTarget, verificationCode)
				insert(`UPDATE execution SET data=$2 WHERE id=$1`, recovery, jsonBytes(doc{"report": doc{"outcome": "succeeded", "summary": summary}}))
			}

			if name == "rejected publisher" {
				insert(`INSERT INTO question(id,kind,project_id,task_id,execution_id,text,state,answer,answered_at,data)
					VALUES($1,'acceptance','fleet',$2,$3,'Accept?','answered','rejected',now(),$4)`,
					newID(), task, publisher, jsonBytes(doc{"delivery": pr}))
			}

			write := func(fn func(*Request) error) error {
				return e.appStore.Write(e.ctx, nil, []string{GLOBAL}, fn)
			}
			if err := write(func(q *Request) error {
				if err := audit(q, "publishing:"+githubPublicRepo, "publish_draft", nil, doc{
					"sourceExecutionId": publisher, "commandId": "invented-publish", "baseBranch": "main",
					"provider": "github", "host": "github.com", "state": "OPEN", "kind": "pull_request",
					"branch": pr.Branch, "number": pr.Number, "headSha": pr.HeadSHA,
				}, auditExtra{ProjectID: ptr("fleet")}); err != nil {
					return err
				}
				if name != "missing independent review" {
					independent := name != "non-independent review"
					if err := audit(q, "forge:"+githubPublicRepo+":"+pr.HeadSHA, "code-review", nil, doc{
						"sourceExecutionId": reviewerCont, "sessionId": session, "taskId": task,
						"repo": pr.Repo, "host": "github.com", "branch": pr.Branch, "headSha": pr.HeadSHA,
						"independent": independent,
					}, auditExtra{ProjectID: ptr("fleet")}); err != nil {
						return err
					}
				}
				cur, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				return retainTaskDelivery(q, cur, pr)
			}); err != nil {
				t.Fatal(err)
			}
			insert(`UPDATE task_delivery_result SET stage_since=$2 WHERE task_id=$1`, task, installedAt)

			var selected taskAcceptanceResult
			err := write(func(q *Request) error {
				var err error
				selected, err = eligibleTaskResult(q, task, false, false, false, nil)
				return err
			})
			if name != "reconciled minor-ui" {
				var conflict *HTTPError
				if !errors.As(err, &conflict) || conflict.Code != 409 {
					t.Fatalf("%s: expected 409, got result=%+v err=%v", name, selected, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected reconciled result, got err=%v", err)
			}
			if selected.id != recovery || !selected.requireHuman || selected.delivery == nil || selected.delivery.HeadSHA != pr.HeadSHA {
				t.Fatalf("unexpected reconciled result: %+v", selected)
			}
			// Verify problem offer eligibility, ordinary offer, and delivery reconciliation keep human acceptance
			// and leave the abandoned publisher and its publishing audit intact.
			if err := write(func(q *Request) error {
				cur, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &task})
				if err != nil {
					return err
				}
				offer, err := planTaskRecoveryOffer(q, cur, latest, true)
				if err != nil {
					return err
				}
				if offer.result.id != recovery || offer.task.AutoAccept {
					t.Fatalf("unexpected recovery offer: %+v", offer)
				}
				reconciled, err := reconcileTaskDelivery(q, task, pr)
				if err != nil || !reconciled {
					t.Fatalf("reconcileTaskDelivery = %t, %v", reconciled, err)
				}
				pub, err := q.db().TaskLatestVisualPublication(q.ctx(), &task)
				if err != nil || pub.Execution != publisher {
					t.Fatalf("publishing audit changed: %+v, %v", pub, err)
				}
				pubRun, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &task, ExecutionID: &publisher})
				if err != nil || pubRun.State != db.ExecutionStateFailed || pubRun.Observation != db.ObservationUnconfirmed {
					t.Fatalf("abandoned publisher state changed: %+v, %v", pubRun, err)
				}
				after, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				if after.State == db.TaskStateCompleted || after.AcceptedAt != nil {
					t.Fatalf("reconcileTaskDelivery auto-accepted visual task: state=%s accepted=%v", after.State, after.AcceptedAt)
				}
				retained, ok := deliveredTaskResultOf(after)
				if !ok || retained.ExecutionID != recovery {
					t.Fatalf("expected a retained human result for %s, got %+v", recovery, retained)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWorkerDoneExperimentNeedsVerdict(t *testing.T) {
	e := openTestCoordinator(t, false)
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "running")
	lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"experiment":true}' WHERE id=$1`, id)
	for _, tc := range []struct {
		name, summary string
		ok            bool
	}{
		{"none", "done", false},
		{"no recommendation", "Verdict: confirmed, 12/12 runs passed the rule\nNext tasks: none", false},
		{"bare verdict", "Verdict: refuted\nRecommendation: drop\nNext tasks: none", false},
		{"inconclusive without missing evidence", "Verdict: inconclusive, only 2 runs\nRecommendation: retry\nNext tasks: none", false},
		{"inconclusive", "Verdict: inconclusive, only 2 runs\nMissing evidence: 10 more runs\nRecommendation: retry\nNext tasks: none", true},
		{"blank evidence and recommendation", "Verdict: confirmed,\nRecommendation:\nNext tasks: none", false},
		{"blank missing evidence", "Verdict: inconclusive, only 2 runs\nMissing evidence:\nRecommendation: retry\nNext tasks: none", false},
		{"punctuation evidence", "Verdict: confirmed !\nRecommendation: adopt\nNext tasks: none", false},
		{"ellipsis evidence", "Verdict: refuted …\nRecommendation: drop\nNext tasks: none", false},
		{"backtick status", "Verdict: `inconclusive`\nMissing evidence: more runs\nRecommendation: retry\nNext tasks: none", false},
		{"two statuses", "Verdict: confirmed/refuted\nRecommendation: adopt\nNext tasks: none", false},
		{"linked status", "Verdict: [confirmed](https://example.invalid)\nRecommendation: adopt\nNext tasks: none", false},
		{"linked evidence", "Verdict: confirmed, [12/12 runs](https://example.invalid)\nRecommendation: adopt\nNext tasks: none", true},
		{"backtick status with evidence", "Verdict: `confirmed`, 12/12 runs\nRecommendation: adopt\nNext tasks: none", true},
		{"empty next tasks", "Verdict: confirmed, 12/12 runs passed the rule\nRecommendation: adopt\nNext tasks:", true},
		{"confirmed", "**Verdict:** confirmed, 12/12 runs passed the rule\nRecommendation: adopt\nNext tasks: none", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := newID()
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at)
				SELECT $1,kind,'running',observation,task_id,session_id,directed_by,now() FROM execution WHERE id=$2`, sub, run)
			got := reportAsFixtureWorker(t, e, sub, doc{"outcome": "succeeded", "summary": tc.summary})
			if tc.ok == (got.Action == "rejected") || !tc.ok && deref(got.Code) != "experiment_verdict_missing" {
				t.Fatalf("worker_done = %+v, ok want %v", got, tc.ok)
			}
		})
	}
}

func TestAcceptTaskResultRefusesExperimentWithoutVerdict(t *testing.T) {
	e := openTestCoordinator(t, false)
	const verdict = `{"report":{"outcome":"succeeded","summary":"Verdict: confirmed, 12/12 runs\nRecommendation: adopt\nNext tasks: none"}}`
	// later: a confirmed turn after the first succeeded run; "" is none.
	for _, tc := range []struct {
		name, first, later string
		ok                 bool
	}{
		{"no report", `{}`, "", false},
		{"report without verdict", `{"report":{"outcome":"succeeded","summary":"done"}}`, "", false},
		{"verdict", verdict, "", true},
		{"verdict then reportless turn", verdict, `{}`, true},
		{"verdict then failed report", verdict, `{"report":{"outcome":"failed","summary":"x"}}`, true},
		{"verdict then reportless pipeline", verdict, "pipeline", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			lifecycleSQL(t, e, `UPDATE task SET state='failed', completion_requirements='{"experiment":true}' WHERE id=$1`, id)
			lifecycleSQL(t, e, `UPDATE execution SET data=$2::jsonb WHERE id=$1`, run, tc.first)
			if tc.later != "" {
				later := newID()
				lifecycleTask(t, e, newID(), newID(), later, "succeeded")
				if tc.later == "pipeline" {
					lifecycleSQL(t, e, `UPDATE execution SET task_id=$2, session_id=$3, kind='pipeline_run', data='{}' WHERE id=$1`, later, id, sid)
				} else {
					lifecycleSQL(t, e, `UPDATE execution SET task_id=$2, session_id=$3, data=$4::jsonb WHERE id=$1`, later, id, sid, tc.later)
				}
			}
			err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				return experimentAcceptanceRefusal(q, id)
			})
			if (err == nil) != tc.ok {
				t.Fatalf("acceptance refusal = %v, ok want %v", err, tc.ok)
			}
			if tc.ok {
				return
			}
			// The direct delivered_with_gap transition refuses too, before any installation check.
			err = e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				_, err := taskTransition(q, id, "delivered_with_gap", "")
				return err
			})
			if err == nil || !strings.Contains(err.Error(), "no verdict, no close") {
				t.Fatalf("delivered_with_gap = %v, want no verdict, no close", err)
			}
		})
	}
}
