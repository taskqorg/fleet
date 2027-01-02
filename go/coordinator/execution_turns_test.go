package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/mcpserve"
	"fleet/obs"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Requirement: the rules that reclaim a lost run, stop a silent one and release a dependent task are SQL functions and
// queries (execution_offline_reclaimable, fleet_run_activity, task_result_ready, TaskDependencyCyclePath), and so is the
// proof that Fleet authorized a published head whose receipt was lost (AuditDraftHeadAuthorized). Risk: a run on a dead
// host is never reclaimed or is started twice, a working run is stopped as silent, a task starts before its predecessor
// has a result, or a rebase is refused to its owner or allowed over a head that is not the task's.
// The 30-minute rule for a Problem with nobody able to act (ProblemsOwnerDue) asks the owner about something that
// he need not decide, hides a Problem from the coordinator's list, or lists a task that somebody has taken over outside Fleet;
// or nobody reads that list and nobody says so. Fleet starts an agent for a taken-over task by itself, loses or doubles the
// start it held back, or a forgotten takeover stops the task in silence.
// Past the run mark (docs/contracts/task-lifecycle.md#run-budget) a task is stopped, or nobody is told that it needs a look, or
// that it still changes nothing after somebody looked.
// A bot's run (execution.bot_id) controls no bot, approves, merges and deletes nothing past the owner's grant and does not
// widen that grant, though its director may; nor does any run that works on its behalf (behalfBot), in any project. Risk: a
// run rewrites a bot or its own rights, itself or through work it starts, or a run that works for no bot is refused.
// A new or changed statement whose key row security takes away reads a whole table for each call (checkStatementPlans);
// that is a warning in CI, not a failure.
// The checks share one database, each with rows of its own.
// A YouTrack issue closes while another of its tasks is open or its result is unproven, stays open after a clean
// acceptance however the task was closed, or gets a second notice; or nobody hears that a person closed it early.
// Lab compares methods over trials that cannot be compared, so a worse one looks better, or one method hides the others.
// The last one reads a stored offer back (docs/contracts/task-lifecycle.md): the answer finds the offered run and required
// file again. Risk: a delivered result nobody can accept, or one accepted without its file or its delivery.
func TestSQLRules(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now().UTC()

	// An independent Problems-duty run under the project operator's grants.
	recoveryBot := func(t *testing.T, project string) *Request {
		t.Helper()
		bot, run := project+"-recovery-duty", newID()
		lifecycleSQL(t, e, "INSERT INTO bot(id,project_id,director,revision) VALUES($1,$2,$3,1)", bot, project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
			VALUES($1,1,'Invented recovery duty','','pm','','','','',false,jsonb_build_object('problems',jsonb_build_object('projects',ARRAY[$2::text])))`, bot, project)
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,directed_by,bot_id,started_at)
			VALUES($1,'agent_run','running','confirmed',$2,$3,$4,now())`, run, project, testOwnerEmail, bot)
		return &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail), agent: "execution:" + run}
	}

	t.Run("statement plans", func(t *testing.T) { checkStatementPlans(t, e) })

	t.Run("earlier required originals carried from same conversation", func(t *testing.T) {
		const project = "invented-carry-orig"
		lifecycleSQL(t, e, `INSERT INTO definition(kind,id,path,head,ever_shipped,access_version) VALUES('project',$1,'config/projects/'||$1||'/project.json',1,false,1)`, project)
		lifecycleSQL(t, e, `INSERT INTO definition_revision(kind,id,revision,content,content_sha,source,actor_kind,message,at) VALUES('project',$1,1,$2,'invented','repo','system','Invented',now())`,
			project, `{"settings":{"id":"invented-carry-orig","name":"Invented","contextFiles":[],"repos":[{"id":"main","remote":"https://github.com/fixture/repo.git"}],"integration":{"autoAccept":true}},"contextFiles":[]}`)
		addRun := func(taskID, sid, runID string, fromMin, toMin int, outcome string) {
			data := `{}`
			if outcome != "" {
				data = fmt.Sprintf(`{"report":{"outcome":%q,"summary":"Done"}}`, outcome)
			}
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,session_id,directed_by,started_at,ended_at,data)
				VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6,$7,$8::jsonb)`,
				runID, project, taskID, sid, testOwnerEmail, now.Add(time.Duration(fromMin)*time.Minute), now.Add(time.Duration(toMin)*time.Minute), data)
		}
		addRequired := func(taskID, runID, artID, name string) {
			lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,task_id,role,required,state)
				VALUES($1,$2,'prod','h',5,'text/markdown',$3,$4,$5,'original',true,'stored')`, artID, project, name, runID, taskID)
		}

		// 1. Delivered change with publishing receipt on run 2, required file on earlier run 1 (newest per name), and latest run 3 reporting succeeded.
		pubTask, pubSid := newID(), newID()
		pubHead := strings.Repeat("d", 40)
		pubPR := deliveryMergedPR{Repo: "fixture/repo", Number: 100, URL: "https://github.com/fixture/repo/pull/100", Stage: "merged", Delivered: true,
			HeadSHA: pubHead, MergeSHA: strings.Repeat("e", 40), Branch: "fleet/pub",
			DeliveredAt: now.Add(-time.Minute).Format(time.RFC3339), MergedAt: now.Add(-time.Minute).Format(time.RFC3339)}
		lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,directed_by,result_destination,completion_requirements)
			VALUES($1,$2,'Pre-publish file','in_progress',$3,$4,'{"visualImpact":"nonvisual"}')`, pubTask, project, testOwnerEmail, pubPR.URL)
		lifecycleSQL(t, e, `INSERT INTO session(id,project_id,task_id,directed_by) VALUES($1,$2,$3,$4)`, pubSid, project, pubTask, testOwnerEmail)
		p0, p1, p2, p3, pOld, pFile := newID(), newID(), newID(), newID(), newID(), newID()
		addRun(pubTask, pubSid, p0, -22, -21, "succeeded")
		addRequired(pubTask, p0, pOld, "checkpoint.md")
		addRun(pubTask, pubSid, p1, -20, -19, "succeeded")
		addRequired(pubTask, p1, pFile, "checkpoint.md")
		addRun(pubTask, pubSid, p2, -18, -10, "")
		addRun(pubTask, pubSid, p3, -9, -8, "succeeded")
		for _, a := range []struct{ target, field string }{{"publishing:fixture/repo", "publish_draft"}, {"forge:fixture/repo", "code-review"}} {
			lifecycleSQL(t, e, `INSERT INTO audit_log(id,actor,target,field,project_id,at,value) VALUES($1,'invented',$2,$3,$4,$5,$6::text::jsonb)`,
				newID(), a.target, a.field, project, now.Add(-11*time.Minute), string(jsonBytes(doc{"sourceExecutionId": p2, "host": "github.com", "repo": "fixture/repo",
					"number": 100, "branch": pubPR.Branch, "headSha": pubHead, "taskId": pubTask, "sessionId": pubSid, "independent": true, "outcome": "completed"})))
		}
		lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,jsonb_set($3::jsonb,'{delivered}','true'::jsonb),'')`,
			pubTask, project, jsonBytes(pubPR))
		var selected taskAcceptanceResult
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			var err error
			selected, err = eligibleTaskResult(q, pubTask, false, false, false, &pubPR)
			if err != nil {
				return err
			}
			_, err = requestAcceptanceWithDelivery(q, acceptTask{ID: pubTask, Title: "Pre-publish file", ProjectID: ptr(project), AutoAccept: true}, nil, nil, "fleet", &pubPR)
			return err
		}); err != nil {
			t.Fatalf("pre-publish file on delivered change failed: %v", err)
		}
		if selected.id != p2 || !slices.Contains(selected.artifacts, pFile) || slices.Contains(selected.artifacts, pOld) {
			t.Fatalf("selected = %+v; want id=%s with %s and without older %s", selected, p2, pFile, pOld)
		}
		var rawEv []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT acceptance_evidence FROM task WHERE id=$1`, pubTask).Scan(&rawEv); err != nil {
			t.Fatal(err)
		}
		if ev := taskAcceptanceEvidenceFor(db.Task{AcceptanceEvidence: rawEv}); !strings.Contains(strings.Join(ev.Checked, " | "), "checkpoint.md from "+p1) {
			t.Fatalf("acceptance evidence checked = %v; want checkpoint.md from %s", ev.Checked, p1)
		}

		// 2. Verification check turn in same conversation: carries earlier original and keeps its own check log.
		chkTask, chkSid := newID(), newID()
		pr := deliveryMergedPR{Repo: "fixture/repo", Number: 99, URL: "https://github.com/fixture/repo/pull/99", Stage: "installed", Delivered: true,
			HeadSHA: strings.Repeat("b", 40), MergeSHA: strings.Repeat("c", 40), Branch: "fleet/x", Release: "1.0.0",
			DeliveredAt: now.Add(-time.Minute).Format(time.RFC3339), MergedAt: now.Add(-2 * time.Minute).Format(time.RFC3339)}
		chkKey := deliveryCheckKey(chkTask, "Verify", pr)
		lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,directed_by,result_destination,completion_requirements)
			VALUES($1,$2,'Check turn','in_progress',$3,$4,'{"visualImpact":"nonvisual"}')`, chkTask, project, testOwnerEmail, pr.URL)
		lifecycleSQL(t, e, `INSERT INTO session(id,project_id,task_id,directed_by) VALUES($1,$2,$3,$4)`, chkSid, project, chkTask, testOwnerEmail)
		c1, c2, cImpl, cLog := newID(), newID(), newID(), newID()
		addRun(chkTask, chkSid, c1, -5, -4, "succeeded")
		addRequired(chkTask, c1, cImpl, "impl.md")
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,session_id,directed_by,started_at,ended_at,data)
			VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6,$7,$8::jsonb)`,
			c2, project, chkTask, chkSid, testOwnerEmail, now.Add(-30*time.Second), now, fmt.Sprintf(`{"report":{"outcome":"succeeded","summary":"Verified","liveCheck":%q}}`, chkKey))
		addRequired(chkTask, c2, cLog, "check.log")
		lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,jsonb_set($3::jsonb,'{delivered}','true'::jsonb),$4)`,
			chkTask, project, jsonBytes(pr), chkKey)
		lifecycleSQL(t, e, `INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt) VALUES($1,$2,$3,$4,now()+interval '1 hour',1)`,
			chkKey, chkTask, project, c2)
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			res, err := eligibleTaskResult(q, chkTask, false, false, false, nil)
			if err != nil {
				return err
			}
			if res.id != c2 || !slices.Contains(res.artifacts, cLog) || !slices.Contains(res.artifacts, cImpl) {
				t.Fatalf("check turn selected = %+v; want id=%s with %s and %s", res, c2, cLog, cImpl)
			}
			return nil
		}); err != nil {
			t.Fatalf("check turn carrying earlier original failed: %v", err)
		}

		// 3. Refusals preserved: another conversation, purged newest version of same name, and rejected earlier run.
		checkRefused := func(label string, setup func(taskID, sA, sB, r1, r2 string)) {
			tid, sA, sB, r1, r2 := newID(), newID(), newID(), newID(), newID()
			lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,directed_by) VALUES($1,$2,$3,'in_progress',$4)`, tid, project, label, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO session(id,project_id,task_id,directed_by) VALUES($1,$2,$3,$4),($5,$2,$3,$4)`, sA, project, tid, testOwnerEmail, sB)
			setup(tid, sA, sB, r1, r2)
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				_, err := eligibleTaskResult(q, tid, false, false, true, nil)
				return err
			}); !errors.Is(err, errRetainedResultReconciliation) {
				t.Fatalf("%s err = %v, want errRetainedResultReconciliation", label, err)
			}
		}
		checkRefused("other conversation", func(tid, sA, sB, r1, r2 string) {
			addRun(tid, sA, r1, -5, -4, "succeeded")
			addRequired(tid, r1, newID(), "report.md")
			addRun(tid, sB, r2, -3, -2, "succeeded")
		})
		checkRefused("purged newest version", func(tid, sA, _, r1, r2 string) {
			r3 := newID()
			addRun(tid, sA, r1, -6, -5, "succeeded")
			addRequired(tid, r1, newID(), "report.md")
			addRun(tid, sA, r2, -4, -3, "succeeded")
			purged := newID()
			addRequired(tid, r2, purged, "report.md")
			lifecycleSQL(t, e, `UPDATE artifact SET state='deleted', deleted_at=now() WHERE id=$1`, purged)
			addRun(tid, sA, r3, -2, -1, "succeeded")
		})
		checkRefused("rejected run", func(tid, sA, _, r1, r2 string) {
			addRun(tid, sA, r1, -5, -4, "succeeded")
			addRequired(tid, r1, newID(), "report.md")
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,execution_id,text,answer,answered_at,state,data)
				VALUES($1,'acceptance',$2,$3,$4,'Offer','rejected',now(),'answered','{}')`, newID(), project, tid, r1)
			addRun(tid, sA, r2, -3, -2, "succeeded")
		})
	})

	// A moved conversation keeps its ID while its earlier executions retain their own project.
	t.Run("work report does not expose a moved conversation in its former project", func(t *testing.T) {
		const project, other = "invented-work-report-a", "invented-work-report-b"
		session, run := newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO session(id,project_id,directed_by,title) VALUES ($1,$2,$3,'former title')`, session, project, testOwnerEmail)
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			body := doc{"id": run, "sessionId": session, "hostId": "invented-work-report-host", "startedAt": now.UnixMilli(), "directedBy": testOwnerEmail}
			return executionStart(q, starter{testOwnerEmail}, &body)
		}); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, `UPDATE session SET project_id=$2,title='other-project title' WHERE id=$1`, session, other)
		foreignTask, foreignReview := newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,directed_by) VALUES($1,$2,'Other task','in_progress',$3)`, foreignTask, other, testOwnerEmail)
		lifecycleSQL(t, e, `UPDATE execution SET review_task_id=$2 WHERE id=$1`, run, foreignTask)
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			body := doc{"id": foreignReview, "sessionId": session, "hostId": "invented-work-report-host", "startedAt": now.UnixMilli(), "directedBy": testOwnerEmail}
			return executionStart(q, starter{testOwnerEmail}, &body)
		}); err != nil {
			t.Fatal(err)
		}
		head, target := strings.Repeat("b", 40), "publishing:fixture/work-report"
		lifecycleSQL(t, e, `INSERT INTO review_result_work(execution_id,status,review_head,verdict,delivered_at)
			VALUES($1,'completed',$2,'pass',now())`, foreignReview, head)
		for _, p := range []struct {
			project, run string
			number       int64
		}{{project, run, 982401}, {other, foreignReview, 982402}} {
			lifecycleSQL(t, e, `INSERT INTO delivery_pr(id,number,payload,project_id) VALUES($1,$2,
				jsonb_build_object('merged',$3::text,'number',$2::bigint),$4)`, newID(), p.number, now.Format(time.RFC3339), p.project)
			lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,value,actor,project_id) VALUES($1,$2,'publish_draft',
				jsonb_build_object('number',$3::bigint,'sourceExecutionId',$4::text,'headSha',$5::text),$6,$7)`,
				newID(), target, p.number, p.run, head, testOwnerEmail, p.project)
		}
		// PR numbers can appear in another project's publishing audit. The globally retained delivery PR row is unique.
		otherHead := strings.Repeat("c", 40)
		lifecycleSQL(t, e, `INSERT INTO review_result_work(execution_id,status,review_head,verdict,delivered_at)
			VALUES($1,'completed',$2,'pass',now())`, run, otherHead)
		lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,value,actor,project_id) VALUES($1,$2,'publish_draft',
			jsonb_build_object('number',982401,'sourceExecutionId',$3::text,'headSha',$4::text),$5,$6)`, newID(), target, run, otherHead, testOwnerEmail, other)
		for _, unavailable := range []string{newID(), foreignReview} {
			lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,value,actor,project_id) VALUES($1,$2,'publish_draft',
				jsonb_build_object('number',982401,'sourceExecutionId',$3::text,'headSha',$4::text),$5,$6)`,
				newID(), target, unavailable, otherHead, testOwnerEmail, project)
		}
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			// Use a broad database actor so ordinary RLS does not mask a missing scoped join.
			args := db.WorkReportRunsParams{WinFrom: now.Add(-time.Minute), WinTo: now.Add(time.Minute)}
			all, err := q.db().WorkReportRuns(q.ctx(), args)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(all, func(r db.WorkReportRunsRow) bool {
				return r.ID == run && r.ProjectID == project && r.SessionID == session && r.SessionTitle == "other-project title"
			}) {
				t.Error("fixture did not make the retained run and moved conversation both visible to the broad actor")
			}
			args.ProjectID = ptr(project)
			scoped, err := q.db().WorkReportRuns(q.ctx(), args)
			if err != nil {
				return err
			}
			if len(scoped) != 1 || scoped[0].ID != run || scoped[0].SessionID != "" || scoped[0].SessionTitle != "" || scoped[0].SessionCode != "" {
				t.Errorf("scoped report exposed an out-of-project conversation or dropped the run: %+v", scoped)
			}
			prArgs := db.WorkReportPrRunsParams{MergedFrom: now.Add(-time.Minute).Format(time.RFC3339), MergedTo: now.Add(time.Minute).Format(time.RFC3339), Target: target}
			allPrs, err := q.db().WorkReportPrRuns(q.ctx(), prArgs)
			if err != nil {
				return err
			}
			if len(allPrs) != 2 || !slices.ContainsFunc(allPrs, func(r db.WorkReportPrRunsRow) bool {
				return r.ExecutionID == run && r.TaskID == foreignTask && r.SessionID == session && r.ReviewedHead == head
			}) {
				t.Errorf("the broad actor did not see the moved identifiers and reused review head: %+v", allPrs)
			}
			prArgs.ProjectID = ptr(project)
			scopedPrs, err := q.db().WorkReportPrRuns(q.ctx(), prArgs)
			if err != nil {
				return err
			}
			if len(scopedPrs) != 2 || slices.ContainsFunc(scopedPrs, func(row db.WorkReportPrRunsRow) bool {
				return row.Number != 982401 || row.ExecutionID != "" && row.ExecutionID != run ||
					row.TaskID != "" || row.SessionID != "" || row.ReviewedHead != ""
			}) || scopedPrs[0].ExecutionID == scopedPrs[1].ExecutionID {
				t.Errorf("scoped publishing leaked a task, session, pull request or review from another project: %+v", scopedPrs)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("work report receipt commits only under current project access", func(t *testing.T) {
		fixture := openTestCoordinator(t, false)
		const director, other = "member@trial.test", "desiign"
		const host = "fixture-work-report-host"
		const requirement = "Compare the installed work report with the fixed source window"
		// The report's retained delivery history is specific to the Fleet project.
		status, project := fixture.callJSON(t, http.MethodPost, "/api/ops/project_create", doc{
			"id": ciProject, "requestId": "fixture-work-report-project",
			"content": doc{
				"contextFiles": []doc{{"path": "rules.md", "text": "Disposable work report fixture."}},
				"settings": doc{"id": ciProject, "name": "Work report fixture", "contextFiles": []string{"rules.md"}, "repos": []doc{
					{"id": "main", "remote": "git@github.com:" + githubPublicRepo + ".git", "defaultBranch": "main"},
				}},
			},
		}, fixture.ownerHeaders())
		if status != http.StatusOK {
			t.Fatalf("create work report fixture project: HTTP %d: %v", status, project)
		}
		lifecycleSQL(t, fixture, `INSERT INTO person_grant(email,object_kind,object_id)
			VALUES($1,'project',$2) ON CONFLICT DO NOTHING`, director, ciProject)
		bearer := map[string]string{"Authorization": "Bearer " + fixture.registerHost(t, host)}
		task := newID()
		// No runs are expected in a fully covered historical window. The verifier itself starts after installation.
		from, to := now.Add(-4*time.Hour).Truncate(time.Second), now.Add(-3*time.Hour).Truncate(time.Second)
		installed := now.Add(-time.Hour).Truncate(time.Second)
		pr := deliveryMergedPR{
			Number: 987601, Repo: githubPublicRepo, URL: "https://github.com/" + githubPublicRepo + "/pull/987601",
			HeadSHA: strings.Repeat("a", 40), MergeSHA: strings.Repeat("b", 40), ReleaseTarget: strings.Repeat("c", 40),
			Stage: "installed", Delivered: true, Release: "v1.2.3", ReleaseCovered: true,
			MergedAt: installed.Add(-time.Minute).Format(time.RFC3339), DeliveredAt: installed.Format(time.RFC3339),
			InstalledOn: []taskDeliveryHostProof{{Target: "coordinator", SHA: strings.Repeat("c", 40)}},
		}
		key := deliveryCheckKey(task, requirement, pr)
		lifecycleSQL(t, fixture, `INSERT INTO task(id,project_id,title,state,directed_by,completion_requirements)
			VALUES($1,$2,'Work report receipt fixture','waiting',$3,jsonb_build_object('visualImpact','nonvisual','liveCheck',$4::text))`,
			task, ciProject, director, requirement)
		lifecycleSQL(t, fixture, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key)
			VALUES($1,$2,$3::text::jsonb,$4)`, task, ciProject,
			string(jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: true})), key)
		seedRun := func(runProject string, check bool) (string, string, string) {
			t.Helper()
			session, execution, command := newID(), newID(), newID()
			payload := doc{"access": "read", "branch": false}
			if check {
				payload[deliveryCheckField] = deliveryCheckSession{Key: key, Source: session, Reads: []string{workReportOperation}}
			}
			lifecycleSQL(t, fixture, `INSERT INTO session(id,task_id,project_id,directed_by,payload)
				VALUES($1,$2,$3,$4,$5::text::jsonb)`, session, task, ciProject, director, string(jsonBytes(payload)))
			lifecycleSQL(t, fixture, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,host_id,directed_by,started_at,data)
				VALUES($1,'agent_run','running','confirmed',$2,$3,$4,$5,$6,$7,'{"agentConfig":{"id":"pm","fleetOperations":true}}')`,
				execution, task, session, runProject, host, director, now)
			lifecycleSQL(t, fixture, `INSERT INTO command(id,execution_id,host_id,kind,status,payload)
				VALUES($1,$2,$3,'start','started','{}')`, command, execution, host)
			return session, execution, command
		}
		session, execution, command := seedRun(ciProject, true)
		lifecycleSQL(t, fixture, `INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt)
			VALUES($1,$2,$3,$4,$5,1)`, key, task, ciProject, execution, now.Add(time.Hour))
		lifecycleSQL(t, fixture, `INSERT INTO delivery_history_state(id,project_id,backfilled_from,refreshed_at)
			VALUES('delivery-history',$1,$2,$3)`, ciProject, workReportPreviousStart(from, to).Format(time.DateOnly), installed.Format(time.RFC3339))

		fromText, toText := from.Format(time.RFC3339), to.Format(time.RFC3339)
		hostTool := func(execution, command, method string, params doc) (int, map[string]any) {
			t.Helper()
			return fixture.callJSON(t, http.MethodPost, contract.RouteAgentTools.Path, doc{
				"hostId": host, "commandId": command, "executionId": execution,
				"request": doc{"jsonrpc": "2.0", "id": 1, "method": method, "params": params},
			}, bearer)
		}
		status, reply := hostTool(execution, command, "tools/list", doc{})
		var list struct {
			Result struct {
				Tools []struct{ Name string }
			}
		}
		if err := json.Unmarshal(jsonBytes(reply), &list); err != nil || status != http.StatusOK {
			t.Fatalf("native work report tool list: HTTP %d: %v (%v)", status, reply, err)
		}
		var names []string
		for _, tool := range list.Result.Tools {
			names = append(names, tool.Name)
		}
		if !slices.Equal(names, []string{workReportOperation, "worker_done"}) {
			t.Fatalf("native work report tool list exposes unexpected operations: %v", names)
		}
		status, reply = fixture.callJSON(t, http.MethodPost, contract.RouteArtifactsList.Path, doc{"hostId": host, "executionId": execution}, bearer)
		if status != http.StatusForbidden || !strings.Contains(js(reply), "The work-report check cannot list artifacts") {
			t.Fatalf("direct artifact route did not enforce read isolation: HTTP %d: %v", status, reply)
		}

		for _, name := range []string{"analytics_query", "problem_get", "site_call"} {
			status, reply := hostTool(execution, command, "tools/call", doc{"name": name, "arguments": doc{}})
			if status != http.StatusForbidden || !strings.Contains(js(reply), "The work-report check has only its named read and completion") {
				t.Errorf("direct %s did not reach the named-read restriction: HTTP %d: %v", name, status, reply)
			}
		}

		readParams := doc{"name": workReportOperation, "arguments": doc{"from": fromText, "to": toText}}
		_, foreign, foreignCommand := seedRun(other, true)
		status, reply = hostTool(foreign, foreignCommand, "tools/call", readParams)
		if status != http.StatusForbidden || !strings.Contains(js(reply), "The work report requires a named check in the execution's own task and project") {
			t.Errorf("cross-project run did not reach the work-report project restriction: HTTP %d: %v", status, reply)
		}

		readReport := func(execution, command string) contract.AnalyticsWorkReportReply {
			t.Helper()
			status, reply := hostTool(execution, command, "tools/call", readParams)
			var rpc struct {
				Result struct {
					IsError bool
					Content []struct{ Text string }
				}
			}
			if err := json.Unmarshal(jsonBytes(reply), &rpc); err != nil || status != http.StatusOK || rpc.Result.IsError || len(rpc.Result.Content) != 1 {
				t.Fatalf("native work report: HTTP %d: %v (%v)", status, reply, err)
			}
			var report contract.AnalyticsWorkReportReply
			if err := json.Unmarshal([]byte(rpc.Result.Content[0].Text), &report); err != nil || report.From != fromText || report.To != toText {
				t.Fatalf("native work report did not return the requested window: %s (%v)", rpc.Result.Content[0].Text, err)
			}
			return report
		}
		_, ordinary, ordinaryCommand := seedRun(ciProject, false)
		status, reply = fixture.callJSON(t, http.MethodPost, contract.RouteArtifactsList.Path, doc{"hostId": host, "executionId": ordinary}, bearer)
		if status != http.StatusOK {
			t.Fatalf("ordinary artifact list: HTTP %d: %v", status, reply)
		}
		ordinaryReport := readReport(ordinary, ordinaryCommand)
		if ordinaryReport.CheckReceiptId != nil {
			t.Fatalf("ordinary work report unexpectedly has an observation: %q", *ordinaryReport.CheckReceiptId)
		}
		queries := db.New(fixture.ownerStore.pool)
		for _, withoutReceipt := range []string{ordinary, foreign} {
			if count, err := queries.TelemetryCheckReadCount(fixture.ctx, withoutReceipt); err != nil || count != 0 {
				t.Fatalf("run %s stored %d work-report observations: %v", withoutReceipt, count, err)
			}
		}

		report := readReport(execution, command)
		if deref(report.CheckReceiptId) == "" {
			t.Fatal("native work report has no saved observation")
		}
		saved, err := queries.TelemetryCheckRead(fixture.ctx, *report.CheckReceiptId)
		if err != nil || saved.ExecutionID != execution || saved.TaskID != task || saved.ProjectID != ciProject || saved.CheckKey != key || saved.Sample != nil {
			t.Fatalf("unexpected persisted work-report observation: %+v (%v)", saved, err)
		}
		var facts telemetryMeasurementFacts
		if err := json.Unmarshal(saved.Facts, &facts); err != nil ||
			facts.Operation != workReportOperation || facts.Unit != workReportCheckUnit || !facts.Complete || facts.Count != 1 ||
			facts.Director != director || deref(facts.From) != fromText || deref(facts.To) != toText ||
			deref(facts.InstalledAt) != installed.Format(time.RFC3339Nano) || facts.InstallationBinding == "" ||
			jsonGiven(facts.Request) || saved.ObservedAt.Before(installed) {
			t.Fatalf("unexpected observation facts: %+v (%v)", facts, err)
		}

		// Run the production read and save in separate transactions, with the change committed between them.
		freshDirector := func() (*Person, error) {
			var person *Person
			err := fixture.app.store.Read(fixture.ctx, nil, func(q *Request) error {
				var err error
				person, err = resolveAccessTx(q.ctx(), q.tx, director)
				return err
			})
			return person, err
		}
		actor, err := freshDirector()
		if err != nil || !mayAccessProjectID(actor, ciProject) || !mayAccessProjectID(actor, other) {
			t.Fatalf("fixture director needs both project grants: %v", err)
		}
		checkRequest := func(executionID string) *Request {
			request := scopedRequest(fixture.ctx, fixture.app, actor)
			request.agent = "execution:" + executionID
			request.agentRunTask, request.agentRunProject = task, ciProject
			request.checkProject, request.checkWorkReport = ciProject, true
			return request
		}
		stageRead := func(t *testing.T) (*Request, workReportCheckRead) {
			t.Helper()
			request := checkRequest(execution)
			var read workReportCheckRead
			if err := fixture.app.store.Read(fixture.ctx, request, func(q *Request) error {
				q.workReportRead = &read
				defer func() { q.workReportRead = nil }()
				_, err := analyticsWorkReport(q, &contract.AnalyticsWorkReportRequest{From: jsonBytes(fromText), To: jsonBytes(toText)})
				return err
			}); err != nil || read.check.execution != execution || read.check.key != key || read.reason != "" {
				t.Fatalf("the still-authorized read did not stage a complete observation: %+v (%v)", read, err)
			}
			return request, read
		}
		claim := fmt.Sprintf("Work report receipt: %s %s %s", saved.ID, fromText, toText)
		checkClaim := func(t *testing.T, claimant, want string) {
			t.Helper()
			var reason string
			err := fixture.app.store.Read(fixture.ctx, checkRequest(claimant), func(q *Request) (err error) {
				reason, err = workReportReceiptRefusal(q, claimant, key, claim)
				return err
			})
			if err != nil || reason != want {
				t.Fatalf("receipt claim by %s: got %q (%v), want %q", claimant, reason, err, want)
			}
		}
		assertNoNewReceipt := func(t *testing.T, request *Request, read workReportCheckRead, code int, reason string) {
			t.Helper()
			id, err := saveWorkReportCheckRead(request, read)
			var refusal *HTTPError
			if id != "" || !errors.As(err, &refusal) || refusal.Code != code || refusal.Msg != reason {
				t.Fatalf("stale read: got receipt %q (%v), want HTTP %d %q", id, err, code, reason)
			}
			rows, err := queries.TelemetryCheckReadByCheck(fixture.ctx, db.TelemetryCheckReadByCheckParams{TaskID: task, CheckKey: key})
			if err != nil || len(rows) != 1 || rows[0].ID != saved.ID || rows[0].ExecutionID != execution || !bytes.Equal(rows[0].Facts, saved.Facts) {
				t.Fatalf("stale read changed the saved control observation: %+v (%v)", rows, err)
			}
		}
		checkClaim(t, execution, "")
		t.Run("task takeover invalidates the read and receipt", func(t *testing.T) {
			request, read := stageRead(t)
			status, reply := fixture.callJSON(t, http.MethodPost, "/api/ops/task_take", doc{"taskId": task}, fixture.ownerHeaders())
			if status != http.StatusOK {
				t.Fatalf("take over work-report task: HTTP %d: %v", status, reply)
			}
			t.Cleanup(func() {
				lifecycleSQL(t, fixture, `UPDATE task SET directed_by=$2,taken_from=NULL WHERE id=$1`, task, director)
			})
			const reason = "The work-report check no longer belongs to the current task director"
			assertNoNewReceipt(t, request, read, 403, reason)
			checkClaim(t, execution, reason)
		})
		t.Run("reinstallation at the same head invalidates the read and receipt", func(t *testing.T) {
			request, read := stageRead(t)
			reinstalled := installed.Add(time.Minute)
			lifecycleSQL(t, fixture, `UPDATE task_delivery_result SET proof=jsonb_set(proof,'{deliveredAt}',to_jsonb($2::text)) WHERE task_id=$1`, task, reinstalled.Format(time.RFC3339))
			t.Cleanup(func() {
				lifecycleSQL(t, fixture, `UPDATE task_delivery_result SET proof=jsonb_set(proof,'{deliveredAt}',to_jsonb($2::text)) WHERE task_id=$1`, task, pr.DeliveredAt)
			})
			if err := fixture.app.store.Read(fixture.ctx, request, func(q *Request) error {
				qualified, err := authorizedWorkReportCheck(q, execution)
				if err == nil && (qualified.key != read.check.key || !qualified.subject.installedAt.Equal(reinstalled) || qualified.subject.key == read.check.subject.key) {
					err = fmt.Errorf("fixture did not change only the installed observation: %+v", qualified.subject)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			assertNoNewReceipt(t, request, read, 409, "The work-report check changed between the read and its receipt")
			checkClaim(t, execution, "The receipt belongs to another installation.")
		})
		t.Run("changed declared operation invalidates the read", func(t *testing.T) {
			request, read := stageRead(t)
			const updateReads = `UPDATE session SET payload=jsonb_set(payload,ARRAY[$2::text,'reads'],$3::text::jsonb) WHERE id=$1`
			lifecycleSQL(t, fixture, updateReads, session, deliveryCheckField, `["telemetry_query"]`)
			t.Cleanup(func() {
				lifecycleSQL(t, fixture, updateReads, session, deliveryCheckField, string(jsonBytes([]string{workReportOperation})))
			})
			assertNoNewReceipt(t, request, read, 403, "This delivery check was not admitted with the work report")
		})
		t.Run("new attempt invalidates the read and cannot claim its receipt", func(t *testing.T) {
			request, read := stageRead(t)
			nextSession, nextExecution := newID(), newID()
			lifecycleSQL(t, fixture, `INSERT INTO session(id,task_id,project_id,directed_by,payload)
				SELECT $2,task_id,project_id,directed_by,payload FROM session WHERE id=$1`, session, nextSession)
			lifecycleSQL(t, fixture, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,host_id,directed_by,started_at,data)
				SELECT $2,kind,'running',observation,task_id,$3,project_id,host_id,directed_by,$4,data FROM execution WHERE id=$1`,
				execution, nextExecution, nextSession, now)
			lifecycleSQL(t, fixture, `INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt)
				VALUES($1,$2,$3,$4,$5,2)`, key, task, ciProject, nextExecution, now.Add(time.Hour))
			t.Cleanup(func() {
				lifecycleSQL(t, fixture, `DELETE FROM task_delivery_verification WHERE verification_key=$1 AND attempt=2`, key)
				lifecycleSQL(t, fixture, `DELETE FROM execution WHERE id=$1`, nextExecution)
				lifecycleSQL(t, fixture, `DELETE FROM session WHERE id=$1`, nextSession)
			})
			assertNoNewReceipt(t, request, read, 409, "This execution is not the current work-report check for the task")
			checkClaim(t, nextExecution, "The receipt belongs to another run, task, project or director.")
			attempts, err := queries.TaskDeliveryVerificationAttempts(fixture.ctx, key)
			if err != nil || len(attempts) != 2 || attempts[0].ExecutionID != execution || attempts[1].ExecutionID != nextExecution {
				t.Fatalf("receipt write or claim changed the two admissions: %+v (%v)", attempts, err)
			}
		})
		checkClaim(t, execution, "")
		request, read := stageRead(t)
		lifecycleSQL(t, fixture, `DELETE FROM person_grant WHERE email=$1 AND object_kind='project' AND object_id=$2`, director, ciProject)
		current, err := freshDirector()
		if err != nil || mayAccessProjectID(current, ciProject) || !mayAccessProjectID(current, other) || !mayAccessProjectID(request.person, ciProject) {
			t.Fatalf("fixture grant was not revoked only for Fleet while the original request retained its snapshot: %v", err)
		}
		id, err := saveWorkReportCheckRead(request, read)
		var refusal *HTTPError
		if id != "" || !errors.As(err, &refusal) || (refusal.Code != 403 && refusal.Code != 404) {
			t.Fatalf("a stale read saved a receipt or did not return an authorization refusal: %q (%v)", id, err)
		}
		count, err := queries.TelemetryCheckReadCount(fixture.ctx, execution)
		if err != nil || count != 1 {
			t.Fatalf("revoked read changed the receipt count: %d (%v)", count, err)
		}
	})

	// Live must scope work on a shared host by the execution, including work without a task.
	t.Run("runner project attribution", func(t *testing.T) {
		const project, other, host = "invented-runners-a", "invented-runners-b", "invented-runners-host"
		session := newID()
		lifecycleSQL(t, e, "INSERT INTO session(id,project_id,directed_by) VALUES($1,$2,$3)", session, project, testOwnerEmail)
		runs := []struct {
			id            string
			body          doc
			project       any
			visibleScoped bool
		}{
			{newID(), doc{"sessionId": session}, project, true},
			{newID(), doc{"actor": "program-worker", "projectId": project}, project, true},
			{newID(), doc{"projectId": other}, other, false},
			{newID(), doc{}, nil, true},
		}
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			for _, run := range runs {
				run.body["id"], run.body["hostId"] = run.id, host
				run.body["startedAt"], run.body["directedBy"] = now.UnixMilli(), testOwnerEmail
				if err := executionStart(q, starter{testOwnerEmail}, &run.body); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, scoped := range []bool{false, true} {
			person := &Person{Email: testOwnerEmail, Owner: true}
			if scoped {
				person.ProjectScope = []string{project}
			}
			var reply contract.ExecutionsRunnersReply
			if err := e.app.store.Read(e.ctx, scopedRequest(e.ctx, e.app, person), func(q *Request) (err error) {
				reply, err = executionsRunners(q, nil)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			wire := make(map[string]map[string]any)
			for _, row := range reply.Runs {
				if deref(row.HostId) == host {
					var fields map[string]any
					if err := json.Unmarshal(jsonBytes(row), &fields); err != nil {
						t.Fatal(err)
					}
					wire[row.Id] = fields
				}
			}
			for _, run := range runs {
				fields, visible := wire[run.id]
				if scoped && !run.visibleScoped {
					if visible {
						t.Errorf("restricted runner read exposed %v", fields)
					}
					continue
				}
				if projectID, present := fields["projectId"]; !present || projectID != run.project || fields["taskId"] != nil {
					t.Errorf("runner %s under scoped=%v: got %v, want taskless row with projectId %v", run.id, scoped, fields, run.project)
				}
			}
		}
	})

	// An owner's apply must use the approved plan, retain a provider-confirmed audit and enqueue fresh evidence.
	t.Run("forge hygiene apply", func(t *testing.T) {
		const project, host = "invented-hygiene", "invented-hygiene-host"
		const connection = contract.GitLabHygiene
		t.Setenv("FLEET_GITLAB_HYGIENE_ORIGIN", "https://gitlab.ufobe.com")
		e.registerHost(t, host)
		call := func(op string, body doc, want int) map[string]any {
			t.Helper()
			code, reply := e.callJSON(t, "POST", "/api/ops/"+op, body, e.ownerHeaders())
			if code != want {
				t.Fatalf("%s: HTTP %d, want %d: %v", op, code, want, reply)
			}
			return reply
		}
		call("project_create", doc{"id": project, "requestId": project, "content": doc{"contextFiles": []doc{{"path": "rules.md", "text": "Invented"}},
			"settings": doc{"id": project, "name": "Invented hygiene", "contextFiles": []string{"rules.md"}, "repos": []doc{
				{"id": "main", "remote": "git@gitlab.ufobe.com:invented/repository.git", "forge": "gitlab"}},
				"environments": []doc{{"hostId": host, "repo": "main", "checkoutPath": "/invented"}}}}}, 200)
		req := doc{"projectId": project, "repoId": "main", "settings": []string{"remove_source_branch_after_merge"},
			"preview": true, "reason": "Enable source branch cleanup"}
		call(forgeHygieneOp, req, 403)
		call("connections_create", doc{"name": connection, "provider": connection}, 200)
		call("connections_set_access", doc{"connection": connection, "access": doc{"projects": []string{project}}}, 200)

		var enabled atomic.Bool
		var writes atomic.Int32
		gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Fleet-Outcome", "ok")
			switch r.URL.Path {
			case "/v1/call/" + connection + "/" + contract.HygieneRead:
				fmt.Fprintf(w, `{"id":54,"path_with_namespace":"invented/repository","remove_source_branch_after_merge":%t}`, enabled.Load())
			case "/v1/call/" + connection + "/" + contract.HygieneEnable:
				body, _ := io.ReadAll(r.Body)
				if string(body) != `{"remove_source_branch_after_merge":true,"repository_id":54}` {
					t.Errorf("unexpected settings request: %s", body)
				}
				writes.Add(1)
				enabled.Store(true)
				io.WriteString(w, "{}")
			default:
				t.Errorf("unexpected gateway path: %s", r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		defer gateway.Close()
		t.Setenv("FLEET_GATEWAY_URL", gateway.URL)
		preview := call(forgeHygieneOp, req, 200)
		req["preview"] = false
		call(forgeHygieneOp, req, 400)
		req["previewToken"] = preview["previewToken"]
		enabled.Store(true)
		call(forgeHygieneOp, req, 409)
		enabled.Store(false)
		applied := call(forgeHygieneOp, req, 200)
		if audit, _ := applied["auditId"].(string); audit == "" || applied["applied"] != true || writes.Load() != 1 {
			t.Fatalf("expected one audited apply: %v", applied)
		}
		var persisted bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) = 1 FROM audit_log WHERE id = $1
			AND project_id = $2 AND field = 'forge-hygiene' AND value @> '{"remove_source_branch_after_merge":true}'`,
			applied["auditId"], project).Scan(&persisted); err != nil || !persisted {
			t.Fatalf("missing provider-confirmed audit: %v", err)
		}
		hosts, _ := applied["readinessHosts"].([]any)
		if len(hosts) != 1 || hosts[0].(map[string]any)["executionId"] == nil {
			t.Fatalf("missing queued readiness check: %v", applied)
		}
	})

	// The Git process of a run reads its project's repository with a token from Fleet. Risk: a host gets a token for a
	// repository its run has no part in, or the token stays in a record.
	t.Run("git read token", func(t *testing.T) {
		const project, host, token = "invented-git-read", "invented-git-host", "invented-read-token"
		headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
		var done struct{}
		e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{"contextFiles": []doc{{"path": "rules.md", "text": "Invented"}},
			"settings": doc{"id": project, "name": "Invented Git read", "contextFiles": []string{"rules.md"}, "repos": []doc{
				{"id": "main", "remote": "git@github.com:invented/read.git", "connection": contract.FleetGitConnection},
				{"id": "own", "remote": "git@github.com:invented/own-login.git"}}}}}, e.ownerHeaders(), &done)
		if code, reply := e.callJSON(t, "POST", "/api/ops/connections_create", doc{"name": "github", "provider": "github"}, e.ownerHeaders()); code != 200 {
			t.Fatalf("connection: %d %v", code, reply)
		}
		for id, run := range map[string][2]string{"git-live": {"running", host}, "git-ended": {"succeeded", host}, "git-elsewhere": {"running", "other-host"}} {
			lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,project_id,host_id,data) VALUES ($1,'agent_run',$2::execution_state,$3,$4,'{}')", id, run[0], project, run[1])
		}
		var refuse atomic.Pointer[string]
		gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if r.URL.Path != "/v1/call/github/"+repoReadTokenTool || string(body) != `{"owner":"invented","repo":"read"}` {
				t.Errorf("gateway call %s %s", r.URL.Path, body)
			}
			if code := refuse.Load(); code != nil {
				w.Header().Set("X-Fleet-Outcome", "error")
				w.Header().Set("X-Fleet-Error", *code)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("X-Fleet-Outcome", "ok")
			w.Write(jsonBytes(contract.GitReadReply{Token: token, ExpiresAt: "2027-01-01T00:00:00Z"}))
		}))
		defer gateway.Close()
		t.Setenv("FLEET_GATEWAY_URL", gateway.URL)
		ask := func(run, remote string, want int) {
			t.Helper()
			code, reply := e.callJSON(t, "POST", contract.RouteGitRead.Path, contract.GitReadRequest{ExecutionId: run, Remote: remote}, headers)
			if code != want || (reply["token"] == token) != (want == 200) {
				t.Errorf("%s asks for %s: HTTP %d, want %d: %v", run, remote, code, want, reply["message"])
			}
		}
		ask("git-live", "git@github.com:invented/read.git", 403) // the project has no access to the connection yet
		e.opInto(t, "connections_set_access", doc{"connection": "github", "access": doc{"projects": []string{project}}}, e.ownerHeaders(), &done)
		e.opInto(t, "connections_set_intake", doc{"connection": "github", "intake": "paused"}, e.ownerHeaders(), &done)
		ask("git-live", "git@github.com:invented/read.git", 503) // a pause ends: the run waits
		e.opInto(t, "connections_set_intake", doc{"connection": "github", "intake": "all"}, e.ownerHeaders(), &done)
		ask("git-live", "https://github.com/invented/read.git", 200)
		ask("git-live", "git@github.com:invented/own-login.git", 403)
		ask("git-live", "git@github.com:invented/foreign.git", 403)
		ask("git-live", "git@gitlab.com:invented/read.git", 400)
		ask("git-ended", "git@github.com:invented/read.git", 403)
		ask("git-elsewhere", "git@github.com:invented/read.git", 403)
		refuse.Store(ptr("not-granted"))
		ask("git-live", "git@github.com:invented/read.git", 403)
		for _, passing := range []string{"intake-paused", "provider-unreachable"} {
			refuse.Store(&passing)
			ask("git-live", "git@github.com:invented/read.git", 503)
		}
		var issued, leaked int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FILTER (WHERE field='gitRead' AND value @> '{"executionId":"git-live","repository":"invented/read"}'),
			count(*) FILTER (WHERE a::text LIKE '%'||$2||'%') FROM audit_log a WHERE project_id=$1`, project, token).Scan(&issued, &leaked); err != nil || issued != 1 || leaked != 0 {
			t.Errorf("recorded issues %d, records with the token %d, %v; want 1 and 0", issued, leaked, err)
		}
	})

	// A prepared resource summary is not served while an execution that left the project, or was deleted, is still in
	// it. Executions are written as in production: the triggers queue the removal work and set tombstoned_at.
	t.Run("prepared departure", func(t *testing.T) {
		// Deleted rows are visible, as to the maintenance check and to the deletion that sets tombstoned_at.
		showingDeleted := func(do func(pgx.Tx) error) {
			if err := pgx.BeginFunc(e.ctx, e.ownerStore.pool, func(tx pgx.Tx) error {
				if _, err := tx.Exec(e.ctx, "SELECT set_config('fleet.project_ids','*',true), set_config('fleet.deleted','on',true)"); err != nil {
					return err
				}
				return do(tx)
			}); err != nil {
				t.Fatal(err)
			}
		}
		pending := func() (got bool) {
			showingDeleted(func(tx pgx.Tx) (err error) {
				got, err = db.New(tx).ResourcePreparedHasPendingDeparture(e.ctx, "departing")
				return err
			})
			return got
		}
		drain := func() { lifecycleSQL(t, e, "DELETE FROM resource_work") }
		for _, id := range []string{"departs", "deleted"} {
			lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,project_id,data) VALUES ($1,'agent_run','succeeded','departing','{}')", id)
		}
		check := func(step string, want bool) {
			if got := pending(); got != want {
				t.Errorf("%s: pending departure %t, want %t", step, got, want)
			}
		}
		check("queued work of executions that stay", false)
		drain()
		lifecycleSQL(t, e, "UPDATE execution SET project_id='elsewhere' WHERE id='departs'")
		check("moved away, removal queued", true)
		drain()
		check("moved away, removal done", false)
		showingDeleted(func(tx pgx.Tx) error {
			_, err := tx.Exec(e.ctx, "UPDATE execution SET tombstoned_at=now() WHERE id='deleted'")
			return err
		})
		drain()
		check("deleted, nothing retained", false)
		lifecycleSQL(t, e, "INSERT INTO resource_contribution(execution_id,project_id,source_sha,included,facts,method,method_sha) VALUES ('deleted','departing','',true,'{}','{}','')")
		check("deleted, contribution retained", true)
		lifecycleSQL(t, e, "DELETE FROM resource_contribution WHERE execution_id='deleted'")
		check("deleted, contribution removed", false)
		drain()
	})

	t.Run("reclaim", func(t *testing.T) {
		for host, age := range map[string]string{"dead-host": "11 minutes", "live-host": "1 minute"} {
			lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ($1,now()-$2::text::interval,'{}')`, host, age)
		}
		for _, c := range []struct {
			name, host, state, wait, start string // start: the status of its start command
			handed, want                   bool
		}{
			{name: "running", host: "dead-host", state: "running", want: true},
			{name: "running on a live host", host: "live-host", state: "running"},
			{name: "waiting for its artifacts", host: "dead-host", state: "waiting", wait: "artifacts"},
			{name: "start not handed over", host: "dead-host", state: "preparing", start: "pending"},
			{name: "start handed over", host: "dead-host", state: "preparing", start: "pending", handed: true, want: true},
			{name: "start accepted", host: "dead-host", state: "preparing", start: "accepted", want: true},
		} {
			run := newID()
			lifecycleTask(t, e, newID(), newID(), run, "running")
			lifecycleSQL(t, e, "UPDATE execution SET host_id=$2,state=$3::execution_state,wait_reason=nullif($4,'') WHERE id=$1", run, c.host, c.state, c.wait)
			if c.start != "" {
				lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status,handed_out,payload) VALUES ($1,$2,$3,'start',$4,$5,'{}')`, newID(), run, c.host, c.start, c.handed)
			}
			var got bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT execution_offline_reclaimable(e,600) FROM execution e WHERE id=$1", run).Scan(&got); err != nil || got != c.want {
				t.Errorf("%s: reclaimable %v, %v, want %v", c.name, got, err, c.want)
			}
		}
	})

	// A bot run ends and a Problem it was given has no outcome. Risk: the item is lost with a failed run, comes back for
	// ever, counts a broken host against the Problem, or a stalled task moves on as if somebody had looked at it. A bot whose
	// runs keep failing is woken again and again and nobody sees it, or a Problem rests with nothing that ends the rest.
	// A bot run that started without its Fleet operations. Risk: it ends as a success that looked at its Problems, so they go
	// to the coordinator, nobody is told that the bot is deaf, and it starts on the same host again.
	t.Run("bot without its operations", func(t *testing.T) {
		const project, bot, host = "desiign", "deaf-bot", "deaf-host"
		lifecycleSQL(t, e, "INSERT INTO bot(id,project_id,director,revision) VALUES ($1,$2,$3,1)", bot, project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
			VALUES ($1,1,'Deaf','','pm','','','','',false,'{"problems":{}}')`, bot)
		session := newID()
		lifecycleSQL(t, e, "INSERT INTO session(id,bot_id,directed_by,project_id) VALUES ($1,$2,$3,$4)", session, bot, testOwnerEmail, project)
		secret, serve := e.registerHost(t, host), e.app.routes()
		post := func(path string, body any) {
			t.Helper()
			r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(jsonBytes(body))).WithContext(e.ctx)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer "+secret)
			resp := httptest.NewRecorder()
			serve.ServeHTTP(resp, r)
			if resp.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", path, resp.Code, resp.Body)
			}
		}
		write := func(f func(q *Request) error) {
			t.Helper()
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, f); err != nil {
				t.Fatal(err)
			}
		}
		raise := func() string {
			id := newID()
			lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,owner_bot_id) VALUES ($1,$2,'direct',$3,'Invented','{}',$4)`, id, "problem:invented:"+id, project, bot)
			return id
		}
		event := func(id string, seq int, kind string, data doc) contract.HostEvent {
			return contract.HostEvent{Id: fmt.Sprintf("%s-%d", id, seq), Seq: int64(seq), Timestamp: nowMs(), Type: kind, Data: jsonBytes(data)}
		}
		started := func(id, fleet string, tools ...string) contract.HostEvents {
			return contract.HostEvents{HostId: host, ExecutionId: id, Events: []contract.HostEvent{
				event(id, 3, "harness", doc{"harness": "claude", "codeMode": "add", "fleetTools": true, "fleetMcpTools": []string{"code", "fleet"}}),
				event(id, 5, "system", doc{"type": "system", "subtype": "init", "tools": tools, "mcp_servers": []doc{
					{"name": "code", "source": "dynamic", "status": fleet}, {"name": "fleet", "source": "dynamic", "status": fleet}}}),
			}}
		}
		// The start records as HAL0's host stored them on 24 December 2026, cut to the fields that are read: with the Fleet
		// server failed (the runs from 15:39 UTC) and connected (a healthy run).
		run := func(problem, fleet string, status contract.ReceiptStatus, failure string, tools ...string) string {
			t.Helper()
			id, command := newID(), newID()
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,session_id,bot_id,host_id,directed_by,started_at,data)
				VALUES ($1,'agent_run','running','confirmed',$2,$3,$4,$5,$6,now(),jsonb_build_object('botContext',jsonb_build_object('botId',$4::text,'cause','needs_you')))`, id, project, session, bot, host, testOwnerEmail)
			lifecycleSQL(t, e, "INSERT INTO command(id,execution_id,session_id,host_id,kind,status,payload) VALUES ($1,$2,$3,$4,'start','started','{}')", command, id, session, host)
			write(func(q *Request) error { return recordProblemWake(q, []string{problem}, id, false) })
			events := started(id, fleet, tools...)
			receipt := contract.Receipt{HostId: host, ExecutionId: id, CommandId: command, Status: status}
			if failure != "" { // the harness's own error is stored before the receipt arrives
				events.Events = append(events.Events, event(id, 7, "result", doc{"type": "result", "is_error": true, "result": failure}))
				lifecycleSQL(t, e, "UPDATE execution SET problem=$2 WHERE id=$1", id, failure)
				receipt.Error = &failure
			}
			post(contract.RouteEvents.Path, events)
			post(contract.RouteReceipts.Path, receipt)
			return id
		}
		var wakes int
		var state, cause, wake, holder string
		read := func(run, problem string) {
			t.Helper()
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT x.state,coalesce(x.problem,''),b.failed_wakes,coalesce(p.wake_reason,''),coalesce(p.held_by,'')
				FROM execution x, bot b, problem p WHERE x.id=$1 AND b.id=$2 AND p.id=$3`, run, bot, problem).Scan(&state, &cause, &wakes, &wake, &holder); err != nil {
				t.Fatal(err)
			}
		}
		item := raise()
		const done, failed, stopped = contract.ReceiptStatusCompleted, contract.ReceiptStatusFailed, contract.ReceiptStatusStopped
		deaf := func(problem string, status contract.ReceiptStatus, failure string) string {
			return run(problem, "failed", status, failure, "Skill", "ToolSearch")
		}
		healthy := func(problem string, status contract.ReceiptStatus, failure string) string {
			return run(problem, "connected", status, failure, "mcp__code__code", "mcp__fleet__problem_get")
		}
		for i, want := range []string{"interrupted", "interrupted-wait", "interrupted-wait"} {
			// Whatever the harness reports, the registered cause stands: the later runs also report an error of their own.
			status, failure := done, ""
			if i > 0 {
				status, failure = failed, "harness result error: invented"
			}
			read(deaf(item, status, failure), item)
			if state != "failed" || !strings.HasPrefix(cause, botNoOperations) || wakes != i+1 || wake != want || holder != "" {
				t.Errorf("deaf run %d: %s %q, %d failed wakes, wake %q, held by %q", i+1, state, cause, wakes, wake, holder)
			}
		}
		write(problemsWatch)
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT concat_ws('/',held_by,owner_bot_id) FROM problem WHERE cause='duty:deaf-bot:down' AND state='open'").Scan(&holder); err != nil || holder != "fleet" {
			t.Errorf("the alarm after the third run: held by %q, %v", holder, err)
		}
		// A stopped one has the cause too.
		lifecycleSQL(t, e, "UPDATE bot SET failed_wakes=0 WHERE id=$1", bot)
		read(deaf(item, stopped, ""), item)
		if state != "cancelled" || !strings.HasPrefix(cause, botNoOperations) || wakes != 1 {
			t.Errorf("a stopped deaf run: %s %q, %d failed wakes", state, cause, wakes)
		}
		// A lost one keeps the marker that its late receipt recovers from, and the receipt then records the cause.
		lost, command := newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,session_id,bot_id,host_id,directed_by,started_at,data)
			VALUES ($1,'agent_run','running','confirmed',$2,$3,$4,$5,$6,now(),jsonb_build_object('botContext',jsonb_build_object('botId',$4::text,'cause','needs_you')))`, lost, project, session, bot, host, testOwnerEmail)
		lifecycleSQL(t, e, "INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out,payload) VALUES ($1,$2,$3,$4,'start','started',true,'{}')", command, lost, session, host)
		post(contract.RouteEvents.Path, started(lost, "failed", "Skill", "ToolSearch"))
		write(func(q *Request) error {
			_, err := executionAbandon(q, lost, "invented")
			return err
		})
		// The alarm is all that is said about such runs: the watchdog between the loss and the receipt raises nothing else.
		write(botFailures)
		var said string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(string_agg(cause,' '),'') FROM problem WHERE cause LIKE 'run-failed:deaf-bot:%' OR cause='problem:bot-launch:deaf-bot'").Scan(&said); err != nil || said != "" {
			t.Errorf("Problems about the bot's deaf runs: %q, %v", said, err)
		}
		post(contract.RouteReceipts.Path, contract.Receipt{HostId: host, ExecutionId: lost, CommandId: command, Status: done})
		read(lost, item)
		if state != "failed" || !strings.HasPrefix(cause, botNoOperations) {
			t.Errorf("a lost deaf run after its late receipt: %s %q", state, cause)
		}
		// The next wake is ranked again without that host; with no other host it stays and says so.
		for _, hosts := range [][]string{{host, "other-host"}, {host}} {
			var cs []*candidate
			for _, h := range hosts {
				cs = append(cs, &candidate{Host: h, Warnings: []string{}})
			}
			avoided := ""
			write(func(q *Request) error {
				_, err := preferOtherBotHost(q, bot, cs, func(h string) ([]*candidate, error) {
					avoided = h
					skipAvoidedBotHost(cs, h)
					return cs, nil
				})
				return err
			})
			if moved := len(hosts) > 1; (avoided == host) != moved || (cs[0].Skipped != "") != moved || (len(cs[0].Warnings) > 0) == moved {
				t.Errorf("hosts %v: avoided %q, skipped %q, warnings %v", hosts, avoided, cs[0].Skipped, cs[0].Warnings)
			}
		}
		// A run with its operations ends the count.
		read(healthy(item, done, ""), item)
		if state != "succeeded" || wakes != 0 {
			t.Errorf("the run with its operations: %s, %d failed wakes", state, wakes)
		}
		// Such a run stands between two launches that failed for the same cause: they are not two in a row.
		healthy(item, failed, "harness result error: invented")
		deaf(item, failed, "harness result error: invented")
		healthy(item, failed, "harness result error: invented")
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(string_agg(cause,' '),'') FROM problem WHERE cause='problem:bot-launch:deaf-bot'").Scan(&said); err != nil || said != "" {
			t.Errorf("two launches apart: %q, %v", said, err)
		}
		lifecycleSQL(t, e, "UPDATE problem SET state='closed',closed_at=now(),close_reason='fixed' WHERE owner_bot_id=$1 OR cause='duty:deaf-bot:down'", bot)
	})

	t.Run("outcome", func(t *testing.T) {
		const project = "desiign"
		lifecycleSQL(t, e, "INSERT INTO bot(id,project_id,director,revision) VALUES ('outcome-bot',$1,$2,1)", project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty,home_host)
			VALUES ('outcome-bot',1,'Invented','','pm','','','','',false,'{"problems":{}}','linux-host')`)
		type step struct{ state, problem, stop, change, want string } // how the run ends, what it did to the Problem, the wake after it
		const phase, note = "UPDATE problem SET phase='%s' WHERE id=$1", "UPDATE problem SET note='Looked at it' WHERE id=$1"
		lost, refused, broken := "unknown:abandoned", "preparation failed: harness did not start", "turn.failed: cyberPolicy: invented"
		// The bot names a run that it started, and that run ends before its own.
		quick := `WITH s AS (INSERT INTO session(id,created_by_execution_id,directed_by,project_id) SELECT gen_random_uuid()::text,given_to,'` + testOwnerEmail + `',project_id FROM problem WHERE id=$1 RETURNING id,project_id),
			r AS (INSERT INTO execution(id,kind,state,observation,project_id,session_id,directed_by,started_at,ended_at,data) SELECT gen_random_uuid()::text,'agent_run','succeeded','confirmed',project_id,id,'` + testOwnerEmail + `',clock_timestamp(),clock_timestamp(),'{}' FROM s RETURNING id)
			UPDATE problem SET work=r.id,wake_reason='run-ended' FROM r WHERE problem.id=$1`
		openTask, doneTask := newID(), newID()
		for id, code := range map[string]string{openTask: "T-INV-1", doneTask: "T-INV-2"} {
			lifecycleTask(t, e, id, newID(), newID(), "succeeded")
			lifecycleSQL(t, e, "INSERT INTO entity_code(code,type,entity_id,project_id) VALUES ($1,'T',$2,$3)", code, id, project)
		}
		lifecycleSQL(t, e, "UPDATE task SET state='completed',state_at=now()+interval '1 minute' WHERE id=$1", doneTask)
		write := func(f func(q *Request) error) {
			t.Helper()
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, f); err != nil {
				t.Fatal(err)
			}
		}
		session := newID()
		lifecycleSQL(t, e, "INSERT INTO session(id,bot_id,directed_by,project_id) VALUES ($1,'outcome-bot',$2,$3)", session, testOwnerEmail, project)
		raise := func() string {
			id := newID()
			lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,owner_bot_id) VALUES ($1,$2,'direct',$3,'Invented','{}','outcome-bot')`, id, "problem:invented:"+id, project)
			return id
		}
		give := func(problem string) string { // the start of a run of the bot with this Problem
			t.Helper()
			run := newID()
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,problem,project_id,session_id,bot_id,directed_by,started_at,data)
				VALUES ($1,'agent_run','running','confirmed',NULL,$2,$3,'outcome-bot',$4,now(),jsonb_build_object('botContext',jsonb_build_object('botId','outcome-bot','cause','needs_you')))`, run, project, session, testOwnerEmail)
			write(func(q *Request) error { return recordProblemWake(q, []string{problem}, run, false) })
			return run
		}
		finish := func(run, state, problem string) {
			t.Helper()
			lifecycleSQL(t, e, "UPDATE execution SET state=$2::execution_state,problem=nullif($3,''),observation=CASE WHEN $3='unknown:abandoned' THEN 'unconfirmed' ELSE 'confirmed' END::observation,ended_at=now() WHERE id=$1", run, state, problem)
			for range 2 { // a repeated settlement changes nothing
				write(func(q *Request) error { return settleBotRun(q, run) })
			}
		}
		returnIdle := func(name string, want int64) {
			t.Helper()
			write(func(q *Request) error {
				n, err := returnIdleProblems(q)
				if err == nil && n != want {
					t.Errorf("%s: %d Problems came back, want %d", name, n, want)
				}
				return err
			})
		}
		for _, c := range []struct {
			name  string
			steps []step
			held  bool
		}{
			{"a note alone, twice", []step{{state: "succeeded", change: note, want: "returned"}, {state: "succeeded", change: note}}, true},
			{"a broken turn, then nothing", []step{{state: "failed", problem: broken, want: "returned"}, {state: "succeeded"}}, true},
			{"a failure and a change between two empty runs", []step{{state: "succeeded", want: "returned"}, {state: "failed", problem: lost, want: "interrupted"},
				{state: "succeeded", change: "UPDATE problem SET wake_reason='changed' WHERE id=$1"}}, true},
			{"an outcome between two empty runs", []step{{state: "succeeded", want: "returned"}, {state: "succeeded", change: "UPDATE problem SET work='T-INV-1' WHERE id=$1"},
				{state: "succeeded", change: "UPDATE problem SET work='' WHERE id=$1", want: "returned"}}, false},
			{"lost host and failed starts", []step{{state: "failed", problem: lost, want: "interrupted"}, {state: "failed", problem: refused, want: "interrupted-wait"},
				{state: "failed", problem: refused, want: "interrupted-wait"}, {state: "succeeded", want: "returned"}}, false},
			{"used-up limit, twice", []step{{state: "failed", problem: "turn.failed: usageLimitExceeded", want: "interrupted"}, {state: "failed", problem: "harness result error: You've hit your weekly limit", want: "interrupted-wait"}}, false},
			{"stopped by a person", []step{{state: "cancelled", want: "interrupted-wait"}}, false},
			{"closed", []step{{state: "succeeded", change: "UPDATE problem SET state='closed',closed_at=now(),close_reason='fixed' WHERE id=$1"}}, false},
			{"watching", []step{{state: "succeeded", change: fmt.Sprintf(phase, "watching")}}, false},
			{"handed up by the bot", []step{{state: "succeeded", change: "UPDATE problem SET held_by='bot:outcome-bot',held_at=now(),held_need='Invented' WHERE id=$1"}}, false},
			{"working without work", []step{{state: "succeeded", change: fmt.Sprintf(phase, "working"), want: "returned"}}, false},
			{"an open task", []step{{state: "succeeded", change: "UPDATE problem SET work='T-INV-1' WHERE id=$1"}}, false},
			{"a finished task", []step{{state: "succeeded", change: "UPDATE problem SET work='T-INV-2' WHERE id=$1", want: "returned"}}, false},
			{"a run that ended first, twice", []step{{state: "succeeded", change: quick, want: "run-ended"}, {state: "succeeded", change: quick, want: "run-ended"}, {state: "succeeded", want: "returned"}}, false},
			{"changed during the run", []step{{state: "succeeded", change: "UPDATE problem SET wake_reason='changed' WHERE id=$1", want: "changed"}}, false},
		} {
			problem := raise()
			for i, s := range c.steps {
				run := give(problem)
				if s.change != "" {
					lifecycleSQL(t, e, s.change, problem)
				}
				finish(run, s.state, s.problem)
				var got, state string
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(wake_reason,''),phase || coalesce('/' || held_by,'') FROM problem WHERE id=$1", problem).Scan(&got, &state); err != nil || got != s.want {
					t.Errorf("%s, run %d: wake %q, %v, want %q", c.name, i+1, got, err, s.want)
				}
				if held := state == "stuck/bot:outcome-bot"; held != (c.held && i == len(c.steps)-1) {
					t.Errorf("%s, run %d: phase %s, held %v", c.name, i+1, state, c.held)
				}
			}
			if c.name == "an open task" { // the Problem outlives the task it waited for: the bot hears it once
				returnIdle("open task", 0)
				lifecycleSQL(t, e, "UPDATE task SET state='completed',state_at=now() WHERE id=$1", openTask)
				returnIdle("ended task", 1)
				returnIdle("ended task again", 0)
				lifecycleSQL(t, e, "UPDATE task SET state='in_progress' WHERE id=$1", openTask)
			}
		}

		// A sign-in or host that always fails: the second failure waits 30 minutes, the third one stops the wakes and the
		// coordinator sees why. Closing the Problem about the bot wakes it once.
		lifecycleSQL(t, e, "UPDATE problem SET state='closed',closed_at=now(),close_reason='fixed' WHERE owner_bot_id='outcome-bot'")
		lifecycleSQL(t, e, "UPDATE execution SET started_at=now()-interval '2 hours' WHERE bot_id='outcome-bot'") // no burst for the run-rate breaker
		item := raise()
		pending := func(name string, after time.Duration, want bool) {
			t.Helper()
			write(func(q *Request) error {
				at := time.Now().Add(after)
				got, err := q.db().ProblemsWakePending(q.ctx(), db.ProblemsWakePendingParams{Bot: "outcome-bot", BatchAt: tsOf(&at)})
				if err == nil && got != want {
					t.Errorf("%s: a wake is due %v, want %v", name, got, want)
				}
				return err
			})
		}
		listed := func(text string, want bool) {
			t.Helper()
			if code, reply := e.callJSON(t, "POST", "/api/ops/problems_list", doc{"waiting": true, "limit": 200}, e.ownerHeaders()); code != 200 || strings.Contains(string(jsonBytes(reply)), text) != want {
				t.Errorf("the coordinator's list says %q: want %v: %d %v", text, want, code, reply)
			}
		}
		listed("No trigger wakes its owner bot Invented for Problems", true)
		lifecycleSQL(t, e, "INSERT INTO trigger(id,bot_id,project_id,revision,name,text,when_kind,every_ms,if_changed,enabled) VALUES ('outcome-bot-wake','outcome-bot',$1,1,'Invented','Invented','every',600000,'{problem,question}',true)", project)
		finish(give(item), "failed", refused)
		pending("first failure", 0, true)
		finish(give(item), "failed", refused)
		pending("second failure", 0, false)
		pending("30 minutes after it", 31*time.Minute, true)
		finish(give(item), "failed", refused)
		pending("third failure", 31*time.Minute, false)
		write(problemsWatch)
		var down, holder string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id,concat_ws('/',held_by,owner_bot_id) FROM problem WHERE cause='duty:outcome-bot:down' AND state='open'").Scan(&down, &holder); err != nil || holder != "fleet" {
			t.Errorf("Problem about the bot: held by %q, %v", holder, err)
		}
		listed("Three runs of its owner bot Invented in a row failed", true)
		if code, reply := e.callJSON(t, "POST", "/api/ops/problem_update", doc{"id": down, "close": "fixed", "note": "Signed in"}, e.ownerHeaders()); code != 200 {
			t.Errorf("close the Problem about the bot: %d %v", code, reply)
		}
		pending("after the repair", 0, true)

		// What a bot may write: a snooze names its end, a close says why, and a run that is over writes nothing.
		run := give(item)
		tomorrow, none, snoozed := time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339), contract.ProblemCloseNothingToDo, ptr(contract.ProblemSetPhaseSnoozed)
		update := func(name string, want int, r contract.ProblemUpdateRequest) (out contract.ProblemUpdateReply) {
			t.Helper()
			r.Id = item
			err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) (err error) {
				q.person, q.agent = e.app.peopleSnapshot().person(testOwnerEmail), "execution:"+run
				out, err = problemUpdateOp(q, &r)
				return err
			})
			got := 200
			var refusal *HTTPError
			if errors.As(err, &refusal) {
				got = refusal.Code
			} else if err != nil {
				t.Fatal(name, err)
			}
			if got != want {
				t.Errorf("%s: %d, %v, want %d", name, got, err, want)
			}
			return out
		}
		update("snooze without a time", 400, contract.ProblemUpdateRequest{Phase: snoozed})
		update("snooze for nothing", 400, contract.ProblemUpdateRequest{Phase: snoozed, SnoozedUntil: &tomorrow})
		update("close without a note", 400, contract.ProblemUpdateRequest{Close: &none})
		if out := update("snooze for a task", 200, contract.ProblemUpdateRequest{Phase: snoozed, SnoozedUntil: &tomorrow, Work: ptr("T-INV-1")}); !strings.HasPrefix(deref(out.Problem.WaitsFor), "T-INV-1 (") {
			t.Errorf("the row does not say what the Problem waits for: %v", deref(out.Problem.WaitsFor))
		}
		if _, reply := e.callJSON(t, "POST", "/api/ops/problems_list", doc{"phase": "snoozed"}, e.ownerHeaders()); !strings.Contains(string(jsonBytes(reply)), `"waitsFor":"T-INV-1 (`) {
			t.Errorf("problems_list does not say what the Problem waits for: %v", reply)
		}
		// A run id in place of a conversation id: the answer names the conversation, to a caller who may see the run.
		write(func(q *Request) error {
			for person, want := range map[*Person]bool{e.app.peopleSnapshot().person(testOwnerEmail): true, {Email: "stranger@trial.test", Roles: []string{"operator"}}: false} {
				q.person = person
				_, err := agentBoundArguments(q, "execution_status", map[string]json.RawMessage{"sessionId": jsonBytes(run)}, run)
				if err == nil || strings.Contains(err.Error(), "belongs to conversation "+session) != want {
					t.Errorf("a run id as sessionId by %s: %v", person.Email, err)
				}
			}
			return nil
		})
		forked := newID()
		lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,project_id,payload) VALUES ($1,$2,$3,'{"forkOf":{"executionId":"invented"}}')`, forked, testOwnerEmail, project)
		piped := newID()
		lifecycleSQL(t, e, "INSERT INTO task(id,project_id,title,state,directed_by) VALUES($1,'specq','Invented','paused',$2)", piped, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,directed_by,task_id,parent_execution_id,started_at,data) VALUES
			('step-run','pipeline_run','succeeded','confirmed','specq',$2,$1,NULL,now(),'{}'),
			('step-step','pipeline_step','succeeded','confirmed','specq',$2,NULL,'step-run',now(),'{}'),
			('step-agent','agent_run','succeeded','confirmed','specq',$2,NULL,'step-step',now(),'{"pipelineRunId":"step-run"}')`, piped, testOwnerEmail)
		// Per listed Problem, this lookup reads the tasks and runs that work names, not the whole tables (P-4662). The planner may scan
		// a table as small as this one, so it is told not to: a query that has no way to a key scans it all the same.
		// The migrations analyzed execution while it was empty; autovacuum would have counted these rows by now.
		lifecycleSQL(t, e, "ANALYZE execution")
		write(func(q *Request) error {
			const scans = "SELECT sum(seq_scan) FROM pg_stat_xact_user_tables WHERE relname IN ('task','execution')"
			var before, after int
			if err := exec(q, "SET LOCAL enable_seqscan=off"); err != nil {
				return err
			}
			if err := q.tx.QueryRow(q.ctx(), scans).Scan(&before); err != nil {
				return err
			}
			if err := exec(q, "SELECT problem_waits_for(p),problem_lost_run(p) FROM problem p WHERE id=$1", item); err != nil {
				return err
			}
			_, errRuns := q.db().ProblemWorkRuns(q.ctx(), db.ProblemWorkRunsParams{ID: item})
			_, errOutcome := q.db().RunProblemsWithoutOutcome(q.ctx(), run)
			_, errDossier := q.db().ProblemsDossier(q.ctx(), []string{item})
			if err := errors.Join(errRuns, errOutcome, errDossier); err != nil {
				return err
			}
			err := q.tx.QueryRow(q.ctx(), scans).Scan(&after)
			if err == nil && after != before {
				t.Error("a lookup by work reads a whole table")
			}
			if err != nil {
				return err
			}
			// Each new run and tool call asks for its bot. A scan there holds back the call records, and the pipelines with them. The
			// ids are of no run, so a lookup by key reads no run at all, and a walk of any index shows too.
			const read = "SELECT seq_tup_read+idx_tup_fetch FROM pg_stat_xact_user_tables WHERE relname='execution'"
			behalf := func(start db.ExecutionBehalfBotParams) func() error {
				return func() error { _, err := q.db().ExecutionBehalfBot(q.ctx(), start); return err }
			}
			for name, lookup := range map[string]func() error{"the bot of a new run, by its starter": behalf(db.ExecutionBehalfBotParams{Starters: goesOnWith("invented", fleetToolCall)}),
				"the bot of a new run, by its conversation": behalf(db.ExecutionBehalfBotParams{SessionID: &forked, Starters: starter{"fleet:wake"}}),
				// The audit asks this of every open task.
				"the runs of a task": func() error { _, err := q.db().TaskAgentRuns(q.ctx(), "invented"); return err },
				// Dispatch asks this under the lock that receipts wait for.
				"the earlier writers of a task": func() error {
					_, err := q.db().TaskPriorDesignWriterSessions(q.ctx(), ptr("invented"))
					return err
				}} {
				err := q.tx.QueryRow(q.ctx(), read).Scan(&before)
				if err == nil {
					err = lookup()
				}
				if err == nil {
					err = q.tx.QueryRow(q.ctx(), read).Scan(&after)
				}
				if err != nil {
					return err
				}
				if after != before {
					t.Errorf("%s: the lookup reads %d other runs", name, after-before)
				}
			}
			steps, err := q.db().TaskAgentRuns(q.ctx(), piped)
			if err != nil {
				return err
			}
			if len(steps) != 1 || steps[0].ID != "step-agent" || steps[0].Kind != "step" {
				t.Errorf("the agent runs of a task's pipeline: %+v", steps)
			}
			candidates, err := q.db().TaskRunBudgetCandidates(q.ctx())
			if err == nil && !slices.Contains(candidates, piped) {
				t.Error("the audit skips a task whose only agent runs are pipeline steps")
			}
			return err
		})
		finish(run, "succeeded", "")
		update("a run that is over", 409, contract.ProblemUpdateRequest{Close: &none, Note: ptr("Invented")})
		returnIdle("snoozed for an open task", 0)
		later := time.Now().AddDate(10, 0, 0).UTC().Format(time.RFC3339)
		if code, reply := e.callJSON(t, "POST", "/api/ops/problem_update", doc{"id": item, "phase": "snoozed", "snoozedUntil": later}, e.ownerHeaders()); code != 200 {
			t.Errorf("a person extends the snooze: %d %v", code, reply)
		}
		setTask := func(state string) {
			lifecycleSQL(t, e, "UPDATE task SET state=$2::task_state,state_at=now() WHERE id=$1", openTask, state)
		}
		setTask("completed")
		returnIdle("a person's snooze", 0)
		setTask("in_progress")
		run = give(item)
		update("a bot's far date", 200, contract.ProblemUpdateRequest{Phase: snoozed, SnoozedUntil: &tomorrow})
		finish(run, "succeeded", "")
		setTask("completed")
		returnIdle("a bot's snooze for an ended task", 1)

		// The task that the Problem is about is no wait. When it is paused, the coordinator has the Problem, not the bot; but
		// not while a run has it.
		lifecycleSQL(t, e, "UPDATE problem SET data=jsonb_build_object('taskId',$2::text),work='T-INV-1' WHERE id=$1", item, openTask)
		setTask("in_progress")
		lifecycleSQL(t, e, "UPDATE execution SET state='succeeded' WHERE id=$1", give(item))
		returnIdle("its own task", 1)
		lifecycleSQL(t, e, "UPDATE problem SET data='{}' WHERE id=$1", item)
		setTask("paused")
		run = give(item)
		listed("T-INV-1", false)
		finish(run, "succeeded", "")
		returnIdle("a paused task", 0)
		listed("It rests at the paused task ", true)
		// An answer to a person in the Problem's own conversation names no Problem: while it runs, the Problem is not idle.
		setTask("completed")
		lifecycleSQL(t, e, "UPDATE session SET subject='problem:' || $2::text WHERE id=$1", session, item)
		lifecycleSQL(t, e, "UPDATE execution SET state='running',data='{}' WHERE id=$1", run)
		returnIdle("a running answer", 0)
		lifecycleSQL(t, e, "UPDATE execution SET state='succeeded' WHERE id=$1", run)
		returnIdle("a finished answer", 1)
		lifecycleSQL(t, e, "UPDATE session SET subject=NULL WHERE id=$1", session)
		run = give(item)
		// A workaround and a service that works again are different results, and neither proves the cause (FLT-133 PROOF).
		restored := func(name string, want contract.ProblemRestored, change string) {
			t.Helper()
			lifecycleSQL(t, e, "UPDATE problem SET "+change+" WHERE id=$1", item)
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				p, err := q.db().ProblemGet(q.ctx(), item)
				if err != nil {
					return err
				}
				out, err := problemResolution(q, p)
				if err == nil && (valueOr(out.Restored) != want || out.Cause.State != "not_proven") {
					t.Errorf("%s: restored %q, cause %s, want %q", name, valueOr(out.Restored), out.Cause.State, want)
				}
				return err
			}); err != nil {
				t.Fatal(name, err)
			}
		}
		restored("nobody said", "", "note=note")
		update("a workaround", 200, contract.ProblemUpdateRequest{Restored: ptr(contract.ProblemRestoredWorkaround)})
		restored("the signal of a bypassed fault", contract.ProblemRestoredWorkaround, "seen_at=now()+interval '1 minute'")
		update("the service works", 200, contract.ProblemUpdateRequest{Restored: ptr(contract.ProblemRestoredService)})
		restored("a signal after it", "", "seen_at=now()+interval '1 minute'")
		restored("the service", contract.ProblemRestoredService, "seen_at=opened_at")
		restored("a later opening", "", "reopened=reopened+1")
		update("nothing to do", 200, contract.ProblemUpdateRequest{Close: &none, Note: ptr("Invented")})
		finish(run, "succeeded", "")

		// The stall ladder: a pass that failed is asked once more in its stage; one that ended well moves the stall on.
		stall := newID()
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,owner_bot_id,stall_since,stall_stage,stall_deadline,wake_reason)
			VALUES ($1,$2,'work-stall',$3,'Invented: "/home/invented/stall.log" is missing','{"stallKind":"system"}','outcome-bot',now(),'system',now()+interval '20 minutes','new')`, stall, systemWorkStallCause, project)
		advance := func(name, wantStage string, wantPass bool) (run string) {
			t.Helper()
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				open, err := q.db().OpenWorkStalls(q.ctx())
				if err != nil {
					return err
				}
				i := slices.IndexFunc(open, func(s db.OpenWorkStallsRow) bool { return s.ID == stall })
				return advanceWorkStall(q, time.Now(), open[i], true, true)
			}); err != nil {
				t.Fatal(name, err)
			}
			var stage, state string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.stall_stage,coalesce(p.stall_pass_id,''),coalesce(x.state::text,'') FROM problem p LEFT JOIN execution x ON x.id=p.stall_pass_id WHERE p.id=$1`, stall).Scan(&stage, &run, &state); err != nil || stage != wantStage || (state == "preparing") != wantPass {
				t.Errorf("stall, %s: stage %s, pass %s, %v, want %s with a new pass %v", name, stage, state, err, wantStage, wantPass)
			}
			return run
		}
		end := func(run, state string) {
			lifecycleSQL(t, e, "UPDATE execution SET state=$2::execution_state,observation='confirmed',ended_at=now() WHERE id=$1", run, state)
		}
		// Text Fleet generates or quotes from records places no run: a batch and the operations digest after it.
		generated := operationsSignals{clusters: []db.ProblemStuckClustersRow{{Project: project, Source: "tasks", Reason: "/home/invented/digest.log is missing", Victims: 1, Examples: []int64{1}}}}.digest()
		rulesMu.Lock()
		oldDigest, oldDigestAt := rulesDigests[project], rulesDigestAt
		if rulesDigests == nil {
			rulesDigests = map[string]string{}
		}
		rulesDigests[project], rulesDigestAt = generated, time.Now()
		rulesMu.Unlock()
		t.Cleanup(func() {
			rulesMu.Lock()
			defer rulesMu.Unlock()
			rulesDigests[project], rulesDigestAt = oldDigest, oldDigestAt
		})
		placedBy := func(q *Request, name, run string, want []string, quoted ...string) {
			t.Helper()
			x, err := getExecution(q, run)
			if err != nil {
				t.Fatal(name, err)
			}
			ex, err := executionMaybeAs[dispatchExecution](q, run)
			if err != nil {
				t.Fatal(name, err)
			}
			for _, p := range quoted {
				if !strings.Contains(x.Dispatch.Input, p) {
					t.Errorf("%s: the message does not quote %s: %s", name, p, x.Dispatch.Input)
				}
			}
			if got := taskNamedPaths(taskPathText(q, ex, x.Dispatch.Input)); !slices.Equal(got, want) {
				t.Errorf("%s: paths that place the run %v, want %v", name, got, want)
			}
		}
		duty := func(value string) {
			lifecycleSQL(t, e, "UPDATE bot_revision SET duty=$1 WHERE bot_id='outcome-bot'", value)
		}
		duty(`{"problems":{"system":true}}`)
		first := advance("first pass", "system", true)
		write(func(q *Request) error {
			placedBy(q, "a work-stall batch", first, nil, "/home/invented/stall.log", "/home/invented/digest.log")
			return nil
		})
		duty(`{"problems":{}}`)
		end(first, "failed")
		second := advance("failed pass", "system", true)
		if second == first {
			t.Error("a failed pass was not asked again")
		}
		end(second, "failed")
		advance("failed twice", "system", false)
		lifecycleSQL(t, e, "UPDATE execution SET state='succeeded' WHERE id=$1", second)
		advance("ended pass", "diagnosis", true)
		lifecycleSQL(t, e, "UPDATE problem SET state='closed',closed_at=now(),close_reason='fixed' WHERE owner_bot_id='outcome-bot'")

		// A batch is a fresh conversation with a dossier: no earlier turns, no summary of them. A question wakes the bot by
		// itself and comes back like a Problem; a run that a Problem names in work brings its result with the next batch.
		lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',ended_at=now() WHERE bot_id='outcome-bot' AND state='preparing'")
		var cursor int64
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT max(seq) FROM change").Scan(&cursor); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, "INSERT INTO question(id,kind,project_id,text,asked_by,state,addressed_to) VALUES ('ask-duty','operator_decision',$1,'Which way?','fleet','open','bot:outcome-bot')", project)
		// While the last run still releases its host, a wake waits as a message and starts after it; a batch is asked again later.
		for thread, waits := range map[string]bool{"released": true, problemsSubject: false} {
			undo := errors.New("undo")
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				bot, err := readBotFull(q, "outcome-bot")
				if err != nil {
					return err
				}
				s, err := botConversation(q, &bot, thread)
				if err != nil {
					return err
				}
				if _, err := q.tx.Exec(q.ctx(), `INSERT INTO command(id,session_id,kind,status,payload) VALUES('invented-release',$1,'teardown','pending','{"payload":{"releaseWorkspace":true}}')`, s.ID); err != nil {
					return err
				}
				run, _, sent, err := admitBotWake(q, &bot, botWakeReq{Cause: "needs_you", DedupKey: newID(), Text: "Invented", SentBy: "Fleet", Source: "trigger", Thread: thread})
				if err != nil || run != nil || sent != waits {
					t.Errorf("%s: a wake beside the release: %+v, sent %t, %v", thread, run, sent, err)
				}
				rows, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &s.ID, State: ptr("queued")})
				if err != nil || (len(rows) == 1 && rows[0].Error == hostReleasing) != waits {
					t.Errorf("%s: the queue beside the release: %+v, %v", thread, rows, err)
				}
				for _, status := range []string{"started", "completed"} {
					if _, err := q.tx.Exec(q.ctx(), "UPDATE command SET status=$1::command_status WHERE id='invented-release'", status); err != nil {
						return err
					}
					if err := agentPromoteOnly(q, s.ID); err != nil {
						return err
					}
					if active, err := agentActive(q, s.ID); err != nil || (active != nil) != (waits && status == "completed") {
						t.Errorf("%s: after the release is %s: run %t, %v", thread, status, active != nil, err)
					}
				}
				return undo
			}); !errors.Is(err, undo) {
				t.Fatal(err)
			}
		}
		// C-FLT-2186 has this stored shape: a standing Problems conversation whose fleet-ops profile
		// is bound to Claude Sonnet through the earlier strong class.
		rollbackWake := errors.New("rollback fleet operations wake")
		wakeErr := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			bot, err := readBotFull(q, "outcome-bot")
			if err != nil {
				return err
			}
			bot.Settings.ProfileId = fleetOpsProfileID
			session, err := botConversation(q, &bot, problemsSubject)
			if err != nil {
				return err
			}
			session.AgentConfig = json.RawMessage(`{"id":"fleet-ops","harness":"claude","model":"sonnet"}`)
			session.ModelBinding = &modelClassBinding{Class: contract.DefinitionRef{Id: "strong"}}
			if err := sessionPut(q, &session); err != nil {
				return err
			}
			record, sid, sent, err := admitBotWake(q, &bot, botWakeReq{
				Cause: "needs_you", DedupKey: newID(), SentBy: "Fleet", Source: "trigger", Thread: problemsSubject,
			})
			if err != nil {
				return err
			}
			if !sent || record == nil || sid != session.ID {
				t.Fatalf("fresh wake did not reuse its Problems conversation: %v %v", sent, record)
			}
			run, err := getExecution(q, record.Id)
			if err != nil {
				return err
			}
			if profile, _ := profileOf(run.AgentConfig); !run.FreshContext || profile.ModelClass != fleetOpsProfileID || run.Dispatch.Harness != "" {
				t.Errorf("fresh wake retained its Claude binding: %s", run.AgentConfig)
			}
			return rollbackWake
		})
		if !errors.Is(wakeErr, rollbackWake) {
			t.Fatal(wakeErr)
		}
		write(func(q *Request) error { // its trigger brings it in the batch only, not in a wake of its own too
			wake, err := q.db().TriggerGet(q.ctx(), "outcome-bot-wake")
			if err != nil {
				return err
			}
			target, err := triggerTargetOfRow(q, wake)
			if err != nil {
				return err
			}
			wake.ChangeCursor = cursor
			parts, _, _, err := triggerChanges(q, wake, target, e.app.peopleSnapshot().person(testOwnerEmail), nil, time.Now(), false)
			if err == nil && (len(parts) != 1 || parts[0] != threadPart{Thread: problemsSubject}) {
				t.Errorf("wakes for a new question: %v", parts)
			}
			return err
		})
		write(func(q *Request) error { // two changes of one task are one wake for a duty bot too, whatever its profile
			wake, err := q.db().TriggerGet(q.ctx(), "outcome-bot-wake")
			if err != nil {
				return err
			}
			target, err := triggerTargetOfRow(q, wake)
			if err != nil {
				return err
			}
			target.bot.Settings.ProfileId = "fleet-ops"
			for _, want := range []bool{true, false} {
				if sent, err := triggerSendOne(q, wake, target, newID(), []string{"Invented"}, "task:"+openTask, time.Now(), false); err != nil || sent != want {
					t.Errorf("a wake for a task change: sent %v, %v, want %v", sent, err, want)
				}
			}
			return nil
		})
		lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',ended_at=now() WHERE bot_id='outcome-bot' AND state='preparing'")
		batch := func(name string, want ...string) (run string) {
			t.Helper()
			var text string
			write(func(q *Request) error {
				bot, err := readBotFull(q, "outcome-bot")
				if err != nil {
					return err
				}
				rec, _, sent, err := admitBotWake(q, &bot, botWakeReq{Cause: "needs_you", DedupKey: newID(), SentBy: "Fleet", Source: "trigger", Thread: problemsSubject})
				if err != nil || sent != (len(want) > 0) {
					t.Errorf("%s: sent %v, %v", name, sent, err)
				}
				if err != nil || rec == nil {
					return err
				}
				run = rec.Id
				x, err := getExecution(q, run)
				if err != nil {
					return err
				}
				text = x.Dispatch.Input
				if !x.FreshContext {
					t.Errorf("%s: not a fresh conversation", name)
				}
				return nil
			})
			rest := text
			for _, w := range want {
				_, after, found := strings.Cut(rest, w)
				if !found {
					t.Errorf("%s: the batch does not say %q in its place: %s", name, w, text)
					break
				}
				rest = after
			}
			return run
		}
		undo := errors.New("undo")
		duty(`{"problems":{"system":true}}`)
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { // a trigger's own instruction still places the run
			if _, err := q.tx.Exec(q.ctx(), "UPDATE question SET text='Why is \"/home/invented/card.log\" missing?' WHERE id='ask-duty'"); err != nil {
				return err
			}
			bot, err := readBotFull(q, "outcome-bot")
			if err != nil {
				return err
			}
			wake, err := q.db().TriggerGet(q.ctx(), "outcome-bot-wake")
			if err != nil {
				return err
			}
			wake.Text = "Read /Users/invented/instruction.md"
			rec, _, _, err := admitBotWake(q, &bot, botWakeReq{Cause: "needs_you", DedupKey: newID(), SentBy: "Fleet", Source: "trigger", Trigger: &wake, Thread: problemsSubject})
			if err != nil || rec == nil {
				return fmt.Errorf("trigger batch: %v, %w", rec, err)
			}
			placedBy(q, "a trigger batch", rec.Id, []string{"/Users/invented/instruction.md"}, "/home/invented/card.log", "/home/invented/digest.log")
			// A named path places only a work run's first start; the refusal of a review names the first skip.
			ex, err := executionMaybeAs[dispatchExecution](q, rec.Id)
			if err != nil {
				return err
			}
			k, err := loadDispatchContextWithQuota(q, q.ctx(), q.reviewQuota)
			if err != nil {
				return err
			}
			home, _ := botHosts(ex)
			k.hosts, k.hostIDs = map[string]dispatchHost{home: {ID: home, Platform: "linux"}}, []string{home}
			var first []*candidate
			for name, change := range map[string]func(*dispatchSpec){"first start": func(*dispatchSpec) {},
				"review": func(d *dispatchSpec) { d.Reviewer = reviewCodex },
				"later turn": func(d *dispatchSpec) {
					d.Homes = map[string]harnessHome{d.Harness: {Host: &home}}
				}} {
				trial, spec := *ex, *ex.Dispatch
				change(&spec)
				trial.Dispatch = &spec
				cs, err := q.app.rankCandidates(q, &trial, k)
				if err != nil {
					return err
				}
				lacks := slices.ContainsFunc(cs, func(c *candidate) bool { return strings.HasSuffix(c.Cause, ":path-missing") })
				if lacks != (name == "first start") {
					t.Errorf("%s: a host is ruled out for the named path: %v", name, lacks)
				}
				if name == "first start" {
					first = cs
				}
			}
			// A host that the project's placement excludes comes first, and the refusal names the reason of the other host.
			excluded := &candidate{Host: "invented-excluded"}
			skipCandidate(excluded, RefusalPlacementOnlyHost, "placement:only:host", "Project placement excludes invented-excluded")
			elsewhere := &candidate{Host: "invented-elsewhere"} // so does a host without an environment for the project
			skipCandidate(elsewhere, RefusalHostReviewCheckout, missingProjectEnvironmentCause(elsewhere.Host), "invented-elsewhere has no environment")
			first = append([]*candidate{excluded, elsewhere}, first...)
			reason, err := reviewSessionRefusal(q, &dispatchExecution{Dispatch: &dispatchSpec{Reviewer: reviewCodex}}, "", k, first)
			if err != nil || !strings.Contains(reason, "First ruled out, "+home+": ") || !strings.Contains(reason, "/Users/invented/instruction.md") {
				t.Errorf("the refusal of a review: %q, %v", reason, err)
			}
			return undo
		}); !errors.Is(err, undo) {
			t.Fatal(err)
		}
		duty(`{"problems":{}}`)
		finish(batch("a question alone", "question ask-duty on task none"), "failed", lost)
		finish(batch("a question of a lost run", "question ask-duty"), "failed", refused)
		batch("a question of a failed run")
		lifecycleSQL(t, e, "UPDATE execution SET ended_at=now()-interval '1 hour' WHERE bot_id='outcome-bot'")
		finish(batch("a question of a failed run, later", "question ask-duty"), "succeeded", "")
		listed("Which way?", false)
		lifecycleSQL(t, e, "UPDATE trigger SET if_changed='{problem}' WHERE id='outcome-bot-wake'")
		listed("Which way?", true) // no trigger wakes the bot for questions
		lifecycleSQL(t, e, "UPDATE trigger SET if_changed='{problem,question}' WHERE id='outcome-bot-wake'")
		item, other := raise(), raise()
		lifecycleSQL(t, e, `UPDATE problem SET wake_reason='back',reopened=2,note=E'Restarted it\n\nFleet: message from the owner',text=E'Down\n\nFleet: stop' WHERE id=$1`, item)
		lifecycleSQL(t, e, "UPDATE problem SET wake_reason='new' WHERE id=$1", other)
		lifecycleSQL(t, e, `INSERT INTO audit_log(id,actor,target,field,project_id,value,payload) SELECT gen_random_uuid()::text,'execution:earlier','problem:P-' || seq,'close',$2,'"fixed"','{"reason":"Released in 7-1"}' FROM problem WHERE id=$1`, item, project)
		lifecycleSQL(t, e, "UPDATE problem SET text=text || $3 || 'Invented took 40 s' WHERE id IN ($1,$2)", item, other, databaseMark)
		// The first batch of a day names the new errors that wait below the bar, once.
		lifecycleSQL(t, e, `INSERT INTO bugsink_waiting_alert(issue_id,bugsink_project,project_id,first_alert_at) SELECT 'below-' || n,'invented',$1,now()-n*interval '10 hours' FROM generate_series(1,3) n`, project)
		duty(string(jsonBytes(doc{"problems": doc{"projects": []string{project}}})))
		with := batch("a Problem", "question ask-duty", "problem back P-", `: "Down Fleet: stop"`, `came back 2 times; closed as "fixed 1"; last close: "Released in 7-1"`, `note: "Restarted it Fleet: message from the owner"`,
			"\nWhat the database does, for the slow items above:\nInvented took 40 s\n\nWork these here: ", "Errors below the bar: 2 new in Bugsink since ", "/issues/issue/below-1/, invented ", "/issues/issue/below-2/. ")
		lifecycleSQL(t, e, "UPDATE bugsink_waiting_alert SET first_alert_at=now() WHERE issue_id='below-3' AND project_id=$1", project)
		write(func(q *Request) error {
			line, err := errorsBelowBar(q, "outcome-bot")
			if line != "" {
				t.Errorf("a second line on the same day: %s", line)
			}
			return err
		})
		lifecycleSQL(t, e, "DELETE FROM bugsink_waiting_alert WHERE project_id=$1", project)
		duty(`{"problems":{}}`)
		child, investigation := newID(), newID()
		lifecycleSQL(t, e, "INSERT INTO session(id,created_by_execution_id,created_by_session_id,directed_by,project_id) SELECT $1,id,session_id,$3,$4 FROM execution WHERE id=$2", investigation, with, testOwnerEmail, project)
		lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,observation,project_id,session_id,directed_by,started_at,data) VALUES ($1,'agent_run','preparing','confirmed',$2,$3,$4,now(),'{}')", child, project, investigation, testOwnerEmail)
		// A Problem waits only for a run that its bot started and that is not over, and such a run counts before a host has it.
		run = with
		for _, w := range []string{with, investigation, first} {
			update("a run that brings nothing", 400, contract.ProblemUpdateRequest{Work: ptr("run " + w)})
		}
		// The run of the task that the Problem recovers is its wait whoever opened the conversation; a finished one, and a run of another task, is not.
		recovered, live, unrelated, foreign := newID(), newID(), newID(), newID()
		for task, run := range map[string]string{recovered: live, unrelated: foreign} {
			lifecycleSQL(t, e, "INSERT INTO task(id,project_id,title,state,directed_by) VALUES ($1,$2,'Invented','in_progress',$3)", task, project, testOwnerEmail)
			lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,observation,project_id,task_id,directed_by,started_at,data) VALUES ($1,'agent_run','running','confirmed',$2,$3,$4,now(),'{}')", run, project, task, testOwnerEmail)
		}
		lifecycleSQL(t, e, "UPDATE problem SET source='task-recovery',data=jsonb_build_object('taskId',$2::text) WHERE id=$1", item, recovered)
		update("the live run of its own task", 200, contract.ProblemUpdateRequest{Work: ptr("run " + live)})
		update("the live run of another task", 400, contract.ProblemUpdateRequest{Work: ptr("run " + foreign)})
		lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',ended_at=now() WHERE id=ANY($1)", []string{live, foreign})
		update("the finished run of its own task", 400, contract.ProblemUpdateRequest{Work: ptr("run " + live)})
		lifecycleSQL(t, e, "UPDATE task SET state='cancelled',state_at=now() WHERE id=ANY($1)", []string{recovered, unrelated})
		lifecycleSQL(t, e, "UPDATE problem SET source='direct',data='{}' WHERE id=$1", item)
		update("a run of its own", 200, contract.ProblemUpdateRequest{Work: ptr("run " + child)})
		finish(with, "succeeded", "")
		listed("Which way?", true) // two runs left it unanswered
		// Only the Problem that names the run waits for it; the other one of the batch came back.
		with = batch("the other one of the batch", "the last run left no outcome")
		var holds string
		lifecycleSQL(t, e, "UPDATE execution SET state='running' WHERE id=$1", with)
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT concat_ws(',',problem_holder(a),problem_holder(b),question_holder(q)) FROM problem a, problem b, question q WHERE a.id=$1 AND b.id=$2 AND q.id='ask-duty'", item, other).Scan(&holds); err != nil || holds != "wait,run,coordinator" {
			t.Errorf("who has the items: %s, %v", holds, err)
		}
		finish(with, "succeeded", "")
		batch("while the run it names works")
		returnIdle("while the run it names works", 0)
		// Lost, or no host has its start: the coordinator sees it, and it stays the bot's. One that Fleet gave up is over.
		for _, c := range []struct {
			run  string
			idle int64
		}{{"observation='unconfirmed'", 0}, {"started_at=now()-interval '31 minutes'", 0}, {"state='failed',observation='unconfirmed',problem='unknown:abandoned',ended_at=now()", 1}} {
			lifecycleSQL(t, e, "UPDATE execution SET "+c.run+" WHERE id=$1", child)
			listed("It waits for the run "+child, true)
			returnIdle(c.run, c.idle)
			lifecycleSQL(t, e, "UPDATE execution SET observation='confirmed',state='preparing',problem=NULL,started_at=now(),ended_at=NULL WHERE id=$1", child)
			listed("It waits for the run "+child, false)
		}
		lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',ended_at=now(),data=$2::jsonb WHERE id=$1", child, string(jsonBytes(doc{"report": doc{"outcome": "succeeded", "summary": "Found the leak"}})))
		result := func(run string) {
			t.Helper()
			write(func(q *Request) error {
				x, err := getExecution(q, run)
				if err != nil {
					return err
				}
				return wake(q, &x, "succeeded")
			})
		}
		result(child)
		with = batch("the run it names has ended", "the run that its work names has ended", "Found the leak")
		finish(with, "succeeded", "")
		// A person asks the bot, and the bot starts a run for it. The result continues his conversation, also when a Problem
		// waits for the same run, and the Problem comes with the next batch.
		var list string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT session_id FROM execution WHERE id=$1", with).Scan(&list); err != nil {
			t.Fatal(err)
		}
		send := func(by, session, text string) (run string) {
			t.Helper()
			q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
			if by != "" {
				q.agent = "execution:" + by
			}
			if _, err := e.app.runOp(q, "message_send", jsonBytes(doc{"sessionId": session, "requestId": newID(), "text": text}), nil); err != nil {
				t.Fatalf("send %q: %v", text, err)
			}
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT execution_id FROM message WHERE text=$1", text).Scan(&run); err != nil {
				t.Fatal(err)
			}
			return run
		}
		run = send("", list, "Why is it slow?")
		asked := newID()
		lifecycleSQL(t, e, "INSERT INTO session(id,created_by_execution_id,created_by_session_id,directed_by,project_id,payload) SELECT $1,$2,id,$4,$5,payload FROM session WHERE id=$3", asked, run, list, testOwnerEmail, project)
		helper := send(run, asked, "Look into it")
		item = raise()
		update("the run for the person", 200, contract.ProblemUpdateRequest{Work: ptr(helper)})
		finish(run, "succeeded", "")
		lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',ended_at=now() WHERE id=$1", helper)
		lifecycleSQL(t, e, "UPDATE problem SET wake_reason='idle' WHERE id=$1", item)
		result(helper)
		var answer string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT concat_ws(',',e.state,coalesce(e.data->>'freshReviewContext','no'),(SELECT wake_reason FROM problem WHERE id=$3)) FROM execution e JOIN message m ON m.execution_id=e.id WHERE e.session_id=$1 AND strpos(m.text,$2)>0", list, helper, item).Scan(&answer); err != nil || answer != "preparing,no,run-ended" {
			t.Errorf("the result for a person: state, fresh and the Problem's wake %s, %v", answer, err)
		}
		// The good end of a fresh writer does not wake the writer that it replaced; any other end does.
		_ = e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { // rolled back
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			task, replaced, writer := newID(), newID(), newID()
			must(exec(q, "INSERT INTO task(id,project_id,title,state,directed_by) VALUES ($1,$2,'Invented','in_progress',$3)", task, project, testOwnerEmail))
			must(exec(q, `INSERT INTO session(id,directed_by,project_id,task_id,payload) SELECT $1,$3,$4,$5,payload || '{"role":"worker"}' FROM session WHERE id=$2`, replaced, list, testOwnerEmail, project, task))
			must(exec(q, `INSERT INTO session(id,created_by_session_id,directed_by,project_id,task_id,payload) SELECT $1,id,directed_by,project_id,task_id,payload || '{"startBaseBranch":"main"}' FROM session WHERE id=$2`, writer, replaced))
			ran := func(session, state, data string) string {
				id := newID()
				must(exec(q, "INSERT INTO execution(id,kind,state,observation,project_id,task_id,session_id,directed_by,started_at,ended_at,data) VALUES ($1,'agent_run',$2::text::execution_state,'confirmed',$3,$4,$5,$6,now(),CASE WHEN $2::text<>'running' THEN now() END,$7::text::jsonb)", id, state, project, task, session, testOwnerEmail, data))
				return id
			}
			ran(replaced, "running", "{}") // a wake waits in the queue behind it
			for _, c := range []struct {
				status, state, data string
				wakes               int
			}{{"completed", "succeeded", `{}`, 0}, {"completed", "succeeded", `{"report":{"outcome":"succeeded"}}`, 0}, {"completed", "succeeded", `{"report":{"outcome":"failed"}}`, 1},
				{"completed", "succeeded", `{"receiptRestoredAt":1}`, 1}, {"failed", "failed", `{}`, 1}, {"stopped", "cancelled", `{}`, 1}} {
				x, err := getExecution(q, ran(writer, c.state, c.data))
				must(err)
				must(wake(q, &x, c.status))
				var wakes int
				must(q.tx.QueryRow(q.ctx(), "SELECT count(*) FROM queued_message WHERE session_id=$1 AND strpos(text,$2)>0", replaced, x.ID).Scan(&wakes))
				if wakes != c.wakes {
					t.Errorf("a fresh writer ended %s with %s: %d wakes of the replaced writer, want %d", c.status, c.data, wakes, c.wakes)
				}
			}
			return errors.New("rolled back")
		})
		lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',ended_at=now() WHERE session_id=$1", list)
		lifecycleSQL(t, e, "UPDATE problem SET wake_reason='idle' WHERE id=$1", item)
		write(func(q *Request) error { // a change replaces the end of a rest
			return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: item, Note: ptr("Changed"), WakeOwner: true})
		})
		with = batch("the Problem of that run", "problem new P-")
		// The start as the host gets it, in a conversation with an earlier native session on this host or on another one.
		lifecycleSQL(t, e, "UPDATE session SET payload=payload || '{\"nativeSessionId\":\"earlier-native\"}' WHERE id=(SELECT session_id FROM execution WHERE id=$1)", with)
		for _, c := range []struct {
			fresh  bool
			last   string
			native string
			batch  bool // the earlier native session is the one of a batch
		}{{true, "outcome-host", "", false}, {true, "earlier-host", "", false}, {false, "outcome-host", "earlier-native", false}, {false, "outcome-host", "", true}} {
			_ = e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { // rolled back
				if c.batch {
					if _, err := q.tx.Exec(q.ctx(), "UPDATE session SET payload=payload || jsonb_build_object('nativeSessions',jsonb_build_object('k',jsonb_build_object('nativeSessionId','earlier-native','executionId',$1::text))) WHERE id=(SELECT session_id FROM execution WHERE id=$1)", with); err != nil {
						t.Fatal(err)
					}
				}
				x, err := executionGetAs[dispatchExecution](q, with)
				if err != nil {
					t.Fatal(err)
				}
				x.FreshContext, x.Dispatch.Last = c.fresh, &c.last
				start, err := e.app.startCommand(q, &x, "outcome-host", nil)
				var p contract.StartPayload
				if err := errors.Join(err, lenientDecode(start.Payload, &p)); err != nil {
					t.Fatal(err)
				}
				if deref(p.NativeSessionId) != c.native || c.fresh && (len(p.Fork) > 0 || deref(p.Text) != deref(x.Dispatch.Input)) || c.batch && !strings.Contains(string(jsonBytes(p)), "question ask-duty on task none") {
					t.Errorf("start after a run on %s, fresh %v: native session %q, fork %v, text %q", c.last, c.fresh, deref(p.NativeSessionId), p.Fork, deref(p.Text))
				}
				instructions := deref(p.Instructions)
				if strings.Count(instructions, "\n# fdesign\n") != 1 || !strings.Contains(instructions, "Fork the retained design") ||
					strings.Contains(instructions, "# Fleet fdesign workflow") {
					t.Errorf("non-Fleet start after a run on %s, fresh %v: missing, duplicate or out-of-scope fdesign instructions", c.last, c.fresh)
				}
				return errors.New("rolled back")
			})
		}
		// A bot moves to another harness with a history longer than a model reads: the packet keeps the newest turns and says
		// where the others are. When a first turn was refused as too long all the same, the next one starts afresh.
		_ = e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { // rolled back
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			var sid string
			must(q.tx.QueryRow(q.ctx(), "SELECT session_id FROM execution WHERE id=$1", with).Scan(&sid))
			must(exec(q, "UPDATE message SET text=repeat('old ',20000) || 'end of ' || execution_id WHERE session_id=$1", sid))
			must(exec(q, "UPDATE execution SET state='failed',ended_at=now(),problem='harness result error: Prompt is too long' WHERE id=$1", with))
			must(exec(q, "UPDATE session SET payload=payload || '{\"agentConfig\":{\"id\":\"pm\",\"harness\":\"codex\"}}' WHERE id=$1", sid))
			_, err := applySessionTransition(q, agentTransitionArgs{SessionID: sid, ProfileID: "fleet-ops"}, true)
			must(err)
			s, err := sessionByID(q, sid)
			must(err)
			h, err := handoffGet(q, s.PendingHandoffID)
			must(err)
			if h.Strategy != "full_thread_summary" || len([]rune(h.Text)) <= hostMoveRunes {
				t.Errorf("the stored packet: %s, %d characters", h.Strategy, len([]rune(h.Text)))
			}
			startNext := func(name string, want ...string) {
				t.Helper()
				next, err := executionGetAs[dispatchExecution](q, with)
				must(err)
				next.ID, next.FreshContext, next.HandoffID, next.Dispatch.Last = newID(), false, "", ptr("outcome-host")
				must(exec(q, "INSERT INTO execution(id,kind,state,observation,project_id,session_id,directed_by,started_at,data) SELECT $2,kind,'preparing',observation,project_id,session_id,directed_by,now(),data-'handoffId' FROM execution WHERE id=$1", with, next.ID))
				start, err := e.app.startCommand(q, &next, "outcome-host", nil)
				var p contract.StartPayload
				must(errors.Join(err, lenientDecode(start.Payload, &p)))
				packet, _, _ := strings.Cut(deref(p.Text), "\n\nCurrent request:\n")
				for _, w := range append(want, "end of "+with) {
					if p.NativeSessionId != nil || len([]rune(packet)) > hostMoveRunes || !strings.Contains(packet, w) {
						t.Errorf("%s: no %q, native session %q, packet of %d characters: %.60q", name, w, deref(p.NativeSessionId), len([]rune(packet)), packet)
					}
				}
			}
			older := `key {"session": "` + sid + `"}`
			startNext("start on another harness", "Fleet context handoff (full_thread_summary)", older)
			// That handoff went out with the failed run, which reported the native session.
			must(exec(q, "UPDATE execution SET data=data - 'freshReviewContext' || jsonb_build_object('handoffId',$2::text) WHERE id=$1", with, h.ID))
			s, err = sessionByID(q, sid)
			must(err)
			s.PendingHandoffID, s.NativeSessionID = "", "overfull"
			s.NativeSessions = map[string]agentNative{s.continuationKey(): {NativeSessionID: "overfull", ExecutionID: with}}
			must(sessionPut(q, &s))
			startNext("start after a refused first turn", "Fleet context handoff (native_reset)", older)
			// The host released the directory of a session without a worktree, and with it the native session's account marker.
			must(exec(q, "UPDATE execution SET state='succeeded',problem=NULL,host_id='outcome-host',started_at=now()-interval '1 hour' WHERE id=$1", with))
			must(exec(q, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,payload)
				VALUES ('release-teardown',$1,$2,'outcome-host','teardown','completed','{"payload":{"releaseWorkspace":true}}')`, with, sid))
			for n, c := range []struct {
				command, detail string
				gone            bool
			}{{"other-teardown", "", false}, {"release-teardown", "directory-kept", false}, {"release-teardown", "", true}} {
				seq := 1000000 + n
				must(exec(q, `INSERT INTO event(id,delta,execution_id,session_id,event_seq,type,at,payload)
					VALUES ($1,false,$2,$3,$4,'teardown',now(),$5)`, fmt.Sprintf("event:%s:%s-%d", with, c.command, seq), with, sid, seq,
					string(jsonBytes(doc{"data": doc{"removed": false, "reason": "no-worktree", "detail": c.detail}}))))
				gone, err := q.db().DispWorktreeRemoved(q.ctx(), db.DispWorktreeRemovedParams{SessionID: sid, ReportedBy: with, HostID: "outcome-host"})
				if must(err); gone != c.gone {
					t.Errorf("no worktree at %s, detail %q: directory gone %v", c.command, c.detail, gone)
				}
			}
			startNext("start after the session's directory was released", "Fleet context handoff (native_reset)", "whose worktree was removed")
			return errors.New("rolled back")
		})
		// A long list is several conversations, the most serious first; what does not fit keeps its wake.
		lifecycleSQL(t, e, "UPDATE problem SET state='closed',closed_at=now(),close_reason='fixed' WHERE owner_bot_id='outcome-bot'")
		finish(with, "succeeded", "")
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,owner_bot_id,severity,wake_reason) SELECT 'long-' || n,'problem:invented:long-' || n,
			'direct',$1,repeat('Invented ',40),'{}','outcome-bot',CASE n WHEN 30 THEN 'critical' ELSE 'normal' END,'new' FROM generate_series(1,30) n`, project)
		var watched string
		conversations, left := 0, 30
		for ; left > 0 && conversations < 30; conversations++ {
			run := batch("a long list", "new problem")
			lifecycleSQL(t, e, "UPDATE problem SET phase='watching' WHERE owner_bot_id='outcome-bot' AND given_to=$1", run) // its outcome
			finish(run, "succeeded", "")
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FILTER (WHERE phase='new'),coalesce(string_agg(id,',' ORDER BY id) FILTER (WHERE phase='watching'),'') FROM problem WHERE id LIKE 'long-%'").Scan(&left, &watched); err != nil {
				t.Fatal(err)
			}
			if conversations == 0 && (!strings.Contains(watched, "long-30") || strings.Contains(watched, "long-29")) {
				t.Errorf("the first batch of a long list: %s", watched)
			}
		}
		if left > 0 || conversations < 2 {
			t.Errorf("a long list: %d conversations, %d Problems left", conversations, left)
		}
		lifecycleSQL(t, e, "UPDATE problem SET state='closed',closed_at=now(),close_reason='fixed' WHERE owner_bot_id='outcome-bot'")
		lifecycleSQL(t, e, "UPDATE question SET state='withdrawn' WHERE id='ask-duty'")
		lifecycleSQL(t, e, "INSERT INTO question(id,kind,project_id,text,asked_by,state,addressed_to) SELECT 'ask-' || n,'operator_decision',$1,repeat('Which way? ',30),'fleet','open','bot:outcome-bot' FROM generate_series(1,40) n", project)
		// Critical Problems come before the questions, the others after them; what waits longest has a place all the same.
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,owner_bot_id,severity,wake_reason,opened_at) SELECT 'mixed-' || n,'problem:invented:mixed-' || n,
			'direct',$1,'Mixed ' || n,'{}','outcome-bot',CASE n WHEN 1 THEN 'critical' ELSE 'normal' END,'new',now()-make_interval(days=>n) FROM generate_series(0,2) n`, project)
		many := batch("many questions", `"Mixed 1"`, "question ask-", `"Mixed 2"`)
		var items int
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*)+100*(SELECT count(*) FROM problem WHERE given_to=$1) FROM question WHERE data->>'batchRun'=$1", many).Scan(&items); err != nil || items <= 200 || items >= 240 {
			t.Errorf("many questions and three Problems: %d (100 for a Problem) in the first batch, %v", items, err)
		}
		finish(many, "succeeded", "")
		lifecycleSQL(t, e, "UPDATE question SET state='withdrawn' WHERE id LIKE 'ask-%'")
		lifecycleSQL(t, e, "UPDATE problem SET state='closed',closed_at=now(),close_reason='fixed' WHERE owner_bot_id='outcome-bot'")
		// The run-rate breaker knows the usual rate from before a pause of any length, and a burst that it stopped is none.
		lifecycleSQL(t, e, "UPDATE execution SET started_at=now()-interval '90 days',data=data-'createdAt' WHERE bot_id='outcome-bot'")
		burst := func(name string, want bool) {
			t.Helper()
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,bot_id,directed_by,started_at,ended_at,data)
				SELECT gen_random_uuid()::text,'agent_run','succeeded','confirmed',$1,'outcome-bot',$2,now()-interval '1 minute',now(),'{}' FROM generate_series(1,50)`, project, testOwnerEmail)
			write(func(q *Request) error { return botBreaker(q, time.Now()) })
			var paused bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT paused FROM bot WHERE id='outcome-bot'").Scan(&paused); err != nil || paused != want {
				t.Errorf("%s: paused %v, %v, want %v", name, paused, err, want)
			}
		}
		burst("50 runs an hour after a long pause, as before it", false)
		lifecycleSQL(t, e, "UPDATE execution SET bot_id=NULL WHERE bot_id='outcome-bot'")
		burst("a burst without a history", true)
		lifecycleSQL(t, e, "UPDATE execution SET started_at=now()-interval '3 hours' WHERE bot_id='outcome-bot'")
		lifecycleSQL(t, e, "UPDATE audit_log SET at=now()-interval '170 minutes' WHERE target='bot:outcome-bot' AND field='paused'")
		lifecycleSQL(t, e, "UPDATE problem SET state='closed',closed_at=now(),close_reason='fixed' WHERE cause='burst:outcome-bot'")
		lifecycleSQL(t, e, "UPDATE bot SET paused=false,paused_by=NULL WHERE id='outcome-bot'")
		burst("the same burst again", true)
		lifecycleSQL(t, e, "UPDATE bot SET paused=true,paused_at=now() WHERE id='outcome-bot'")
		lifecycleSQL(t, e, "UPDATE problem SET state='closed',closed_at=now(),close_reason='fixed' WHERE cause='burst:outcome-bot'")

		// A normal repeat waits for its measured clearing time. New evidence and critical returns wake immediately.
		for _, c := range []struct {
			name, run string
			severity  contract.ProblemSeverity
			immediate bool
		}{
			{"first", "run-1", "", true},
			{"same evidence", "run-1", "", false},
			{"same evidence again", "run-1", "", false},
			{"new evidence", "run-2", "", true},
			{"critical", "run-2", contract.ProblemSeverityCritical, true},
		} {
			p := Problem{Cause: "problem:invented:repeat-latency", Rule: "repeat-latency", ProjectID: project,
				Text: "Latency", Severity: c.severity, Data: doc{"executionId": c.run}}
			var id string
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) (err error) {
				id, err = problemRaiseID(q, "rules", p)
				return err
			}); err != nil {
				t.Fatal(c.name, err)
			}
			check := func(want bool) {
				t.Helper()
				if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
					rows, err := q.db().ProblemWakeFamilies(q.ctx(), []string{id})
					if (len(rows) != 0) != want {
						t.Errorf("%s: eligible %t, want %t", c.name, len(rows) != 0, want)
					}
					return err
				}); err != nil {
					t.Fatal(c.name, err)
				}
			}
			check(c.immediate)
			if !c.immediate {
				if err := e.app.decidePendingFilters(e.ctx); err != nil {
					t.Fatal(c.name, err)
				}
				check(false)
				lifecycleSQL(t, e, "UPDATE problem SET phase_at=phase_at-interval '11 minutes' WHERE id=$1", id)
				if err := e.app.decidePendingFilters(e.ctx); err != nil {
					t.Fatal(c.name, err)
				}
				check(true)
			}
			lifecycleSQL(t, e, "UPDATE problem SET opened_at=opened_at-interval '10 minutes' WHERE id=$1", id)
			lifecycleSQL(t, e, "UPDATE audit_log a SET at=at-interval '10 minutes' FROM problem p WHERE p.id=$1 AND a.target='problem:P-' || p.seq AND a.field='open' AND a.seq=(SELECT max(h.seq) FROM audit_log h WHERE h.target=a.target AND h.field='open')", id)
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return problemsCloseIDs(q, []string{id}, "cleared") }); err != nil {
				t.Fatal(c.name, err)
			}
		}

		write(func(q *Request) error {
			ids := []string{}
			for _, kind := range []string{"delivery", "reply"} {
				id, err := problemRaiseID(q, "task-recovery", Problem{Cause: taskRecoveryCause(openTask, kind),
					ProjectID: project, Text: kind, Data: doc{"taskId": openTask}, Owner: "outcome-bot"})
				if err != nil {
					return err
				}
				ids = append(ids, id)
			}
			rows, err := q.db().ProblemWakeFamilies(q.ctx(), ids[:1])
			if err != nil || len(rows) != 1 || !strings.Contains(rows[0].Reasons, `"reply"`) {
				t.Fatalf("task wake omitted the other open reason: %+v, %v", rows, err)
			}
			if err := q.db().ProblemQuietWake(q.ctx(), ids[:1]); err != nil {
				return err
			}
			if rows, err := q.db().ProblemWakeFamilies(q.ctx(), ids[1:]); err != nil || len(rows) != 0 {
				t.Fatalf("second wake while the first reason is open: %+v, %v", rows, err)
			}
			if err := q.db().ProblemQuietWake(q.ctx(), ids[1:]); err != nil {
				return err
			}
			if rows, err := q.db().ProblemWakeFamilies(q.ctx(), ids); err != nil || len(rows) != 1 || rows[0].ID != ids[0] {
				t.Fatalf("multiple reasons already woken: %+v, %v", rows, err)
			}
			if err := problemsCloseIDs(q, ids[:1], "cleared"); err != nil {
				return err
			}
			if rows, err := q.db().ProblemWakeFamilies(q.ctx(), ids[1:]); err != nil || len(rows) != 1 {
				t.Fatalf("remaining reason after close: %+v, %v", rows, err)
			}
			return problemsCloseIDs(q, ids[1:], "cleared")
		})

		// The history of a Problem keeps its first opening and why a person or a bot closed it. A deleted project gets no
		// Problem, and the pass that raised it goes on.
		lifecycleSQL(t, e, "INSERT INTO definition(kind,id,path,head,ever_shipped,access_version,deleted_at) VALUES ('project','invented-gone','invented-gone',1,false,1,now())")
		ids := map[string]string{}
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			for _, p := range []Problem{{Cause: "problem:invented:gone", ProjectID: "invented-gone", Text: "Gone"},
				{Cause: "problem:invented:fixed", ProjectID: project, Text: "First"}, {Cause: "problem:invented:repeat", ProjectID: project, Text: "Second"}} {
				id, err := problemRaiseID(q, "direct", p)
				if err != nil {
					return err
				}
				ids[p.Text] = id
			}
			return nil
		}); err != nil || ids["Gone"] != "" || ids["First"] == "" || ids["Second"] == "" {
			t.Fatalf("raised %v, %v", ids, err)
		}
		for _, c := range []struct {
			text, want string
			body       doc
		}{
			{"Second", "open/new/Second close/duplicate/Duplicate of P-", doc{"close": "duplicate", "duplicateOf": ids["First"]}},
			{"First", "open/new/First close/fixed/Released in 7-1", doc{"close": "fixed", "note": "Released in 7-1"}},
		} {
			c.body["id"] = ids[c.text]
			if code, reply := e.callJSON(t, "POST", "/api/ops/problem_update", c.body, e.ownerHeaders()); code != 200 {
				t.Errorf("close %s: %d %v", c.text, code, reply)
			}
			var got string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(string_agg(concat_ws('/', a.field, a.value->>0, a.payload->>'reason'), ' ' ORDER BY a.seq), '')
				FROM audit_log a JOIN problem p ON a.target='problem:P-' || p.seq WHERE p.id=$1 AND a.field IN ('open','close')`, ids[c.text]).Scan(&got); err != nil || !strings.HasPrefix(got, c.want) {
				t.Errorf("history %q, %v, want %q", got, err, c.want)
			}
		}
	})

	t.Run("bot controls", func(t *testing.T) {
		own, other := newID(), newID()
		settings := doc{"name": "Invented", "purpose": "", "profileId": "pm", "instructions": "", "soul": ""}
		for _, bot := range []string{own, other} {
			e.opInto(t, "bot_settings_save", doc{"projectId": "specq", "botId": bot, "baseRevision": 0, "settings": settings}, e.ownerHeaders(), &doc{})
		}
		seed := func(sessionBot, bot, worksFor, task string) string {
			session, run := newID(), newID()
			if task != "" {
				lifecycleTask(t, e, task, session, run, "running")
			} else {
				lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,subject) VALUES ($1,$2,$1)`, session, testOwnerEmail)
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,started_at) VALUES ($1,'agent_run','running','confirmed',$2,now())`, run, session)
			}
			lifecycleSQL(t, e, `UPDATE session SET project_id='specq', bot_id=nullif($2,'') WHERE id=$1`, session, sessionBot)
			lifecycleSQL(t, e, `UPDATE execution SET project_id='specq', bot_id=nullif($2,''), works_for_bot_id=nullif($3,'') WHERE id=$1`, run, bot, worksFor)
			return run
		}
		otherRun, card, trigger := seed(other, other, "", ""), newID(), newID()
		e.opInto(t, "trigger_save", doc{"id": trigger, "botId": own, "baseRevision": 0, "settings": doc{"name": "Invented", "text": "", "when": "manual", "ifChanged": []string{}, "enabled": true}}, e.ownerHeaders(), &doc{})
		var schedule, elsewhere contract.ScheduleViewReply
		e.opInto(t, "schedule_view", doc{}, e.ownerHeaders(), &schedule)
		e.opInto(t, "schedule_view", doc{"projectId": "invented-elsewhere"}, e.ownerHeaders(), &elsewhere)
		listed := func(r contract.ScheduleRow) bool { return deref(r.TriggerId) == trigger }
		if i := slices.IndexFunc(schedule.Rows, listed); i < 0 || schedule.Rows[i].When != "On demand" || schedule.Rows[i].Group != contract.ScheduleGroupRepeating || deref(schedule.Rows[i].Open) != "/library/bots/"+own || strings.Contains(deref(schedule.Rows[i].SetBy), "@") || slices.ContainsFunc(elsewhere.Rows, listed) {
			t.Fatalf("schedule_view lists the saved trigger once, and not under another project: %+v / %+v", schedule.Rows, elsewhere.Rows)
		}
		// A trigger with one time: it stands under Next, fires once from its time on, also after a stop of Fleet, and says so.
		once, onceAt := newID(), time.Now().Add(48*time.Hour).UTC().Truncate(time.Second)
		onceSettings := func(at time.Time) doc {
			return doc{"id": once, "botId": own, "baseRevision": 0, "settings": doc{"name": "Invented once", "text": "", "when": "at", "at": at.Format(time.RFC3339), "ifChanged": []string{}, "enabled": true}}
		}
		if code, reply := e.callJSON(t, "POST", "/api/ops/trigger_save", onceSettings(onceAt.Add(-72*time.Hour)), e.ownerHeaders()); code != 400 {
			t.Errorf("a time that has passed is refused: %d %v", code, reply)
		}
		e.opInto(t, "trigger_save", onceSettings(onceAt), e.ownerHeaders(), &doc{})
		e.opInto(t, "schedule_view", doc{}, e.ownerHeaders(), &schedule)
		if i := slices.IndexFunc(schedule.Rows, func(r contract.ScheduleRow) bool { return deref(r.TriggerId) == once }); i < 0 || schedule.Rows[i].Group != contract.ScheduleGroupNext ||
			!strings.HasPrefix(schedule.Rows[i].When, "Once, ") || deref(schedule.Rows[i].NextAt) != onceAt.Format(time.RFC3339Nano) {
			t.Errorf("schedule_view lists the one-time trigger under Next with its time: %+v", schedule.Rows)
		}
		// A served one-time trigger changed to daily fires again: its old slot does not block the days.
		lifecycleSQL(t, e, `UPDATE trigger SET last_slot='at:1' WHERE id=$1`, once)
		var daily contract.TriggerSaveReply
		e.opInto(t, "trigger_save", doc{"id": once, "baseRevision": 1, "settings": doc{"when": "daily", "dailyTime": "09:00", "dailyZone": "UTC"}}, e.ownerHeaders(), &daily)
		if daily.Trigger.NextAt == nil {
			t.Errorf("a served one-time trigger saved as daily has a next time: %+v", daily.Trigger)
		}
		// An entry that calls an operation: operation and input are checked at save; one call is made as whoever saved the
		// entry last; an input the operation no longer accepts shows as a failure; Fleet itself calls only its own jobs,
		// and a saver that is neither a person nor a run calls nothing.
		entry := newID()
		caller := func(op string, input doc) doc {
			return doc{"id": entry, "baseRevision": 0, "settings": doc{"name": "Invented entry", "text": "", "when": "manual", "ifChanged": []string{}, "enabled": true, "op": op, "opInput": input}}
		}
		for _, bad := range []doc{caller("task_create", nil), caller("task_create", doc{"projectId": "specq", "title": 7}), caller("price_refresh", doc{}), caller("fleet_job", doc{"job": "invented"})} {
			if code, reply := e.callJSON(t, "POST", "/api/ops/trigger_save", bad, e.ownerHeaders()); code != 400 {
				t.Errorf("an entry with a wrong operation or input is refused at save: %d %v", code, reply)
			}
		}
		e.opInto(t, "trigger_save", caller("task_create", doc{"projectId": "specq", "title": "Invented task from an entry", "expectedOutcome": "Invented outcome"}), e.ownerHeaders(), &doc{})
		lifecycleSQL(t, e, `UPDATE execution SET directed_by=$2 WHERE id=$1`, otherRun, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO person(email,name,roles) SELECT 'site-agents','site-agents',roles FROM person WHERE email=$1`, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO person_grant(email,object_kind,object_id) VALUES ('site-agents','*','')`)
		for _, c := range []struct {
			change, saver string
			tasks         int
			failure       string
		}{
			{"", "", 1, ""},
			{"", "site-agents", 2, ""}, // a login without an address, as the entries of TGT-27 were saved: the task is made
			{`{"projectId":"specq"}`, "", 2, "title"},
			{`{"projectId":"specq","title":"Invented task from an entry"}`, "fleet", 2, "Fleet itself calls only its own jobs"},
			{`{"job":"daily-summary"}`, "invented-machine", 2, "cannot call an operation"},
		} {
			if c.change != "" {
				lifecycleSQL(t, e, `UPDATE trigger SET op_input=$2::jsonb, op=CASE WHEN $2::jsonb ? 'job' THEN 'fleet_job' ELSE 'task_create' END WHERE id=$1`, entry, c.change)
			}
			if c.saver != "" {
				lifecycleSQL(t, e, `UPDATE audit_log SET actor=$2 WHERE target='trigger:'||$1 AND field='revision'`, entry, c.saver)
			}
			err := triggerCall(e.ctx, e.app, entry, time.Now(), true)
			var made, lines int
			var failed string
			if read := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM task WHERE title='Invented task from an entry'), coalesce(last_error,''),
				(SELECT count(*) FROM audit_log WHERE target='trigger:'||$1 AND field='called') FROM trigger WHERE id=$1`, entry).Scan(&made, &failed, &lines); err != nil || read != nil ||
				made != c.tasks || (c.failure == "") != (failed == "") || !strings.Contains(failed, c.failure) || lines == 0 {
				t.Errorf("a call of the entry with %q saved by %q: %d tasks, failure %q, %d audit lines, %v, %v; want %d and %q", c.change, c.saver, made, failed, lines, err, read, c.tasks, c.failure)
			}
		}
		lifecycleSQL(t, e, `DELETE FROM person_grant WHERE email='site-agents'`)
		lifecycleSQL(t, e, `DELETE FROM person WHERE email='site-agents'`)
		// Each time of an entry is its own request, whatever requestId was saved: the second firing sends a second
		// message, and one time repeated sends nothing twice.
		var talk string
		readErr := e.ownerStore.pool.QueryRow(e.ctx, `SELECT session_id FROM execution WHERE id=$1`, otherRun).Scan(&talk)
		sender := newID()
		e.opInto(t, "trigger_save", doc{"id": sender, "baseRevision": 0, "settings": doc{"name": "Invented sender", "text": "", "when": "manual", "ifChanged": []string{}, "enabled": true,
			"op": "message_send", "opInput": doc{"sessionId": talk, "text": "Invented entry message", "requestId": "invented-saved"}}}, e.ownerHeaders(), &doc{})
		for range 2 {
			readErr = cmp.Or(readErr, triggerCall(e.ctx, e.app, sender, time.Now(), true))
		}
		var sent int
		readErr = cmp.Or(readErr, e.ownerStore.pool.QueryRow(e.ctx, `SELECT fires FROM trigger WHERE id=$1 AND last_error IS NULL`, sender).Scan(&sent))
		first, same, next := withRequestID("message_send", []byte(`{"requestId":"invented-saved"}`), "entry:x:1"), withRequestID("message_send", nil, "entry:x:1"), withRequestID("message_send", nil, "entry:x:2")
		if readErr != nil || sent != 2 || string(first) != string(same) || string(first) == string(next) || strings.Contains(string(first), "invented-saved") {
			t.Errorf("two firings of a message entry: %v, %d calls; request of one time %s / %s, of the next %s", readErr, sent, first, same, next)
		}
		// Through an entry a run reaches what it reaches by calling the operation itself: not another agent's conversation.
		foreign := newID()
		lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,subject,project_id) VALUES ($1,$2,$1,'specq')`, foreign, testOwnerEmail)
		for to, refused := range map[string]bool{foreign: true, talk: false} {
			err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				q.person, q.agent = e.app.peopleSnapshot().person(testOwnerEmail), "execution:"+otherRun
				_, err := boundAsAgent(q, "message_send", jsonBytes(doc{"sessionId": to, "text": "Invented"}))
				return err
			})
			if got := err != nil && strings.Contains(err.Error(), "Session belongs to another agent"); got != refused {
				t.Errorf("a run's message entry to %s: %v, refused %v", to, err, refused)
			}
		}
		// A daily time missed while Fleet stood still is served once, late, also after midnight: only the last missed one,
		// none from before the entry was made or changed, and no day twice (a bot's wake too). "Wait until" holds it.
		day := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
		for _, c := range []struct {
			at    time.Duration
			last  string
			since time.Time
			wait  time.Duration
			slot  string
		}{
			{10 * time.Minute, "2026-03-08", day.AddDate(0, 0, -7), 0, "2026-03-09"},
			{20 * time.Minute, "2026-03-09", day.AddDate(0, 0, -7), 0, ""},
			{9 * time.Hour, "2026-03-09", day.AddDate(0, 0, -7), 0, "2026-03-10"},
			{10 * time.Hour, "2026-03-10", day.AddDate(0, 0, -7), 0, ""},
			{10 * time.Hour, "2026-03-07", day.AddDate(0, 0, -7), 0, "2026-03-10"},
			{10 * time.Minute, "", day.Add(-time.Hour), 0, ""},
			{10 * time.Minute, "2026-03-08", day.AddDate(0, 0, -7), time.Hour, ""},
			{2 * time.Hour, "2026-03-08", day.AddDate(0, 0, -7), time.Hour, "2026-03-09"},
		} {
			daily := db.Trigger{Enabled: true, WhenKind: "daily", DailyTime: "09:00", DailyZone: "UTC", LastSlot: c.last, EffectiveSince: c.since}
			if c.wait > 0 {
				daily.NextAt = ptr(day.Add(c.wait))
			}
			if slot, due := triggerDue(daily, day.Add(c.at)); due != (c.slot != "") || due && slot != c.slot {
				t.Errorf("a daily entry at %v after %q, waiting %v: slot %q, due %v; want %q", c.at, c.last, c.wait, slot, due, c.slot)
			}
		}
		armed := db.Trigger{Enabled: true, WhenKind: "at", NextAt: &onceAt}
		slot, early := triggerDue(armed, onceAt.Add(-time.Second))
		_, late := triggerDue(armed, onceAt.Add(6*time.Hour)) // Fleet stood still over the time
		served := armed
		served.LastSlot = slot
		_, again := triggerDue(served, onceAt.Add(6*time.Hour))
		if early || !late || again || triggerNext(served, onceAt) != nil || !ranLate(onceAt, onceAt.Add(6*time.Hour)) || ranLate(onceAt, onceAt) {
			t.Errorf("one time: early %v, after a stop %v, again %v", early, late, again)
		}
		ask := func(id, data string) {
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,text,project_id,state,data) VALUES ($1,'operator_decision','Invented','specq','open',$2::text::jsonb)`, id, data)
		}
		budget, lab, authority := newID(), newID(), newID()
		ask(card, `{"approval":{"action":"live-deploy"}}`)
		ask(budget, `{"budgetAsk":{"budgetId":"unknown","limit":500}}`)
		ask(lab, `{"experimentId":"unknown","budget":{}}`)
		ask(authority, `{"deliveryAuthority":{"authority":"review_approval"},"deliveryPolicy":"invented","problemId":"unknown"}`)
		var stored string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT r.content FROM definition_revision r JOIN definition d ON d.kind=r.kind AND d.id=r.id AND d.head=r.revision WHERE d.kind='project' AND d.id='specq'`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		project := func(key string, value any) doc { // a save with an old base: the refusal comes first, and nothing is saved
			var content doc
			if err := json.Unmarshal([]byte(stored), &content); err != nil {
				t.Fatal(err)
			}
			content["settings"].(map[string]any)[key] = value
			return doc{"projectId": "specq", "requestId": newID(), "baseRevision": 99, "content": content}
		}
		// started: a run as Fleet inserts it, without a word about the bot. A new conversation, or that of another run.
		started := func(x doc, parent string, from starter) string {
			id, session := newID(), newID()
			lifecycleSQL(t, e, `INSERT INTO session(id,task_id,directed_by,created_by_execution_id) VALUES ($1,$2,$3,nullif($4,''))`, session, x["taskId"], testOwnerEmail, parent)
			for k, v := range map[string]any{"id": id, "sessionId": session, "state": "running", "projectId": "specq", "startedAt": 1} {
				if _, given := x[k]; !given {
					x[k] = v
				}
			}
			if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
				if x["kind"] == "pipeline_run" {
					_, err := insertExecution(q, x, from)
					return err
				}
				if err := executionPut(q, &x); err == nil || !strings.Contains(err.Error(), "nobody is named as its starter") {
					t.Errorf("a run without a starter: %v", err)
				}
				return executionStart(q, from, &x)
			}); err != nil {
				t.Fatal(err)
			}
			return id
		}
		botRun, fleet, bot := seed(own, own, "", ""), starter{"fleet:wake"}, func(run string) starter { return goesOnWith(run, fleetWake) }
		foreignTask := func(creator string) string { // in another project than the bot's too
			id := newID()
			lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,directed_by,created_by_execution_id) VALUES ($1,'desiign',$1,'in_progress',$2,nullif($3,''))`, id, testOwnerEmail, creator)
			return id
		}
		foreignWorker := started(doc{"taskId": foreignTask(botRun), "projectId": "desiign"}, "", fleet)
		pipelineRun := started(doc{"kind": "pipeline_run", "parentExecutionId": foreignWorker}, "", bot(foreignWorker))
		person := func(x doc) string { return started(x, "", starter{testOwnerEmail}) }
		lent := foreignTask("")
		taken := started(doc{"taskId": lent}, botRun, bot(botRun))
		sessionOf := func(run string) (id string) {
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT session_id FROM execution WHERE id=$1`, run).Scan(&id); err != nil {
				t.Fatal(err)
			}
			return id
		}
		opened := sessionOf(taken)
		lifecycleSQL(t, e, `INSERT INTO bot_task(bot_id,task_id,project_id,link_kind,created_by) VALUES ($1,$2,'desiign','managed','invented')`, own, lent)
		// A run that the bot's message started in a person's conversation, and what goes on from it there.
		lastly := started(doc{"taskId": foreignTask(seed("", "", "", "")), "projectId": "desiign"}, "", bot(botRun))
		there := sessionOf(lastly)
		lifecycleSQL(t, e, `UPDATE session SET project_id='desiign' WHERE id=$1`, there)
		const machine, outside = "site-agents", "agent-connection:invented" // logins without an e-mail address: the coordinator's and an outside agent of the owner
		lifecycleSQL(t, e, `INSERT INTO person(email,name,roles) SELECT $1,$1,roles FROM person WHERE email=$2`, machine, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO person_grant(email,object_kind,object_id) VALUES ($1,'*','')`, machine)
		as := func(who string) *Request { // a run or a login; "" for Fleet's own request
			if who == "" {
				return backgroundRequest(e.ctx, e.app, nil)
			}
			q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
			switch who {
			case testOwnerEmail:
			case machine:
				q.person = &Person{Email: machine, AccessCommonName: "invented.access", Roles: q.person.Roles, Grants: []personGrant{{Kind: "*"}}}
			case outside:
				q.agent = who
			default:
				q.agent = "execution:" + who
			}
			return q
		}
		saved := func(run, session string) string { // a trigger by the clock
			q, id := as(run), newID()
			if _, err := e.app.runOp(q, "trigger_save", jsonBytes(doc{"id": id, "sessionId": session, "baseRevision": 0, "settings": doc{"name": "Invented", "text": "Invented", "when": "every", "everyMs": 3600000, "ifChanged": []string{}, "enabled": true}}), nil); err != nil {
				t.Fatal(err)
			}
			return id
		}
		in := func(session string, act func(q *Request) error) func(q *Request) error { // act in its transaction
			return func(q *Request) error {
				return e.app.store.Write(e.ctx, q, []string{GLOBAL, DISPATCH, "session:" + session}, act)
			}
		}
		// turn: the run that act starts in an idle conversation, or, queued, once its message leaves the queue.
		turn := func(session, queued string, q *Request, act func(q *Request) error) (id string) {
			t.Helper()
			state := map[bool]string{true: "running", false: "succeeded"}[queued != ""]
			end := func(state string) {
				lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', observation='confirmed', ended_at=now() WHERE session_id=$1 AND state<>'succeeded'`, session)
				lifecycleSQL(t, e, `UPDATE execution SET state=$2::execution_state WHERE id=(SELECT id FROM execution WHERE session_id=$1 ORDER BY seq DESC LIMIT 1)`, session, state)
			}
			end(state)
			if err := act(q); err != nil {
				t.Fatal(err)
			}
			if queued != "" {
				lifecycleSQL(t, e, queued, session)
				end("succeeded")
				if err := in(session, func(q *Request) error { return agentPromoteOnly(q, session) })(as("")); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM execution WHERE session_id=$1 AND state='preparing'`, session).Scan(&id); err != nil {
				t.Fatal(err)
			}
			return id
		}
		const kept = `UPDATE queued_message SET state=state WHERE session_id=$1`
		const older = `UPDATE queued_message SET payload=payload-'startedBy' WHERE session_id=$1` // as an older release queued it
		open, posts := sessionOf(seed("", "", "", newID())), int64(0)
		posted := func(queued, run string) string { // a board post that wakes a person's conversation
			lifecycleSQL(t, e, `UPDATE session SET project_id='specq' WHERE id=$1`, open)
			return turn(open, queued, as(run), func(q *Request) error {
				posts++
				return boardWakeTarget(q, contract.BoardScopeKindSession, open, posts, open, "Invented")
			})
		}
		fired := func(trigger, session, by string) string {
			return turn(session, "", as(by), in(session, func(q *Request) error {
				row, err := q.db().TriggerGet(q.ctx(), trigger)
				if err != nil {
					return err
				}
				target, err := triggerTargetOfRow(q, row)
				if err == nil {
					_, err = triggerSendOne(q, row, target, newID(), nil, "", time.Now(), by != "")
				}
				return err
			}))
		}
		recovered := func(run, reason, opener string) string { // a person's task, in a conversation that opener's run opened
			task, session := newID(), newID()
			lifecycleTask(t, e, task, session, newID(), "succeeded")
			lifecycleSQL(t, e, `UPDATE task SET project_id='specq' WHERE id=$1`, task)
			lifecycleSQL(t, e, `UPDATE session SET project_id='specq', created_by_execution_id=nullif($2,'') WHERE id=$1`, session, opener)
			return turn(session, "", as(run), in(session, func(q *Request) error {
				row, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				s, err := sessionLocked(q, session)
				defer sendsPersonDecision(q)()
				if err == nil {
					_, err = admitTaskRecoveryTurn(q, row, &s, db.TaskRecovery{TaskID: task}, nil, reason, "")
				}
				return err
			}))
		}
		retried := func(task string) string { // the follow-up that a person's Retry on the failed task creates
			question := newID()
			lifecycleSQL(t, e, `UPDATE task SET state='failed' WHERE id=$1`, task)
			lifecycleSQL(t, e, `UPDATE execution SET state='failed', observation='confirmed', ended_at=now() WHERE task_id=$1 AND state IN ('preparing','running','waiting')`, task)
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,text,project_id,task_id,state,data) VALUES ($1,'operator_decision','Invented','desiign',$2,'open','{"taskFailureTriage":{}}')`, question, task)
			var next string
			if err := e.app.store.Write(e.ctx, as(testOwnerEmail), []string{GLOBAL, DISPATCH}, func(q *Request) error {
				row, err := resolveQuestionForAnswer(q, question)
				if err != nil {
					return err
				}
				if _, err := answerTaskFailure(q, row, questionData{TaskFailureTriage: &taskFailureTriage{}}, retryFailedTask, testOwnerEmail, nil); err != nil {
					return err
				}
				return q.tx.QueryRow(q.ctx(), `SELECT substring(target FROM 6) FROM audit_log WHERE field='retry_of' AND value=to_jsonb($1::text)`, task).Scan(&next)
			}); err != nil {
				t.Fatal(err)
			}
			return next
		}
		edited := func(task, run string, fields doc) string { // the task's text or its order, changed by a run, or by a person
			fields["taskId"] = task
			if _, err := e.app.runOp(as(run), "task_update", jsonBytes(fields), nil); err != nil {
				t.Fatal(err)
			}
			return task
		}
		reviewed := func(session, reviewer string) string { // Fleet's delivery recovery that quotes a failed review
			return turn(session, "", as(""), in(session, func(q *Request) error {
				s, err := sessionByID(q, session)
				if err == nil {
					_, _, err = submitDeliveryRecovery(q, &s, nil, deliverySameSession, newID(), "Invented", reviewer, "", "")
				}
				return err
			}))
		}
		placed := func(run, task string) string { // a run that waits for its host while the bot's run changes the task
			edited(task, botRun, doc{"expectedOutcome": newID()})
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				waiting, err := executionGetAs[dispatchExecution](q, run)
				if err == nil {
					waiting.Dispatch = &dispatchSpec{ProjectID: ptr("desiign")}
					_, err = e.app.startCommand(q, &waiting, "invented", nil)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return run
		}
		carried := func(session, by string) string {
			return turn(session, "", as(""), in(session, func(q *Request) error {
				defer carriesPerson(q, by)()
				_, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &session, RequestId: ptr(newID()), Text: ptr("Invented")}, "wake", fleetFor(q, fleetReview))
				return err
			}))
		}
		send := func(session, delivery string) func(q *Request) error {
			return in(session, func(q *Request) error {
				_, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &session, RequestId: ptr(newID()), Text: ptr("Invented"), Delivery: &delivery}, "", asks(q, fleetWake))
				return err
			})
		}
		messaged := func(session, by string) string { return turn(session, "", as(by), send(session, "")) }
		ran := func(session, by string) string { // what Fleet starts by itself after the turn that by's message started
			asked := messaged(session, by)
			return turn(session, "", as(""), in(session, func(q *Request) error {
				restore, err := carriesAsker(q, asked, false)
				if err != nil {
					return err
				}
				defer restore()
				_, err = agentSubmit(q, &contract.MessageSendRequest{SessionId: &session, RequestId: ptr(newID()), Text: ptr("Invented")}, "wake", fleetFor(q, fleetReview))
				return err
			}))
		}
		lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ('steers',now(),'{"capabilities":["steer"]}')`)
		// steered: a message to join a free running turn. joins: it does; else it waits, and the turn stays as it was.
		steered := func(by string, joins bool) string {
			running := person(doc{"taskId": foreignTask("")})
			session, count := sessionOf(running), 0
			lifecycleSQL(t, e, `UPDATE session SET project_id='desiign' WHERE id=$1`, session)
			lifecycleSQL(t, e, `UPDATE execution SET project_id='desiign', host_id='steers' WHERE id=$1`, running)
			if err := send(session, "steer")(as(by)); err != nil {
				t.Fatal(err)
			}
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command WHERE execution_id=$1 AND kind='steer'`, running).Scan(&count); err != nil || (count == 1) != joins {
				t.Errorf("a steer by %s: %d commands, %v, want one: %v", by, count, err, joins)
			}
			if joins {
				return running
			}
			lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', observation='confirmed', ended_at=now() WHERE id=$1`, running)
			if err := in(session, func(q *Request) error { return agentPromoteOnly(q, session) })(as("")); err != nil {
				t.Fatal(err)
			}
			var id string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM execution WHERE session_id=$1 AND state='preparing'`, session).Scan(&id); err != nil {
				t.Fatal(err)
			}
			return id
		}
		// A steer joins a running turn only where the harness states it can; else the reply says the message waits.
		for harness, joins := range map[string]bool{"claude": true, "antigravity": true, "acp": false} {
			running := person(doc{"taskId": foreignTask("")})
			session, reply, count := sessionOf(running), agentSubmitted{}, 0
			lifecycleSQL(t, e, `UPDATE session SET project_id='desiign' WHERE id=$1`, session)
			lifecycleSQL(t, e, `UPDATE execution SET project_id='desiign', host_id='steers', harness=$2 WHERE id=$1`, running, harness)
			if err := in(session, func(q *Request) (err error) {
				reply, err = agentSubmit(q, &contract.MessageSendRequest{SessionId: &session, RequestId: ptr(newID()), Text: ptr("Taken words"), Delivery: ptr("steer")}, "", asks(q, fleetWake))
				return err
			})(as("")); err != nil {
				t.Fatal(err)
			}
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command WHERE execution_id=$1 AND kind='steer'`, running).Scan(&count); err != nil ||
				(count == 1) != joins || reply.queued == nil || (reply.queued.Error == waitsForNextTurn) == joins {
				t.Errorf("a steer to %s: %d commands, %+v, %v", harness, count, reply.queued, err)
			}
			if !joins {
				continue
			}
			// Once the turn has it, it is one message of that run in the conversation and in History, however often the receipt comes.
			if err := in(session, func(q *Request) error {
				run, err := executionGetAs[agentExecution](q, running)
				if err != nil {
					return err
				}
				steers, err := executionCommands(q, running, ptr("steer"), nil)
				for range 2 {
					err = errors.Join(err, agentCommandReceipt(q, &steers[0], &run, "completed"))
				}
				turns, lost := transcript(q, session)
				if text := renderHandoff(turns, "host_move", "invented"); strings.Count(text, "\nSent while the turn ran: Taken words") != 1 {
					t.Errorf("the handoff after a message that a running turn of %s took: %s", harness, text)
				}
				return errors.Join(err, lost)
			})(as("")); err != nil {
				t.Fatal(err)
			}
			for op, body := range map[string]doc{"thread_entries": {"key": doc{"session": session}, "limit": 20}, "history_view": {"sessionId": session, "verbs": []string{"wrote"}}} {
				field := map[bool]string{true: `"markdown"`, false: `"text"`}[op == "thread_entries"]
				if _, read := e.callJSON(t, "POST", "/api/ops/"+op, body, e.ownerHeaders()); strings.Count(string(jsonBytes(read)), field+`:"Taken words"`) != 1 {
					t.Errorf("a message that a running turn of %s took, in %s: %s", harness, op, jsonBytes(read))
				}
			}
		}
		// The person's conversation ran a web search itself: that pipeline has ended, the conversation has not.
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,directed_by,session_id,parent_execution_id,started_at,ended_at,data) VALUES
			('own-search','pipeline_run','succeeded','confirmed','desiign',$1,$2,NULL,now(),now(),'{}'),
			('own-search:step:0','pipeline_step','succeeded','confirmed','desiign',$1,$2,'own-search',now(),now(),'{}')`, testOwnerEmail, there)
		ended := func(child, queued string, lostReport ...string) string { // the end of a conversation that a run opened from a person's
			lifecycleSQL(t, e, `UPDATE session SET created_by_session_id=$2 WHERE id=$1`, sessionOf(child), there)
			return turn(there, queued, as(""), in(there, func(q *Request) error {
				s, err := sessionByID(q, sessionOf(child))
				if err != nil {
					return err
				}
				run, err := getExecution(q, child)
				if err == nil && len(lostReport) > 0 {
					return finishMissingReviewReport(q, &run, &s, lostReport[0], "completed")
				}
				if err == nil {
					err = wakeRequester(q, &s, &run, "succeeded", "Invented", true)
				}
				return err
			}))
		}
		before, experiment := seed("", "", "", newID()), newID()
		lifecycleSQL(t, e, `UPDATE execution SET works_for_bot_id=NULL, spend_bot_id=$2 WHERE id=$1`, before, own)
		lifecycleSQL(t, e, `INSERT INTO experiment(id,project_id,kind,pipeline_id,requested_by_execution) VALUES ($1,'specq','single','invented',$2)`, experiment, lastly)
		const itself, worker, agent = "the bot", "a worker", "another"
		runs := []struct{ name, run, who string }{{"the bot", seed(own, own, "", ""), itself}, {"its child", seed("", own, "", ""), itself},
			{"a worker it started", seed("", own, "", newID()), worker}, {"its task's worker", seed("", "", own, newID()), worker},
			{"another agent", seed("", "", "", ""), agent}, {"a person", "", agent}}
		// who is refused: no run, the runs that work for the bot, or every run; a person with the same director never.
		const nobody, bots, agents, others = 0, 1, 2, 3
		for _, c := range []struct {
			op      string
			body    doc
			refused int
		}{
			{"bot_settings_save", doc{"projectId": "specq", "botId": own, "baseRevision": 1, "settings": settings}, bots},
			{"bot_settings_save", doc{"projectId": "specq", "botId": other, "baseRevision": 1, "settings": settings}, nobody},
			{"bot_run", doc{"botId": own, "requestId": "invented"}, nobody},
			{"bot_pause", doc{"botId": own, "paused": true}, others}, // its own runs pause it
			{"bot_run", doc{"botId": own, "requestId": "invented"}, bots},
			{"bot_memory_save", doc{"botId": own, "baseRevision": 0, "memory": ""}, nobody},
			{"bot_memory_save", doc{"botId": other, "baseRevision": 0, "memory": ""}, nobody},
			{"bot_run", doc{"botId": other, "requestId": "invented"}, nobody},
			{"bot_stop", doc{"botId": other}, agents},
			{"bot_stop_all", doc{"botId": other}, agents},
			{"execution_stop", doc{"executionId": otherRun}, agents},
			{"questions_answer", doc{"questionId": card, "answer": "Approve"}, agents},
			{"question_answer", doc{"questionId": budget, "answer": "approve"}, agents},
			{"questions_answer", doc{"questionId": lab, "answer": "resume"}, agents},
			{"question_answer", doc{"questionId": authority, "answer": "Approve"}, agents},
			{"object_delete", doc{"kind": "task", "id": "unknown", "preview": true}, agents},
			{"connections_set_tools", doc{"connection": "unknown", "tools": []string{}}, agents},
			{"connections_set_access", doc{"connection": "unknown", "access": doc{}}, agents},
			{"access_grant_revoke", doc{"grant": "unknown"}, agents},
			{"account_update", doc{"accountId": "unknown", "plan": "Invented", "monthlyFeeUsd": 200}, nobody},
			{"account_update", doc{"accountId": "unknown", "monthlyFeeUsd": 200, "holder": "invented@example.invalid"}, agents},
			{"account_update", doc{"accountId": "unknown", "intake": "paused"}, agents},
			{"bot_avatar_clear", doc{"botId": other}, nobody},
			{"bot_task_link", doc{"botId": other, "taskId": "unknown"}, nobody},
			{"publishing_close_pr", doc{"projectId": "specq", "number": 1, "requestId": "invented"}, nobody},
			{"connections_create", doc{"name": "invented-http", "provider": "project-http"}, agents},
			{"definition_save", doc{"kind": "agent", "id": "pm", "baseRevision": 99, "content": "{}", "message": "Invented"}, agents},
			{"project_update", project("description", "Invented"), nobody},
			{"project_update", project("invented", true), bots},
			{"project_update", project("recommendedMethod", "invented"), bots},
			{"project_update", project("integration", doc{"mode": "pr", "autoMerge": true}), agents},
			{"project_update", project("risks", doc{"live-deploy": "free"}), bots},
			{"project_update", project("scripts", doc{"setup": "true", "teardown": nil}), bots},
			{"project_update", project("setupStart", "background"), bots},
			{"project_update", project("cleanup", doc{"keepWhen": []string{}}), bots},
		} {
			for _, r := range runs {
				q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
				if r.run != "" {
					q.agent = "execution:" + r.run
				}
				_, err := e.app.runOp(q, c.op, jsonBytes(c.body), nil)
				want := r.run != "" && (c.refused == agents || c.refused == bots && r.who != agent || c.refused == others && r.who == agent)
				said := ""
				if err != nil {
					said = err.Error()
				}
				if refused := strings.HasPrefix(said, "Closed to every agent") || strings.Contains(said, "An agent cannot change") ||
					strings.Contains(said, "A bot's run cannot"); refused != want {
					t.Errorf("%s %v by %s: %v, refused should be %v", c.op, c.body, r.name, err, want)
				}
			}
		}
		t.Run("scoped revisions", func(t *testing.T) {
			call := func(run, op string, body any, want int) any {
				t.Helper()
				q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
				if run != "" {
					q.agent = "execution:" + run
				}
				reply, err := e.app.runOp(q, op, jsonBytes(body), nil)
				var status *HTTPError
				if want == 200 && err != nil || want != 200 && (!errors.As(err, &status) || status.Code != want) {
					t.Fatalf("%s returned %v, wanted %d", op, err, want)
				}
				return reply
			}

			proposal := contract.BotSettingsSaveRequest{ProjectId: "specq", BotId: other, BaseRevision: 1,
				Settings: contract.BotSettings{Name: "Invented", ProfileId: "coding-worker", Duty: &contract.BotDuty{Problems: &contract.BotProblemDuty{}}}}
			call(foreignWorker, "bot_settings_save", proposal, 403)
			open := call(botRun, "bot_settings_save", proposal, 200).(contract.BotSettingsSaveReply)
			if open.Bot.Revision != 1 || (open.ApprovalState == nil || *open.ApprovalState != contract.ApprovalStateOpen) || open.ApprovalQuestionId == nil {
				t.Fatalf("expected one approval without a settings change: %+v", open)
			}
			var humanOnly bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data @> '{"humanOnly":true}'::jsonb FROM question WHERE id=$1`, *open.ApprovalQuestionId).Scan(&humanOnly); err != nil || !humanOnly {
				t.Fatalf("expected a human-only approval: %v, %v", humanOnly, err)
			}
			answer := doc{"questionId": *open.ApprovalQuestionId, "answer": "Approve"}
			call(otherRun, "question_answer", answer, 403)
			call("", "question_answer", answer, 200)
			changed := proposal
			changed.Settings.Purpose = "Different proposal"
			if got := call(botRun, "bot_settings_save", changed, 200).(contract.BotSettingsSaveReply); got.Bot.Revision != 1 || deref(got.ApprovalQuestionId) == *open.ApprovalQuestionId {
				t.Fatalf("approval escaped its proposed settings: %+v", got)
			}
			if got := call(botRun, "bot_settings_save", proposal, 200).(contract.BotSettingsSaveReply); got.Bot.Revision != 2 || got.Bot.Settings.ProfileId != "coding-worker" || got.Bot.Settings.Duty == nil {
				t.Fatalf("approved update was not saved: %+v", got)
			}
			instructed := proposal // instructions and SOUL need no card, but no bot writes its own
			instructed.BaseRevision, instructed.Settings.Instructions, instructed.Settings.Soul = 2, "Changed by an agent", "Calm"
			if got := call(botRun, "bot_settings_save", instructed, 200).(contract.BotSettingsSaveReply); got.Bot.Revision != 3 || got.Bot.Settings.Instructions != "Changed by an agent" || got.ApprovalQuestionId != nil {
				t.Fatalf("an agent's instructions for another bot were not saved: %+v", got)
			}
			operation := contract.BotSettingsSaveRequest{ProjectId: "specq", BotId: own, BaseRevision: 1,
				Settings: contract.BotSettings{Name: "Invented", ProfileId: "pm", Instructions: "Operator guidance"}}
			call(botRun, "bot_settings_save", operation, 403)
			call("", "bot_settings_save", operation, 200)
			memory := contract.BotMemorySaveRequest{BotId: own, Memory: "Working notes"}
			call(otherRun, "bot_memory_save", memory, 403)
			call(botRun, "bot_memory_save", memory, 200)
			operation.BaseRevision = 2
			operation.Settings.Instructions = "Updated guidance"
			call("", "bot_settings_save", operation, 200)
			got := call("", "bot_get", contract.BotGetRequest{BotId: own, SettingsRevision: ptr(int64(2)), MemoryRevision: ptr(int64(1))}, 200).(contract.BotGetReply)
			if got.Bot.Settings.Instructions != "Updated guidance" || got.Bot.Memory != "Working notes" ||
				got.SettingsRevision == nil || got.SettingsRevision.Settings.Instructions != "Operator guidance" ||
				got.SettingsRevision.Provenance == nil || got.SettingsRevision.Provenance.Actor != "human" || strings.Contains(deref(got.SettingsRevision.Provenance.AuthorName), "@") ||
				got.MemoryRevision == nil || got.MemoryRevision.Provenance == nil ||
				got.MemoryRevision.Provenance.Actor != "bot:"+own || deref(got.MemoryRevision.Provenance.ExecutionId) != botRun {
				t.Fatalf("directives, memory or provenance changed unexpectedly: %+v", got)
			}
			approved := call("", "bot_get", contract.BotGetRequest{BotId: other, SettingsRevision: ptr(int64(2))}, 200).(contract.BotGetReply)
			if p := approved.SettingsRevision.Provenance; p == nil || p.Actor != "bot:"+own || deref(p.ExecutionId) != botRun {
				t.Fatalf("settings lost the saving execution: %+v", p)
			}
			update := contract.TriggerSaveRequest{Id: trigger, BaseRevision: 1, Settings: &contract.TriggerSettingsInput{Text: ptr("Automation notes")}}
			call(otherRun, "trigger_save", update, 403)
			call(botRun, "trigger_save", update, 200)
			snapshot := call("", "trigger_revision_get", contract.TriggerRevisionGetRequest{Id: trigger, Revision: 2}, 200).(contract.TriggerRevisionGetReply)
			if p := snapshot.Provenance; snapshot.Settings.Text != "Automation notes" || p == nil || p.Actor != "bot:"+own || deref(p.ExecutionId) != botRun || deref(p.AuthorName) != "Invented" {
				t.Fatalf("trigger history lost the revision: %+v", snapshot)
			}
			restored := call("", "trigger_save", contract.TriggerSaveRequest{Id: trigger, BaseRevision: 2, RestoreRevision: ptr(int64(1))}, 200).(contract.TriggerSaveReply)
			if restored.Trigger.Revision != 3 || restored.Trigger.Settings.Text != "" {
				t.Fatalf("trigger rollback failed: %+v", restored)
			}
			// A catalogue method that names something missing is refused; a call also where the project's placement excludes the host.
			undo := errors.New("undo")
			if err := e.ownerStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				q.app = e.app
				for _, c := range []struct{ change, project, pipeline, want string }{
					{"", "", "invented.json", "Unknown pipeline invented"},
					{"", "", "search-basic.json", "no connection tavily (step search)"},
					{"", "", "meshy-prop.json", "no host owner-mac (step encode)"},
					{"INSERT INTO host(id,host_id,state) VALUES('host:owner-mac','owner-mac','active')", "", "meshy-prop.json", "no connection meshy (step gen)"},
					{`UPDATE definition_revision SET content=jsonb_set(content::jsonb,'{settings,placement}','{"only":{"hosts":["windows"]}}')::text WHERE kind='project' AND id='desiign'`,
						"desiign", "meshy-prop.json", "step encode runs only on owner-mac, which this project's placement excludes"},
				} {
					if c.change != "" {
						if _, err := q.tx.Exec(q.ctx(), c.change); err != nil {
							return err
						}
					}
					if gap, err := methodGap(q, c.project, labMethod{Pipeline: c.pipeline}); err != nil || gap != c.want {
						t.Errorf("%s in %q: %q, %v, wanted %q", c.pipeline, c.project, gap, err, c.want)
					}
				}
				// The card: two good runs and a failed one on the newest revision, 0.5 USD paid each time, 4% of a week in one; an
				// older revision and a Lab run do not count; the failed run was started by its pipeline and names no method.
				for _, sql := range []string{
					`INSERT INTO execution(id,kind,state,observation,project_id,config_ref,pipeline_id,pipeline_revision,experiment_id,problem,started_at,ended_at,data)
						SELECT 'card-'||id,'pipeline_run',state::execution_state,'confirmed','desiign',CASE id WHEN 'b' THEN '{}' ELSE '{"method":"image-quick"}' END::jsonb,'image-brief',revision,nullif(lab,''),nullif(problem,''),at::timestamptz,at::timestamptz+wall::interval,'{}'
						FROM (VALUES ('a','succeeded',3,'','','2026-06-03T10:00:00Z','10 s'), ('b','failed',3,'','provider refused','2026-06-02T10:00:00Z','1 s'),
							('c','succeeded',3,'','','2026-06-01T10:00:00Z','20 s'), ('old','succeeded',2,'','','2026-05-01T10:00:00Z','90 s'),
							('lab','succeeded',4,'card-lab','','2026-06-04T10:00:00Z','90 s')) r(id,state,revision,lab,problem,at,wall)`,
					`INSERT INTO execution(id,kind,state,observation,project_id,parent_execution_id,started_at,ended_at,data)
						SELECT id||'-call','tool_run',state,'confirmed',project_id,id,started_at,ended_at,'{}' FROM execution WHERE id LIKE 'card-_'`,
					`INSERT INTO execution_totals(execution_id,project_id,connection_cost,connection_cost_basis)
						SELECT id,project_id,'{"currency":"USD","amount":0.5}','measured' FROM execution WHERE id LIKE 'card-_-call' ON CONFLICT (execution_id) DO UPDATE SET connection_cost=excluded.connection_cost,connection_cost_basis='measured'`,
					`INSERT INTO event(id,delta,execution_id,project_id,event_seq,type,at,payload) SELECT 'card-'||pct,false,'card-a-call','desiign',pct,'limit_reading',now(),
						jsonb_build_object('data',jsonb_build_object('readings',jsonb_build_array(jsonb_build_object('period','weekly','pct',pct)))) FROM unnest(ARRAY[10,14]) pct`,
				} {
					if _, err := q.tx.Exec(q.ctx(), sql); err != nil {
						return err
					}
				}
				cards, err := methodCards(q, "desiign", []labMethod{{ID: "image-quick", Pipeline: "image-brief.json"},
					{ID: "invented", Pipeline: "doc-recognize-agent.json", Overrides: json.RawMessage(`{"profile":"doc-reader-codex"}`)}})
				if err != nil {
					return err
				}
				if cards[0].LastAt != nil && cards[0].LastFailure != nil { // the database's zone is not the test's
					cards[0].LastAt, cards[0].LastFailure.At = ptr((*cards[0].LastAt)[:7]), cards[0].LastFailure.At[:7]
				}
				if got, want := string(jsonBytes(cards)), `[{"costPerGood":{"billedUsd":0.75,"subscriptionUsd":0},"good":2,"lastAt":"2026-06","lastFailure":{"at":"2026-06","cause":"provider refused"},`+
					`"paid":[{"basis":"per_use","name":"google-ai"}],"revision":3,"runs":3,"wallMsMedian":10000,"weekPctPerGood":2},{"good":0,"paid":[{"basis":"subscription","name":"Codex"}],"runs":0}]`; got != want {
					t.Errorf("the cards: %s, want %s", got, want)
				}
				outcome, err := pipelineOutcome(q, "card-a", "succeeded", "mark:fast", &contract.PipelineCanonicalResult{Files: []contract.PipelineArtifactRef{{ArtifactId: "deleted"}}})
				if err != nil {
					return err
				}
				if got, want := string(jsonBytes(outcome)), `{"cost":{"billedUsd":0.5,"subscriptionUsd":0},"files":[],"reason":"it carries the mark fast"}`; got != want {
					t.Errorf("the outcome of a run: %s, want %s", got, want)
				}
				shipped, _, err := headText(q, "catalogue", "catalogue")
				if err != nil {
					return err
				}
				if err := refuseMissingParts(q, "catalogue", string(shipped)); err == nil || !strings.HasPrefix(err.Error(), "Method search-basic: no connection tavily") {
					t.Errorf("a catalogue with a missing connection: %v", err)
				}
				return undo
			}); !errors.Is(err, undo) {
				t.Fatal(err)
			}

			for _, queueOutcome := range []string{"started", "cancelled"} {
				watcher := seed("", "", "", "")
				watchSession := sessionOf(watcher)
				call("", "focus_set", doc{"sessionId": watchSession, "projectIds": []string{"specq", "desiign"}}, 200)
				agentWatch, humanWatch := newID(), newID()
				watchInput := doc{"name": "Invented watch", "when": "every", "everyMs": 3600000,
					"ifChanged": []string{"task"}, "enabled": true}
				call(watcher, "trigger_save", doc{"id": agentWatch, "sessionId": watchSession, "baseRevision": 0, "settings": watchInput}, 200)
				call("", "trigger_save", doc{"id": humanWatch, "sessionId": watchSession, "baseRevision": 0, "settings": watchInput}, 200)
				inProject := call("", "task_create", doc{"projectId": "specq", "title": "Invented local change", "held": true}, 200).(taskCreateReply).Id
				outsideProject := call("", "task_create", doc{"projectId": "desiign", "title": "Invented foreign change", "held": true}, 200).(taskCreateReply).Id
				fire := func(id string) {
					t.Helper()
					if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
						watch, err := q.db().TriggerGet(q.ctx(), id)
						if err != nil {
							return err
						}
						target, err := triggerTargetOfRow(q, watch)
						if err != nil {
							return err
						}
						_, err = triggerCheck(q, watch, target, time.Now(), false)
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				fire(agentWatch)
				var state, text string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, text FROM queued_message
					WHERE session_id=$1 AND source='trigger' AND payload->>'triggerId'=$2`,
					watchSession, agentWatch).Scan(&state, &text); err != nil || state != "queued" ||
					!strings.Contains(text, inProject) || strings.Contains(text, outsideProject) {
					t.Fatalf("scoped agent wake: state=%q text=%q err=%v", state, text, err)
				}
				if queueOutcome == "cancelled" {
					call("", "trigger_save", doc{"id": agentWatch, "baseRevision": 1, "settings": doc{"enabled": false}}, 200)
				}
				lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1`, watcher)
				if err := in(watchSession, func(q *Request) error { return agentPromoteOnly(q, watchSession) })(as("")); err != nil {
					t.Fatal(err)
				}
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM queued_message
					WHERE session_id=$1 AND payload->>'triggerId'=$2`, watchSession, agentWatch).Scan(&state); err != nil || state != queueOutcome {
					t.Fatalf("agent wake should be %s, got %s (%v)", queueOutcome, state, err)
				}
				fire(humanWatch)
				var local, foreign bool
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
					coalesce(bool_or(strpos(text, 'task ' || $2::text || ' now held') > 0), false),
					coalesce(bool_or(strpos(text, 'task ' || $3::text || ' now held') > 0), false)
					FROM (
						SELECT text FROM queued_message WHERE session_id=$4 AND source='trigger' AND payload->>'triggerId'=$1
						UNION ALL
						SELECT text FROM message WHERE session_id=$4 AND source='trigger' AND payload->>'triggerId'=$1
					) wakes`, humanWatch, inProject, outsideProject, watchSession).Scan(&local, &foreign); err != nil {
					t.Fatal(err)
				}
				if local != (queueOutcome == "cancelled") || !foreign {
					t.Errorf("human watch after agent wake %s: local=%v foreign=%v", queueOutcome, local, foreign)
				}
			}
		})
		// Closed before this list, so closed by it: without a line these would open to a run that the owner directs.
		for _, name := range strings.Fields(`people_set access_grant_revoke connections_key_move connections_token_revoke budget_set
			connections_set_key_policy object_delete system_purge hosts_remove project_archive`) {
			if closedToAgents[name] == "" {
				t.Errorf("%s is open to an agent", name)
			}
		}
		for name := range closedToAgents {
			if o, exists := contract.Operations[name]; !exists || o.Read {
				t.Errorf("%s is no write operation", name)
			}
		}
		// Fleet's own release: a person with full access starts it, and the start is recorded with its run.
		for _, r := range runs {
			for _, p := range []*Person{e.app.peopleSnapshot().person(testOwnerEmail), {Email: "limited@example.test", Roles: []string{"operator"}, Grants: []personGrant{{Kind: "project", ID: "fleet"}}}} {
				q, asked := scopedRequest(e.ctx, e.app, p), []projectpublisher.Operation{}
				if r.run != "" {
					q.agent = "execution:" + r.run
				}
				out, err := startFleetRelease(q, func(_ context.Context, op projectpublisher.Operation) (projectpublisher.Reply, error) {
					asked = append(asked, op)
					return projectpublisher.Reply{Result: json.RawMessage(`{"state":"started","release":"v1.2.3","runId":9,"url":"https://github.com/invented/9","appId":1,"installationId":2}`)}, nil
				})
				if may := r.run == "" && p.Owner; may != (err == nil) || may != (len(asked) == 1) || may && (asked[0] != projectpublisher.Operation{Action: projectpublisher.StartRelease, Base: "main"} || deref(out.Url) == "") {
					t.Errorf("Fleet's release started by %s for %s: %v, %v, asked %v", r.name, p.Email, out, err, asked)
				}
			}
		}
		for _, c := range []struct{ result, refused, broken, project, says string }{
			{refused: "publisher_actions_write_missing", says: "was not started"},
			{refused: projectpublisher.ReleaseUnconfirmed + ": invented", says: "is not confirmed"},
			{broken: "invented silence", says: "is not confirmed"},
			{result: `{"state":"paused","release":"v1.2.3","runId":10}`},
			{result: `{"state":"waiting","release":"v1.2.3","runId":11}`},
			{project: "specq", says: "only in the project fleet"},
		} {
			q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
			if c.project != "" {
				q.hubProject, q.hubFleet = c.project, &hubFleetCall{}
			}
			_, err := startFleetRelease(q, func(context.Context, projectpublisher.Operation) (projectpublisher.Reply, error) {
				if c.project != "" {
					t.Errorf("Fleet's release was asked for in the project %s", c.project)
				}
				if said := c.refused + c.broken; said != "" {
					return projectpublisher.Reply{Error: c.refused}, errors.New(said)
				}
				return projectpublisher.Reply{Result: json.RawMessage(c.result)}, nil
			})
			if (err == nil) != (c.says == "") || err != nil && !strings.Contains(err.Error(), c.says) {
				t.Errorf("Fleet's release, %+v: %v", c, err)
			}
		}
		var starts string // the start above, the two unknown ones and the paused one; no refusal and no waiting run
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT string_agg(value->>'state', ' ' ORDER BY value->>'state') FROM audit_log WHERE target='publishing:taskqorg/fleet' AND field='release_start' AND project_id='fleet'`).Scan(&starts); err != nil || starts != "paused started unconfirmed unconfirmed" {
			t.Errorf("recorded starts of Fleet's release: %s, %v", starts, err)
		}
		for i, r := range runs { // a project that a bot creates takes only what a new project needs
			q, id := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail)), "bot-made-"+newID()
			if r.run != "" {
				q.agent = "execution:" + r.run
			}
			reply, err := e.app.runOp(q, "project_create", jsonBytes(doc{"id": id, "requestId": id, "content": doc{"contextFiles": []doc{},
				"settings": doc{"id": id, "name": "Invented", "description": "Invented", "data": []string{"personal", "public"}[i%2], "contextFiles": []string{}, "integration": doc{"mode": "direct"}, "risks": doc{"live-deploy": "free"},
					"approvals": doc{"live-deploy": []string{testOwnerEmail}}, "outsideAgents": true, "agentSiteAccess": doc{"mode": "not_a_web_app"}, "scripts": doc{"setup": "true"}, "invented": true}}}), nil)
			var stored rawObject
			if err == nil {
				err = e.app.store.Read(e.ctx, nil, func(q *Request) error {
					head, err := headOf(q, "project", id, false)
					if err == nil {
						stored = recOf(recOf(head.Content)["settings"])
					}
					return err
				})
			}
			keys, integration, note := "agentSiteAccess approvals contextFiles data description id integration invented name outsideAgents risks scripts", `{"mode":"direct"}`, ""
			if r.run != "" && r.who == agent { // no merge grant and no approvals of its own
				keys, integration, note = "agentSiteAccess contextFiles data description id integration invented name outsideAgents risks scripts", `{"autoMerge":false}`, "Not taken from an agent's run, a person sets them: approvals, integration"
			}
			if r.who != agent {
				keys, integration, note = "contextFiles data description id integration name", `{"autoMerge":false}`, "Not taken from an agent's run, a person sets them: agentSiteAccess, approvals, integration, invented, outsideAgents, risks, scripts"
				if i%2 == 1 { // public is wider than the default
					keys, note = strings.Replace(keys, "data ", "", 1), strings.Replace(note, "approvals, ", "approvals, data, ", 1)
				}
			}
			if got := strings.Join(slices.Sorted(maps.Keys(stored)), " "); err != nil || got != keys || !sameJSON(stored["integration"], json.RawMessage(integration)) || rawText(recOf(jsonBytes(reply))["note"]) != note {
				t.Errorf("project created by %s: %s, integration %s, reply %s, %v", r.name, got, stored["integration"], jsonBytes(reply), err)
			}
			if r.who == itself {
				if _, err := e.app.runOp(q, "trigger_run", jsonBytes(doc{"id": trigger}), nil); err == nil || !strings.Contains(err.Error(), "A bot's run cannot") {
					t.Errorf("trigger of the paused bot run by %s: %v", r.name, err)
				}
			}
		}
		plain := sessionOf(person(doc{"taskId": foreignTask("")}))
		lifecycleSQL(t, e, `UPDATE session SET project_id='desiign' WHERE id=ANY($1)`, []string{opened, plain})
		mine, rewritten, waitingTask := seed("", "", "", ""), foreignTask(""), foreignTask("")
		waiting := person(doc{"taskId": waitingTask})
		type turnOf struct {
			name, run string
			works     bool
		}
		var logins []turnOf // whoever is no run and not Fleet is free for what he does, also where the bot opened, by whatever name he signs in
		for _, by := range []string{testOwnerEmail, machine, outside} {
			logins = append(logins, turnOf{"a message of " + by, messaged(opened, by), false},
				turnOf{"a recorded answer of " + by, carried(opened, by), false},
				turnOf{"a retry of " + by, recovered(by, "Invented", botRun), false}, turnOf{"a steer of " + by, steered(by, true), false},
				turnOf{"the end of a run that " + by + " asked for", ran(opened, by), false})
		}
		logins = append(logins, turnOf{"by the clock, a trigger of " + machine, fired(saved(machine, opened), opened, ""), false}) // an outside agent saves none
		for _, r := range append(logins, []turnOf{                                                                                 // what the bot's work starts works for the bot too; works: it works for the bot
			{"the worker of its task in another project", foreignWorker, true}, {"the worker of a task that worker created", started(doc{"taskId": foreignTask(foreignWorker)}, "", fleet), true},
			{"a conversation that worker opened", started(doc{}, foreignWorker, bot(foreignWorker)), true}, {"a pipeline's agent", started(doc{"parentExecutionId": pipelineRun}, "", bot(pipelineRun)), true},
			{"another's worker, started by its message", lastly, true}, {"a turn that answers a person and that run", started(doc{"sessionId": there}, "", starter{testOwnerEmail}.and(bot(lastly))), true},
			{"the bot's run on a person's task", taken, true}, {"a person's run on that task, now linked to the bot", person(doc{"taskId": lent}), false}, {"a person's message in the conversation the bot opened", person(doc{"sessionId": opened}), false},
			{"by the clock, a trigger that such a run saved", fired(saved(lastly, there), there, ""), true}, {"a person's trigger that such a run fired", fired(saved(testOwnerEmail, there), there, lastly), true},
			{"by the clock, a person's trigger where the bot opened", fired(saved(testOwnerEmail, opened), opened, ""), false},
			{"another's worker, woken by its board post", posted("", botRun), true}, {"the next one, woken by a person's post", posted("", testOwnerEmail), false},
			{"woken by its board post out of the queue", posted(kept, botRun), true}, {"a person's post out of the queue", posted(kept, testOwnerEmail), false}, {"its post queued by an older release", posted(older, botRun), true},
			{"another's worker, recovered with its reason", recovered(botRun, "Invented", ""), true}, {"a recovery by Fleet", recovered("", "", ""), false},
			{"a person's retry of a task the bot created", person(doc{"taskId": retried(retried(foreignTask(botRun)))}), true}, {"a person's retry of a person's task", person(doc{"taskId": retried(foreignTask(""))}), false},
			{"the end of a conversation it opened", ended(started(doc{}, lastly, bot(lastly)), ""), true}, {"the end of a review it opened, whose report was never stored", ended(started(doc{}, lastly, bot(lastly)), "", "invented"), true},
			{"Fleet's wake in that conversation", started(doc{"sessionId": there}, "", fleet), false},
			{"the end of its turn in a conversation that a person's run opened", ended(started(doc{}, mine, bot(botRun)), ""), true}, {"the end of a person's turn there", ended(started(doc{}, mine, bot(mine)), ""), false},
			{"the end of its turn, queued by an older release", ended(started(doc{}, mine, bot(botRun)), older), true}, {"the end of a person's turn, queued by one", ended(started(doc{}, mine, bot(mine)), older), false},
			{"a person's task, its outcome written by the bot's run", started(doc{"taskId": edited(rewritten, botRun, doc{"expectedOutcome": "Invented"})}, "", fleet), true},
			{"a person's run on it", person(doc{"taskId": rewritten}), true}, {"after a person's change of its order", started(doc{"taskId": edited(rewritten, testOwnerEmail, doc{"priority": "urgent"})}, "", fleet), true},
			{"after a person saved the same text", started(doc{"taskId": edited(rewritten, testOwnerEmail, doc{"expectedOutcome": "Invented"})}, "", fleet), true},
			{"a person's retry of it", person(doc{"taskId": retried(rewritten)}), true}, {"after a person's own text", started(doc{"taskId": edited(rewritten, testOwnerEmail, doc{"expectedOutcome": "Mine"})}, "", fleet), false},
			{"a person's run whose task the bot's run changed before it was placed", placed(waiting, waitingTask), true},
			{"Fleet's recovery there with a person's review", reviewed(opened, mine), true}, {"another's worker, recovered with its review", reviewed(plain, botRun), true}, {"with a person's review", reviewed(plain, mine), false},
			{"an experiment it asked for", started(doc{"kind": "pipeline_run", "experimentId": experiment, "sessionId": nil}, "", fleet), true}, {"a worker from before the column", before, true},
			{"Fleet's recovery where the bot opened", recovered("", "", botRun), true},
			{"another's text for it", steered(mine, true), false},
			{"Fleet's wake where the bot opened", started(doc{"sessionId": opened}, "", fleet), true}}...) {
			q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
			q.agent = "execution:" + r.run
			var bot workingBot
			err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) { bot, err = runBot(q, r.run); return err })
			if err != nil || (bot.Bot != "") != r.works {
				t.Errorf("%s: works for %q, %v", r.name, bot.Bot, err)
			}
		}
		mine = seed("", "", "", "") // a run stops what its own run started, not another's
		child, foreign := started(doc{}, mine, bot(mine)), seed("", "", "", "")
		for target, may := range map[string]bool{mine: true, child: true, foreign: false} {
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				q.agent = "execution:" + mine
				return agentMayStop(q, target)
			}); (err == nil) != may {
				t.Errorf("stop of %s: %v, allowed should be %v", target, err, may)
			}
		}
		for _, host := range []string{"", "invented-host"} { // an agent cancels a paused task whose run no host has taken, no other
			task := foreignTask("")
			run := person(doc{"taskId": task, "projectId": "desiign"})
			lifecycleSQL(t, e, `UPDATE execution SET state='preparing', started_at=NULL, host_id=nullif($2,'') WHERE id=$1`, run, host)
			lifecycleSQL(t, e, `UPDATE task SET state='paused', state_before_pause='in_progress' WHERE id=$1`, task)
			q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
			q.agent = "execution:" + mine
			if _, err := e.app.runOp(q, "task_update", jsonBytes(doc{"taskId": task, "action": "cancel", "reason": "Invented", "expectedPausedRuns": 1}), nil); (err == nil) != (host == "") {
				t.Errorf("cancel of a paused task whose run is on host %q: %v", host, err)
			}
		}
		// A message's turn pins the bot's hosts as its settings revision stores them.
		hosted, pinned := newID(), ""
		e.opInto(t, "bot_settings_save", doc{"projectId": "specq", "botId": hosted, "baseRevision": 0, "settings": settings}, e.ownerHeaders(), &doc{})
		var openedChat contract.SessionStartReply
		e.opInto(t, "session_start", doc{"botId": hosted, "requestId": newID()}, e.ownerHeaders(), &openedChat)
		session := openedChat.SessionId
		lifecycleSQL(t, e, `UPDATE bot_revision SET home_host='invented-home', spare_host='invented-spare' WHERE bot_id=$1`, hosted)
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + session}, func(q *Request) error {
			sent, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &session, RequestId: ptr(newID()), Text: ptr("Invented")}, "wake", fleetFor(q, fleetWake))
			if err == nil && (sent.execution == nil || sent.execution.BotContext == nil) {
				t.Errorf("the bot's turn: %+v", sent)
			} else if err == nil {
				pinned = sent.execution.BotContext.HomeHost + " " + sent.execution.BotContext.SpareHost
			}
			return err
		}); err != nil || pinned != "invented-home invented-spare" {
			t.Errorf("the hosts of the bot's turn: %q, %v", pinned, err)
		}
	})

	// The Fleet duty bot and a PM read a project that their director may reach, whatever the session focus holds: focus_set gives
	// the same run the same projects. Writes, a project outside the director's grants and every other profile stay refused.
	t.Run("reads past the focus", func(t *testing.T) {
		reads := resourceReadsEnabled
		resourceReadsEnabled = true
		defer func() { resourceReadsEnabled = reads }()
		bearer := map[string]string{"Authorization": "Bearer " + e.registerHost(t, "focus-host")}
		for _, c := range []struct {
			profile, tool, project string
			code                   int
		}{
			{"fleet-ops", "project_detail", "desiign", 200}, {"fleet-ops", "project_detail", "cs", 404},
			{"fleet-ops", "project_update", "desiign", 403}, {"codex-researcher", "project_detail", "desiign", 403},
			{"pm", "project_detail", "desiign", 200}, {"pm", "project_detail", "cs", 404}, {"pm", "project_update", "desiign", 403},
			{"pm", "focus_set", "desiign", 200}, {"pm", "focus_set", "cs", 404},
		} {
			args := doc{"projectId": c.project}
			if c.tool == "focus_set" {
				args = doc{"projectIds": []string{c.project}}
			}
			session, run, command := newID(), newID(), newID()
			lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,subject,project_id,payload) VALUES ($1,'member@trial.test',$1,'desiign','{"focus":{"projectIds":["specq"]}}')`, session)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,project_id,host_id,started_at,data) VALUES ($1,'agent_run','running','confirmed',$2,'desiign','focus-host',now(),jsonb_build_object('agentConfig',jsonb_build_object('id',$3::text)))`, run, session, c.profile)
			lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status,payload) VALUES ($1,$2,'focus-host','start','started','{}')`, command, run)
			code, reply := e.callJSON(t, "POST", contract.RouteAgentTools.Path, doc{"hostId": "focus-host", "commandId": command, "executionId": run,
				"request": doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{"name": c.tool, "arguments": args}}}, bearer)
			if text := js(reply); code != c.code || code == 200 && (strings.Contains(text, `"isError":true`) || !strings.Contains(text, "desiign")) {
				t.Errorf("%s of %s by %s: %d, want %d: %.300s", c.tool, c.project, c.profile, code, c.code, text)
			}
		}
	})

	// Direct conversations run in parallel. Their settings and titles stay independent of legacy routing,
	// and a bulk stop must stop all of the requested bot’s turns without touching another bot's work.
	t.Run("direct bot conversations", func(t *testing.T) {
		headers := e.ownerHeaders()
		bot, other := newID(), newID()
		settings := doc{"name": "Invented bot", "purpose": "", "profileId": "bot-codex", "instructions": "", "soul": ""}
		for _, id := range []string{bot, other} {
			var reply contract.BotSettingsSaveReply
			e.opInto(t, "bot_settings_save", doc{"projectId": "specq", "botId": id, "baseRevision": 0, "settings": settings}, headers, &reply)
			if reply.Bot.ConversationId != nil {
				t.Fatalf("saving a new bot created a legacy conversation: %s", *reply.Bot.ConversationId)
			}
		}
		call := func(op string, input doc, want int) map[string]any {
			t.Helper()
			code, reply := e.callJSON(t, "POST", "/api/ops/"+op, input, headers)
			if code != want {
				t.Fatalf("%s: HTTP %d, want %d: %v", op, code, want, reply)
			}
			return reply
		}
		start := func(id, request, effort, message string) map[string]any {
			t.Helper()
			return call("session_start", doc{"botId": id, "requestId": request, "effort": effort, "text": message}, 200)
		}
		rid := newID()
		first := start(bot, rid, "high", "Invented direct conversation")
		second := start(bot, newID(), "low", "")
		unrelated := start(other, newID(), "medium", "Invented unrelated conversation")
		firstID, secondID := first["sessionId"], second["sessionId"]
		if firstID == secondID || first["executionId"] == nil {
			t.Fatalf("expected independent direct conversations: %v, %v", first, second)
		}
		if retry := start(bot, rid, "high", "Invented direct conversation"); retry["sessionId"] != firstID || retry["executionId"] != first["executionId"] || retry["existing"] != true {
			t.Fatalf("retry did not return the original conversation and execution: %v", retry)
		}
		call("session_start", doc{"botId": bot, "requestId": rid, "effort": "low"}, 409)
		call("session_start", doc{"botId": bot, "projectId": "fleet", "requestId": newID()}, 404)
		agent := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
		agent.agent = "execution:" + first["executionId"].(string)
		_, err := e.app.runOp(agent, "session_start", jsonBytes(doc{
			"projectId": "specq", "botId": bot, "requestId": newID(), "callerSessionId": firstID, "callerExecutionId": first["executionId"],
		}), nil)
		var refusal *HTTPError
		if !errors.As(err, &refusal) || refusal.Code != 403 || refusal.Msg != "Profile not in project roles" {
			t.Fatalf("agent start bypassed the project profile grant: %v", err)
		}
		var detail contract.BotGetReply
		e.opInto(t, "bot_get", doc{"botId": bot}, headers, &detail)
		if detail.Bot.ConversationId != nil || len(detail.Bot.ActiveRuns) != 1 || detail.Bot.ActiveRuns[0].SessionId != firstID {
			t.Fatalf("unexpected bot detail before legacy routing: %+v", detail.Bot)
		}

		settings["name"] = "Renamed invented bot"
		saved := call("bot_settings_save", doc{"projectId": "specq", "botId": bot, "baseRevision": 1, "settings": settings}, 200)
		if saved["bot"].(map[string]any)["conversationId"] != nil {
			t.Fatal("updating bot settings created a legacy conversation")
		}
		var titleBy *string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT title_by FROM session WHERE id = $1", firstID).Scan(&titleBy); err != nil || titleBy != nil {
			t.Fatalf("bot rename changed automatic title eligibility: %v, %v", titleBy, err)
		}

		call("session_transition", doc{"sessionId": secondID, "effort": "high"}, 200)
		var view contract.SessionViewReply
		e.opInto(t, "session_view", doc{"sessionId": secondID}, headers, &view)
		if deref(view.Head.Agent.Effort) != "high" {
			t.Fatalf("session_view reported effort %q", deref(view.Head.Agent.Effort))
		}
		call("message_send", doc{"sessionId": secondID, "requestId": newID(), "text": "Invented follow-up"}, 200)
		legacy := call("bot_run", doc{"botId": bot, "requestId": newID(), "text": "Invented Run now"}, 200)
		legacyID, _ := legacy["sessionId"].(string)
		if legacyID == "" || legacyID == firstID || legacyID == secondID {
			t.Fatalf("legacy Run now reused a direct conversation: %v", legacy)
		}
		// Persist both kinds of pin through the normal operation, then edit the bot while its legacy conversation exists.
		var beforePrefs, afterPrefs contract.PersonSettings
		e.opInto(t, "person_settings_get", doc{}, headers, &beforePrefs)
		restore := make(map[string][]string)
		for _, list := range []string{"library", "conversations", "nav"} {
			restore[list] = beforePrefs.RowPins[list]
		}
		defer call("person_settings_set", doc{"rowPins": restore, "railPinned": beforePrefs.RailPinned}, 200)
		botPin, historicalPin := "bot:"+bot, "session:"+legacyID
		pins := map[string][]string{
			"library": {botPin}, "conversations": {legacyID}, "nav": {botPin, historicalPin},
		}
		call("person_settings_set", doc{"rowPins": pins, "railPinned": true}, 200)
		settings["soul"] = "Invented persona"
		call("bot_settings_save", doc{"projectId": "specq", "botId": bot, "baseRevision": 2, "settings": settings}, 200)
		e.opInto(t, "bot_get", doc{"botId": bot, "settingsRevision": 3, "standingInstructions": true}, headers, &detail)
		if deref(detail.Bot.ConversationId) != legacyID || detail.Bot.Settings.Soul != "Invented persona" || detail.StandingInstructions == nil {
			t.Fatalf("bot settings or the historical destination could not be read back: %+v", detail.Bot)
		}
		e.opInto(t, "session_view", doc{"sessionId": legacyID}, headers, &view)
		e.opInto(t, "person_settings_get", doc{}, headers, &afterPrefs)
		if view.Head.Id != legacyID || !afterPrefs.RailPinned ||
			!slices.Equal(afterPrefs.RowPins["library"], pins["library"]) ||
			!slices.Equal(afterPrefs.RowPins["conversations"], pins["conversations"]) ||
			!slices.Equal(afterPrefs.RowPins["nav"], pins["nav"]) {
			t.Fatalf("the bot edit changed a historical conversation or its pins: %+v", afterPrefs.RowPins)
		}
		for session, want := range map[any]string{firstID: "high", secondID: "high", legacyID: "medium"} {
			context := call("session_context", doc{"sessionId": session}, 200)
			if context["botId"] != bot {
				t.Fatalf("session_context lost the bot association: %v", context)
			}
			var effort string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT data->>'effort' FROM execution WHERE session_id = $1 ORDER BY seq DESC LIMIT 1", session).Scan(&effort); err != nil || effort != want {
				t.Fatalf("stored effort for %v = %q, %v, want %q", session, effort, err, want)
			}
		}

		var listed contract.SessionsListReply
		e.opInto(t, "sessions_list", doc{"filter": doc{"botId": []string{bot}}, "group": "attention", "sort": "-activity"}, headers, &listed)
		if len(listed.Sessions) != 3 {
			t.Fatalf("bot filter returned %+v", listed.Sessions)
		}
		for _, row := range listed.Sessions {
			want := contract.SessionOrigin("direct")
			if row.Id == legacyID {
				want = "bot"
			}
			if row.Origin == nil || *row.Origin != want || string(row.SortKey[0]) != `"3"` {
				t.Fatalf("unexpected origin or attention group for %s: %v %s", row.Id, row.Origin, row.SortKey[0])
			}
		}
		call("bot_stop", doc{"botId": bot, "expectedExecutionId": unrelated["executionId"]}, 409)
		if changes := contract.Operations["sessions_list"].Changes; !slices.Equal(changes, []string{"session", "execution", "question", "bot"}) {
			t.Fatalf("sessions_list invalidates on %v", changes)
		}
		var bots contract.BotListReply
		e.opInto(t, "bot_list", doc{"projectId": "specq"}, headers, &bots)
		item := slices.IndexFunc(bots.Bots, func(b contract.BotListItem) bool { return b.Id == bot })
		if item < 0 || len(bots.Bots[item].ActiveRuns) != 3 || deref(bots.Bots[item].ConversationId) != legacyID {
			t.Fatalf("bot list omitted the active conversations or legacy destination: %+v", bots.Bots)
		}
		// Stop in one conversation ends the run that conversation shows. The bot's older and newer runs go on.
		e.opInto(t, "session_view", doc{"sessionId": secondID}, headers, &view)
		var one contract.ExecutionStopReply
		e.opInto(t, "execution_stop", doc{"executionId": deref(view.Composer.ActiveExecutionId)}, headers, &one)
		e.opInto(t, "bot_get", doc{"botId": bot}, headers, &detail)
		var left []string
		for _, run := range detail.Bot.ActiveRuns {
			left = append(left, run.SessionId)
		}
		if one.Stop.State != "cancelled" || deref(one.SessionId) != secondID || !slices.Equal(left, []string{legacyID, firstID.(string)}) {
			t.Fatalf("stop of one conversation: %+v, runs left in %v", one, left)
		}
		var stopped contract.BotStopAllReply
		e.opInto(t, "bot_stop_all", doc{"botId": bot}, headers, &stopped)
		if len(stopped.Outcomes) != 2 {
			t.Fatalf("bulk stop reported %+v", stopped)
		}
		for _, outcome := range stopped.Outcomes {
			if outcome.Stop.State != "cancelled" || outcome.ExecutionId == unrelated["executionId"] {
				t.Fatalf("unexpected stop outcome: %+v", outcome)
			}
		}
		e.opInto(t, "bot_get", doc{"botId": other}, headers, &detail)
		if len(detail.Bot.ActiveRuns) != 1 || detail.Bot.ActiveRuns[0].ExecutionId != unrelated["executionId"] {
			t.Fatalf("bulk stop changed another bot's run: %+v", detail.Bot.ActiveRuns)
		}

		// Finish a new bot run through the execution state machine so it records the quiet verdict as production does.
		var routine contract.BotRunReply
		e.opInto(t, "bot_run", doc{"botId": bot, "requestId": newID()}, headers, &routine)
		if routine.Run == nil || routine.Run.ExecutionId == nil || routine.SessionId != legacyID {
			t.Fatalf("expected another run in the bot conversation: %+v", routine)
		}
		if by := deref(routine.Run.SentBy); by == "" || strings.Contains(by, "@") {
			t.Errorf("bot_run names who asked by the login: %q", by)
		}
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			_, err := executionTransition(q, *routine.Run.ExecutionId, executionEvent{To: "succeeded", Observation: "confirmed"})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		var checks contract.BotRunsReply
		// The run that asked for it is its sender, not the login whose rights it has; this one names no run that is known.
		lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"traceActor":"execution:invented"}' WHERE id=$1`, *routine.Run.ExecutionId)
		e.opInto(t, "bot_runs", doc{"botId": bot, "quiet": true}, headers, &checks)
		if len(checks.Runs) != 1 || checks.Runs[0].Id != routine.Run.Id || deref(checks.Runs[0].SentBy) != "Agent" {
			t.Fatalf("quiet history did not include the completed run: %+v", checks.Runs)
		}
		e.opInto(t, "sessions_list", doc{"filter": doc{"botId": []string{bot}}, "group": "attention", "limit": 1}, headers, &listed)
		if listed.Total != 2 || len(listed.Sessions) != 1 || listed.Sessions[0].Id == legacyID {
			t.Fatalf("the routine conversation was not folded before paging: %+v", listed)
		}
		e.opInto(t, "sessions_list", doc{"filter": doc{"botId": []string{bot}, "origin": []string{"direct"}}}, headers, &listed)
		if len(listed.Sessions) != 2 || slices.ContainsFunc(listed.Sessions, func(row contract.SessionRow) bool { return row.Id == legacyID }) {
			t.Fatalf("the Direct chat filter included a run or lost a chat: %+v", listed.Sessions)
		}

		conn, err := pgx.Connect(e.ctx, testPGURL("fleet_app", e.dbName, e.sockDir, e.pgPort))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(e.ctx)
		if _, err := conn.Exec(e.ctx, "SET fleet.project_ids='specq'"); err != nil {
			t.Fatal(err)
		}
		order, err := sessionOrderOf(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, archived := range []bool{false, true} {
			statement, args, err := sqlSessionPage(rowFilter{BotIDs: []string{bot}, Archived: archived}, order, nil, 10)
			if err != nil {
				t.Fatal(err)
			}
			var plan []byte
			if err := conn.QueryRow(e.ctx, "EXPLAIN (FORMAT JSON, COSTS OFF) "+statement, args...).Scan(&plan); err != nil {
				t.Fatal(err)
			}
			t.Logf("sessions_list archived=%t plan as fleet_app with fleet.project_ids=specq: %s", archived, plan)
		}
	})

	// A worker profile whose file is gone (replacedProfiles). An open conversation goes on with the copy it stored and its
	// native session. A start in a project that still names the old profile as its worker gets coding-worker.
	t.Run("replaced worker profile", func(t *testing.T) {
		const stored = `{"id":"claude-worker","harness":"claude","model":"sonnet","effort":null,"instructionRole":"system","instructions":"Invented old rules.","connections":["youtrack"],"mcpServers":[],"skills":["code-review"],"tools":["Read","Bash"]}`
		lifecycleSQL(t, e, "INSERT INTO definition(kind,id,path,head,ever_shipped,access_version,retired_at) VALUES ('agent','claude-worker','config/agents/claude-worker.json',1,true,1,now())")
		lifecycleSQL(t, e, "INSERT INTO definition_revision(kind,id,revision,content,content_sha,source,actor_kind,message,at) VALUES ('agent','claude-worker',1,$1,'invented','repo','system','Invented',now())", stored)
		for name, start := range map[string]bool{"open conversation": false, "new start": true} {
			session, native := newID(), "earlier-native"
			if start {
				var opened contract.SessionStartReply
				e.opInto(t, "session_start", doc{"projectId": "desiign", "role": "worker", "requestId": newID()}, e.ownerHeaders(), &opened)
				session, native = opened.SessionId, ""
			} else {
				lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,project_id,payload) VALUES ($1,$2,'desiign',jsonb_build_object('access','read','nativeSessionId',$3::text,'agentConfig',$4::text::jsonb))`, session, testOwnerEmail, native, stored)
			}
			if code, reply := e.callJSON(t, "POST", "/api/ops/message_send", doc{"sessionId": session, "requestId": newID(), "text": "Invented"}, e.ownerHeaders()); code != 200 {
				t.Errorf("%s: %d %v", name, code, reply)
				continue
			}
			var id, held string
			var same bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT x.data->'agentConfig'->>'id', x.data->'agentConfig'=$2::text::jsonb, coalesce(s.payload->>'nativeSessionId','')
				FROM execution x JOIN session s ON s.id=x.session_id WHERE s.id=$1`, session, stored).Scan(&id, &same, &held); err != nil {
				t.Fatal(name, err)
			}
			if want := map[bool]string{false: "claude-worker", true: "coding-worker"}[start]; id != want || same == start || held != native {
				t.Errorf("%s runs %s, want %s; the stored copy %v, native session %q", name, id, want, same, held)
			}
			lifecycleSQL(t, e, "UPDATE execution SET state='cancelled',ended_at=now() WHERE session_id=$1", session)
		}
	})

	t.Run("server changes", func(t *testing.T) {
		const grant, conn = "grant:server-changes", "desiign-server"
		lifecycleSQL(t, e, `INSERT INTO access_server(id,address,host_key) VALUES('invented','127.0.0.1','ssh-ed25519 invented'),('invented2','127.0.0.1','ssh-ed25519 invented')`)
		lifecycleSQL(t, e, `INSERT INTO access_grant(id,project_id,server_id,kind,level,state,request_id,asked_by,payload) VALUES($1,'desiign','invented','server','write','ready','r','x',$2::text::jsonb)`,
			grant, string(jsonBytes(doc{"connection": conn, "scope": doc{"services": []string{"caddy"}}, "people": []string{testOwnerEmail}})))
		reads := map[string]string{"desiign-invented-server": "invented", "desiign-invented2-server": "invented2"} // read grants beside it
		for name, server := range reads {
			lifecycleSQL(t, e, `INSERT INTO access_grant(id,project_id,server_id,kind,level,state,request_id,asked_by,payload,expires_at) VALUES($1,'desiign',$2,'server','read','ready',$1,'x',$3::text::jsonb,now()+interval '1 hour')`,
				"grant:"+name, server, string(jsonBytes(doc{"connection": name, "scope": doc{"services": []string{"caddy", "live"}}, "people": []string{testOwnerEmail}})))
		}
		project, director := "desiign", testOwnerEmail
		if err := e.app.store.Write(e.ctx, scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail)), []string{GLOBAL, DISPATCH}, func(q *Request) error {
			for name := range reads {
				g, _, err := accessGrantGet(q, "grant:"+name)
				if err != nil {
					return err
				}
				if err := accessConnectionPut(q, g, name, nil); err != nil {
					return err
				}
				// How the key is paid outlives the next write of its grant.
				for _, want := range []contract.Billing{contract.BillingPerUse, contract.BillingUnknown} {
					c, err := apiConnectionMaybe(q, "connection:"+name)
					if err != nil || c == nil || valueOr(c.Billing) != want {
						t.Fatalf("the payment mark of %s: %+v (%v), want %s", name, c, err, want)
					}
					c.billingMark = billingFrom(contract.BillingUnknown)
					if err := accessConnectionPut(q, g, name, c); err != nil {
						return err
					}
				}
			}
			g, _, err := accessGrantGet(q, grant)
			if err != nil {
				return err
			}
			if err := apiConnectionPut(q, apiConnection{ID: "connection:" + conn, Name: conn, Provider: serverCommandsProvider, Holder: testOwnerEmail,
				Intake: "all", Tools: accessConnectionTools(g), Access: connAccess{Projects: []string{project}}}); err != nil {
				return err
			}
			for _, c := range []struct {
				name    string
				run     mintRun
				changes bool
			}{
				{"worker", mintRun{SessionRole: "worker", SessionProfile: "coding-worker"}, true},
				{"reviewer", mintRun{SessionRole: "reviewer"}, false},
				{"review without a role", mintRun{SessionProfile: claudeReviewProfile}, false},
				{"read-only run", mintRun{ReadOnly: true}, false},
				{"agent step of a pipeline", mintRun{PipelineRunID: ptr("run")}, false},
				{"api step of a pipeline", mintRun{Step: true}, false},
			} {
				c.run.ProjectID, c.run.DirectedBy = &project, &director
				got, err := mintGrantFor(q, c.run, []string{accessGrantAll})
				if err != nil {
					return err
				}
				if text := string(jsonBytes(got.Connections)); strings.Contains(text, "server_restart") != c.changes || strings.Contains(text, "server_release") != c.changes || !strings.Contains(text, "server_logs") {
					t.Errorf("%s: %s", c.name, text)
				} else if !strings.Contains(text, "Server invented of project desiign") || !strings.Contains(text, "Server invented2 of project desiign") ||
					strings.Contains(text, "read, restart and release caddy") != c.changes {
					t.Errorf("%s cannot tell its servers apart: %s", c.name, text)
				}
			}
			holders := func(conn string) (n int) {
				snap, err := connSnapshot(q)
				if err != nil {
					t.Fatal(err)
				}
				for _, tok := range snap.Tokens {
					if slices.Contains(tok.Connections, conn) {
						n++
					}
				}
				if a := snap.Connections["desiign-invented-server"].Access; a == nil || a.ExpiresAt == nil || deref(a.Project) != project || deref(a.Server) != "invented" {
					t.Errorf("the read grant is published as %s", jsonBytes(a))
				}
				return n
			}
			if n := holders(conn); n != 6 {
				t.Errorf("%d tokens reach the grant of their director, want 6", n)
			}
			if _, err := accessGrantPeople(q, &contract.AccessGrantPeopleRequest{Grant: grant, Remove: []string{testOwnerEmail}}); err != nil {
				return err
			}
			if n := holders(conn); n != 0 {
				t.Errorf("%d tokens reach a grant that names nobody", n)
			}
			if n := holders("desiign-invented-server"); n != 6 {
				t.Errorf("%d tokens keep the read grant, want 6", n)
			}
			got, err := mintGrantFor(q, mintRun{ProjectID: &project, DirectedBy: &director, SessionRole: "worker"}, []string{conn})
			if err == nil && len(got.Connections) != 0 {
				t.Errorf("a new run got a grant that names nobody: %s", jsonBytes(got.Connections))
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			set  string
			want bool
		}{
			{"state='ready'", true}, {"expires_at=now()-interval '1 second'", false}, {"expires_at=NULL", true}, {"state='revoking'", false},
			{"state='asked'", false}, {"state='provisioning'", false}, {"state='ready',deleted_at=now()", false}, {"deleted_at=NULL", true},
		} {
			if err := pgx.BeginFunc(e.ctx, e.ownerStore.pool, func(tx pgx.Tx) error {
				if _, err := tx.Exec(e.ctx, "SELECT set_config('fleet.project_ids','*',true), set_config('fleet.deleted','on',true)"); err != nil {
					return err
				}
				tag, err := tx.Exec(e.ctx, "UPDATE access_grant SET "+c.set+" WHERE id='grant:desiign-invented-server'")
				if err == nil && tag.RowsAffected() != 1 {
					t.Errorf("%s changed %d grants, want 1", c.set, tag.RowsAffected())
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				snap, err := connSnapshot(q)
				if a := snap.Connections["desiign-invented-server"].Access; err == nil && (a != nil) != c.want {
					t.Errorf("after %s the grant is published as %s", c.set, jsonBytes(a))
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("published head", func(t *testing.T) {
		const branch, head, foreign = "fleet/invented", "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
		for _, c := range []struct {
			name, action, number, branch, head string // of the intent; the question is PR 7, branch and head
			otherTask, otherProject, want      bool
		}{
			{name: "an ordinary publish names no PR", action: "publish_draft", branch: branch, head: head, want: true},
			{name: "this PR", action: "republish_draft", number: "7", branch: branch, head: head, want: true},
			{name: "another PR", action: "publish_draft", number: "8", branch: branch, head: head},
			{name: "a republish without its PR", action: "republish_draft", branch: branch, head: head},
			{name: "another head", action: "publish_draft", branch: branch, head: foreign},
			{name: "another branch", action: "publish_draft", branch: "fleet/other", head: head},
			{name: "another task", action: "publish_draft", branch: branch, head: head, otherTask: true},
			{name: "another project", action: "publish_draft", branch: branch, head: head, otherProject: true},
		} {
			task, run, project := newID(), newID(), "fleet"
			lifecycleTask(t, e, task, newID(), run, "running")
			lifecycleSQL(t, e, "UPDATE execution SET project_id='fleet' WHERE id=$1", run)
			lifecycleSQL(t, e, `INSERT INTO audit_log(id,actor,target,field,project_id,value) VALUES (gen_random_uuid()::text,'invented','execution:' || $1::text,'publishing_intent','fleet',
				jsonb_strip_nulls(jsonb_build_object('action',$2::text,'number',nullif($3::text,'')::bigint,'branch',$4::text,'head',$5::text)))`, run, c.action, c.number, c.branch, c.head)
			if c.otherTask {
				task = newID()
			}
			if c.otherProject {
				project = "other"
			}
			got, err := db.New(e.ownerStore.pool).AuditDraftHeadAuthorized(e.ctx, db.AuditDraftHeadAuthorizedParams{ProjectID: project, TaskID: task, Branch: branch, HeadSha: head, Number: "7"})
			if err != nil || got != c.want {
				t.Errorf("%s: authorized %v, %v, want %v", c.name, got, err, c.want)
			}
		}
	})

	t.Run("activity", func(t *testing.T) {
		const host = "activity-host"
		secret := e.registerHost(t, host)
		old, recent := now.Add(-2*time.Hour), now.Add(-5*time.Minute)
		cases := []struct {
			id, event string
			at        time.Time
			delta     bool
			payload   string
			silent    bool
		}{
			{"recent-tool-call", "item.completed", recent, false, `{"data":{"fleetNormalized":{"blocks":[{"kind":"tool"}]}}}`, false},
			{"recent-thought", "acp.update", recent, true, `{"data":{"fleetNormalized":{},"update":{"sessionUpdate":"agent_thought_chunk"}}}`, false},
			{"old-tool-call", "item.completed", old, false, `{"data":{"fleetNormalized":{"blocks":[{"kind":"tool"}]}}}`, true},
			{"recent-limit-reading", "limit_reading", recent, false, `{"data":{"fleetNormalized":{}}}`, true},
			{"recent-worktree-reading", "worktree.observation", recent, false, `{"data":{"dirty":true}}`, true},
		}
		ids := []string{}
		for _, c := range cases {
			ids = append(ids, c.id)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,host_id,harness,started_at,last_seen_at,data)
				VALUES ($1,'agent_run','running','confirmed','specq',$2,'codex',$3,$4,'{}')`, c.id, host, old, now)
			lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,project_id,delta,type,event_seq,at,updated_at,payload)
				VALUES ('event-' || $1,$1,'specq',$2,$3,1,$4,$4,$5::jsonb)`, c.id, c.delta, c.event, c.at, c.payload)
		}
		lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ($1,$2,jsonb_build_object('activeExecutions',$3::jsonb))
			ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at,payload=excluded.payload`, host, now, string(jsonBytes(ids)))
		stopped, stuck := map[string]bool{}, map[string]bool{} // the one-hour stop and the 30-minute rule
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			cutoff, idle := now.Add(-time.Hour), (30 * time.Minute).Seconds()
			silent, err := q.db().SilentNativeTurns(q.ctx(), db.SilentNativeTurnsParams{Cutoff: tsOf(&cutoff)})
			for _, r := range silent {
				stopped[r.ID] = true
			}
			if err != nil {
				return err
			}
			rows, err := q.db().RulesStuckExecutions(q.ctx(), idle)
			for _, r := range rows {
				stuck[r.ID] = r.Idle >= idle
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, c := range cases {
			if stopped[c.id] != c.silent || stuck[c.id] != c.silent {
				t.Errorf("%s: stopped %v, stuck %v, want %v", c.id, stopped[c.id], stuck[c.id], c.silent)
			}
		}

		// Exercise the authenticated write path. Report-only polls replace the current
		// list with unknown while preserving the prior command and list timestamps.
		const attempt, start = "old-tool-call", "old-tool-start"
		lifecycleSQL(t, e, "INSERT INTO command(id,execution_id,host_id,kind,status,payload) VALUES($1,$2,$3,'start','started','{}')", start, attempt, host)
		lifecycleSQL(t, e, "UPDATE execution SET last_seen_at=$2 WHERE id=$1", attempt, old)
		poll := func(reportOnly bool, b contract.PollRequest) contract.PollReply {
			t.Helper()
			b.HostId = host
			path := contract.RoutePoll.Path + "?wait=1ms"
			if reportOnly {
				path = contract.RoutePoll.Path + "?report=1"
			}
			status, out := e.callJSON(t, "POST", path, b, map[string]string{"Authorization": "Bearer " + secret})
			if status != 200 {
				t.Fatalf("poll: %d %v", status, out)
			}
			var reply contract.PollReply
			if err := json.Unmarshal(jsonBytes(out), &reply); err != nil {
				t.Fatal(err)
			}
			return reply
		}
		poll(false, contract.PollRequest{ActiveExecutions: ids})
		observation := func() hostPollObservationPayload {
			t.Helper()
			row, err := db.New(e.ownerStore.pool).HostObservationOf(e.ctx, host)
			if err != nil {
				t.Fatal(err)
			}
			var v hostPollObservationPayload
			if err := json.Unmarshal(row.Payload, &v); err != nil {
				t.Fatal(err)
			}
			return v
		}
		previous := observation()
		reply := poll(true, contract.PollRequest{})
		current := observation()
		if previous.LastCommandPollAt == 0 || previous.LastActivityListAt == 0 ||
			current.LastCommandPollAt != previous.LastCommandPollAt ||
			current.LastActivityListAt != previous.LastActivityListAt || current.ActiveExecutions != nil {
			t.Fatalf("report-only advanced command or list freshness: before %+v, after %+v", previous, current)
		}
		if !slices.ContainsFunc(reply.AttemptProbeTargets, func(x contract.AttemptProbeTarget) bool { return x.ExecutionId == attempt && x.CommandId == start }) {
			t.Fatalf("probe missing for %s: %v", attempt, reply.AttemptProbeTargets)
		}
		candidate := func(want string) {
			t.Helper()
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				rows, err := q.db().DispLostCandidates(q.ctx(), lostCandidateParams([]string{attempt}))
				if err != nil {
					return err
				}
				got := ""
				if len(rows) != 0 {
					got = lostCandidateCause(rows[0])
				}
				if got != want {
					return fmt.Errorf("reconciliation cause %q, want %q", got, want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		candidate("")
		for _, state := range []contract.AttemptProbeState{
			contract.AttemptProbeStateWorkerPresent, contract.AttemptProbeStateWorkerAbsent,
			contract.AttemptProbeStateJournalUnavailable, contract.AttemptProbeStateDeliveryPending,
		} {
			poll(true, contract.PollRequest{AttemptObservations: []contract.AttemptObservation{{ExecutionId: attempt, State: state}}})
			candidate("")
		}
		if err := observeIncompleteAttempts(e.ctx, e.app, now); err != nil {
			t.Fatal(err)
		}
		row, err := db.New(e.ownerStore.pool).ProblemOpenGet(e.ctx, "problem:executor-attempt-observation:"+attempt)
		if err != nil || !strings.Contains(string(row.Data), "delivery_pending") {
			t.Fatalf("pending delivery Problem: %s, %v", row.Data, err)
		}
		poll(true, contract.PollRequest{AttemptObservations: []contract.AttemptObservation{
			{ExecutionId: attempt, CommandId: start, State: contract.AttemptProbeStateSettled},
		}})
		candidate("executor_attempt_settled")
		task := newID()
		lifecycleSQL(t, e, "INSERT INTO task(id,project_id,title,state,directed_by) VALUES($1,'specq','Held attempt','paused',$2)", task, testOwnerEmail)
		lifecycleSQL(t, e, "UPDATE execution SET task_id=$2 WHERE id=$1", attempt, task)
		candidate("")

	})

	t.Run("dependency", func(t *testing.T) {
		const project = "desiign"
		code, task := e.callJSON(t, "POST", "/api/ops/task_create",
			doc{"projectId": project, "title": "Invented pipeline task", "held": true}, e.ownerHeaders())
		if code != 200 {
			t.Fatalf("create pipeline task: %d %v", code, task)
		}
		// Why a task stands still: a free text is shown and gates nothing, fplan stays the gate.
		const why = "Waits for <b>the vendor</b>; ends when the key arrives"
		for _, c := range []struct {
			op             string
			body           doc
			shown, release string
			code           int
		}{
			{"task_hold", doc{"reason": why}, "Held: " + why, "task_release", 200},
			{"task_hold", doc{}, "Held: no reason given", "task_release", 200},
			{"task_update", doc{"action": "pause", "holdReason": why}, "Paused: " + why, "task_update", 200},
			{"task_hold", doc{"reason": "fplan"}, "Held: waits for the owner's agreement round (fplan)", "task_release", 409},
		} {
			_, made := e.callJSON(t, "POST", "/api/ops/task_create", doc{"projectId": project, "title": "Invented paused task"}, e.ownerHeaders())
			c.body["taskId"] = made["id"]
			if code, reply := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": made["id"], "action": "pause", "holdReason": "fplan"}, e.ownerHeaders()); code != 400 {
				t.Errorf("a pause took the gate: %d %v", code, reply)
			}
			_, held := e.callJSON(t, "POST", "/api/ops/"+c.op, c.body, e.ownerHeaders())
			outcome, _ := held["outcome"].(map[string]any)
			next, _ := held["nextAction"].(map[string]any)
			_, text, _ := strings.Cut(c.shown, ": ")
			if release, _ := next["releaseCondition"].(string); outcome["reason"] != c.shown || !strings.HasSuffix(release, text) {
				t.Errorf("%s %v shows %v and %v", c.op, c.body, outcome, next)
			}
			if code, _ := e.callJSON(t, "POST", "/api/ops/task_hold", doc{"taskId": made["id"], "reason": why}, e.ownerHeaders()); code != 409 {
				t.Errorf("a second reason replaced the first: %d", code)
			}
			// The text of a task that already stands still is corrected without letting it go, but never the gate.
			const later = "Waits for the owner; ends with his answer"
			state, _, _ := strings.Cut(c.shown, ": ")
			var logged int
			if code, reply := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": made["id"], "holdReason": later}, e.ownerHeaders()); code != c.code {
				t.Errorf("new text after %v: %d %v", c.body, code, reply)
			} else if shown, _ := reply["outcome"].(map[string]any); code == 200 && (reply["state"] != "paused" || reply["heldBy"] != held["heldBy"] || shown["reason"] != state+": "+later) {
				t.Errorf("new text after %v shows %v", c.body, reply)
			}
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM audit_log WHERE target='task:'||$1::text AND field='holdReason' AND value=to_jsonb($2::text)", made["id"], later).Scan(&logged); err != nil || (logged == 1) != (c.code == 200) {
				t.Errorf("audit rows of the new text after %v: %d %v", c.body, logged, err)
			}
			if code, _ := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": made["id"], "holdReason": "fplan"}, e.ownerHeaders()); code != 409 {
				t.Errorf("a text became the gate: %d", code)
			}
			if code, _ := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": made["id"], "holdReason": strings.Repeat("x", 501)}, e.ownerHeaders()); code != map[int]int{200: 400, 409: 409}[c.code] {
				t.Errorf("a text of 501 characters: %d", code)
			}
			if code, reply := e.callJSON(t, "POST", "/api/ops/"+c.release, doc{"taskId": made["id"], "action": "resume"}, e.ownerHeaders()); code != c.code {
				t.Errorf("release after %v: %d %v, want %d", c.body, code, reply, c.code)
			}
			// History keeps who stopped it and why after the task has moved on; the gate is no reason to cancel.
			end, given := "task_cancel", firstString(jsonPathString(jsonBytes(c.body), "reason"), jsonPathString(jsonBytes(c.body), "holdReason"))
			if c.op == "task_update" {
				end = c.op
			}
			want := map[string]string{"paused": firstString(given, "no reason given"), "cancelled": firstString(given, "no reason given")}
			body := doc{"taskId": made["id"], "action": "cancel", "reason": given}
			if given == "fplan" {
				if code, reply := e.callJSON(t, "POST", "/api/ops/"+end, body, e.ownerHeaders()); code != 400 {
					t.Errorf("a cancel took the gate: %d %v", code, reply)
				}
				body["reason"], want["cancelled"] = "", "no reason given"
			}
			if code, reply := e.callJSON(t, "POST", "/api/ops/"+end, body, e.ownerHeaders()); code != 200 {
				t.Errorf("cancel after %v: %d %v", c.body, code, reply)
			}
			var history contract.HistoryViewReply
			_, entries := e.callJSON(t, "POST", "/api/ops/history_view", doc{"taskId": made["id"], "kinds": []string{"task"}}, e.ownerHeaders())
			if err := json.Unmarshal(jsonBytes(entries), &history); err != nil {
				t.Fatal(err)
			}
			for _, entry := range history.Entries {
				if reason, ok := want[entry.Verb]; ok && jsonPathString(jsonBytes(entry.Detail), "reason") == reason && entry.Signature != nil && entry.Signature.Whom != "" &&
					string(entry.Detail["held"]) == strconv.FormatBool(entry.Verb == "paused" && c.op == "task_hold") {
					delete(want, entry.Verb)
				}
			}
			if len(want) > 0 {
				t.Errorf("History after %v lacks %v: %s", c.body, want, jsonBytes(entries))
			}
		}
		architect := Person{Email: "architect@trial.test", Roles: []string{"architect"}, Grants: []personGrant{{Kind: "project", ID: project}}}
		withoutGrant := architect
		withoutGrant.Grants = nil
		for _, c := range []struct {
			name   string
			person *Person
			caller *appCaller
			status int
		}{
			{name: "project architect", person: &architect},
			{name: "project grant missing", person: &withoutGrant, status: 404},
			{name: "app pipeline grant", person: &architect, caller: &appCaller{ProjectID: project}, status: 403},
		} {
			request := scopedRequest(e.ctx, e.app, c.person)
			request.caller = c.caller
			err := e.app.store.Read(e.ctx, request, func(q *Request) error {
				return authorizePrimaryPipeline(q, task["id"].(string), project)
			})
			var refused *HTTPError
			if c.status == 0 && err != nil || c.status != 0 && (!errors.As(err, &refused) || refused.Code != c.status) {
				t.Errorf("%s: primary pipeline admission returned %v, want status %d", c.name, err, c.status)
			}
		}

		for _, id := range []string{"dep-a", "dep-b", "dep-c"} {
			lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,expected_outcome,state,directed_by) VALUES($1,'desiign',$1,'','queued',$2)`, id, testOwnerEmail)
		}
		link := func(task, on string) (int, map[string]any) {
			return e.callJSON(t, "POST", "/api/ops/task_dependency_set", doc{"taskId": task, "dependsOn": on, "action": "add"}, e.ownerHeaders())
		}
		for _, l := range [][2]string{{"dep-b", "dep-a"}, {"dep-c", "dep-b"}} {
			if code, body := link(l[0], l[1]); code != 200 {
				t.Fatalf("%s after %s: %d %v", l[0], l[1], code, body)
			}
		}
		code, body := link("dep-a", "dep-c")
		if msg, _ := body["message"].(string); code != 409 || !strings.HasPrefix(msg, "This link creates a cycle. ") {
			t.Errorf("a cycle over three tasks, none of which could start: %d %v", code, body)
		}
		// A failed task that nobody needs any more is cancelled with a reason; what waits for it neither starts nor closes.
		lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,wait_reason,directed_by) VALUES('gone','desiign','Invented failure','failed',NULL,$1),
			('after-gone','desiign','Invented dependent','waiting','dependency',$1)`, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO task_dependency(task_id,depends_on_task_id,kind,project_id) VALUES('after-gone','gone','blocks','desiign')`)
		cancel := func(id, reason string, want int) {
			t.Helper()
			if code, body := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": id, "action": "cancel", "reason": reason}, e.ownerHeaders()); code != want {
				t.Errorf("cancel %s, reason %q: %d %v, want %d", id, reason, code, body, want)
			}
		}
		cancel("gone", " ", 400)
		cancel("gone", "Its subject is gone", 200)
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			step, _, err := decideTaskAction(q, now, db.TaskWake{SourceID: "after-gone"})
			if err == nil && step != "dependency recovery" {
				err = fmt.Errorf("the dependent went on: %s", step)
			}
			return err
		}); err != nil {
			t.Error(err)
		}
		var ended string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT string_agg(concat_ws(':',state,hold_reason),' ' ORDER BY id DESC) FROM task WHERE id IN ('gone','after-gone')`).Scan(&ended); err != nil || ended != "cancelled:Its subject is gone waiting" {
			t.Errorf("after the cancel: %q %v", ended, err)
		}
		for _, step := range []struct {
			name, sql string
			ready     bool
		}{
			{"delivered", `UPDATE task SET state='waiting',wait_reason='delivered' WHERE id='dep-a'`, false},
			{"completed with nothing to accept", `UPDATE task SET state='completed',wait_reason=NULL WHERE id='dep-a'`, true},
			{"completed, its delivery not accepted", `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES('dep-a','desiign','{"delivered":true}','k')`, false},
			{"accepted", `UPDATE task SET accepted_at=now(),accepted_by='owner' WHERE id='dep-a'`, true},
		} {
			lifecycleSQL(t, e, step.sql)
			var ready bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT task_result_ready('dep-a')`).Scan(&ready); err != nil || ready != step.ready {
				t.Errorf("predecessor %s: ready %v, %v, want %v", step.name, ready, err, step.ready)
			}
		}

		// Persist delivery through the coordinator's writer, then exercise the explicit action at its API.
		installed := deliveryMergedPR{
			Repo: "invented/repository", URL: "https://github.com/invented/repository/pull/1", Number: 1,
			HeadSHA: strings.Repeat("a", 40), MergeSHA: strings.Repeat("b", 40),
			MergedAt: now.Add(-time.Hour).Format(time.RFC3339), DeliveredAt: now.Add(-time.Minute).Format(time.RFC3339),
			Stage: "installed", Delivered: true,
		}
		retainAt := func(proof deliveryMergedPR, at time.Time) {
			t.Helper()
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				row, err := taskLoad(q, "dep-a")
				if err != nil {
					return err
				}
				return retainTaskDelivery(q, row, proof, at)
			}); err != nil {
				t.Fatal(err)
			}
		}
		retain := func(proof deliveryMergedPR) { t.Helper(); retainAt(proof, now) }
		lifecycleSQL(t, e, "DELETE FROM task_delivery_result WHERE task_id='dep-a'")
		lifecycleSQL(t, e, "UPDATE task SET state='waiting',accepted_at=NULL,accepted_by=NULL WHERE id='dep-a'")
		waive := func(reason string, want int) {
			t.Helper()
			code, body := e.callJSON(t, "POST", "/api/ops/task_update",
				doc{"taskId": "dep-b", "waiveDependencyId": "dep-a", "reason": reason}, e.ownerHeaders())
			if code != want {
				t.Fatalf("waive status %d, want %d: %v", code, want, body)
			}
		}
		merged := installed
		merged.Stage = "merged"
		retain(merged)
		waive("Invented decision", 409)
		rolledBack := installed
		rolledBack.RollbackConfirmed = true
		retain(rolledBack)
		waive("Invented decision", 409)
		retain(installed)
		// Another look at the same installation stores its time and wakes the task once an hour; a changed delivery
		// wakes it at once. A settled task with its result on offer is not missing a wake.
		nextRelease := installed
		nextRelease.InstalledOn = []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261229.114"}}
		hour := now.Truncate(time.Hour).Add(2 * time.Hour) // the next full hour can be within the five minutes that skip a look
		for _, look := range []struct {
			name string
			pr   deliveryMergedPR
			at   time.Time
			wake bool
		}{
			{"first of the hour", installed, hour, true},
			{"six minutes later", installed, hour.Add(6 * time.Minute), false},
			{"the hosts run the next release", nextRelease, hour.Add(12 * time.Minute), false},
			{"rolled back", rolledBack, hour.Add(18 * time.Minute), true},
			{"installed again", installed, hour.Add(24 * time.Minute), true},
			{"the next hour", installed, hour.Add(time.Hour), true},
		} {
			lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,project_id,disposition) VALUES('task:dep-a','task','dep-a','dep-a','desiign','settled')
				ON CONFLICT (id) DO UPDATE SET disposition='settled'`)
			retainAt(look.pr, look.at)
			var woken bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT disposition IS NULL FROM task_wake WHERE id='task:dep-a'`).Scan(&woken); err != nil || woken != look.wake {
				t.Errorf("delivery look %s: woken %v, %v, want %v", look.name, woken, err, look.wake)
			}
		}
		for reason, missing := range map[string]bool{"delivered": false, "awaiting design": true} {
			lifecycleSQL(t, e, `UPDATE task_wake SET disposition='settled' WHERE id='task:dep-a'`)
			lifecycleSQL(t, e, `UPDATE task SET wait_reason=$1,delivered_result='{}' WHERE id='dep-a'`, reason)
			ids, err := db.New(e.ownerStore.pool).TaskWakeAuditTasks(e.ctx, db.TaskWakeAuditTasksParams{Lim: taskWakeCohort, RecoveryWindowSeconds: 3600})
			if err != nil || slices.Contains(ids, "dep-a") != missing {
				t.Errorf("%s: audit restores the wakes of %v, %v, want dep-a %v", reason, ids, err, missing)
			}
		}
		lifecycleSQL(t, e, `UPDATE task SET wait_reason='delivered',delivered_result=NULL WHERE id='dep-a'`)
		retain(installed)
		lifecycleSQL(t, e, `UPDATE task SET state='failed',wait_reason=NULL WHERE id='dep-a'`)
		cancel("dep-a", "Not needed", 409) // its change is installed: that result is completed, never dropped
		lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason='delivered' WHERE id='dep-a'`)
		waive("", 400)
		var waiting bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT NOT task_result_ready('dep-a')").Scan(&waiting); err != nil || !waiting {
			t.Fatalf("verified installation must still block: waiting %t, %v", waiting, err)
		}
		// The process can exit normally after reporting a failed live check.
		run := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,project_id,directed_by,started_at,ended_at)
			VALUES($1,'agent_run','succeeded','confirmed','dep-a','desiign',$2,now(),now())`, run, testOwnerEmail)
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			proof, err := q.db().TaskDeliveryProof(q.ctx(), "dep-a")
			if err != nil {
				return err
			}
			if err := q.db().TaskDeliveryVerificationAdmit(q.ctx(), db.TaskDeliveryVerificationAdmitParams{
				VerificationKey: proof.VerificationKey, TaskID: "dep-a", ProjectID: proof.ProjectID,
				ExecutionID: run, Deadline: now.Add(time.Minute), Attempt: 1,
			}); err != nil {
				return err
			}
			result, err := executionGetAs[agentExecution](q, run)
			if err != nil {
				return err
			}
			result.StartedAt, result.FinishedAt = jsonBytes(now.UnixMilli()), jsonBytes(now.UnixMilli())
			result.Report = &contract.WorkerReport{Outcome: "failed", Summary: ptr("Invented regression")}
			return executionPut(q, &result)
		}); err != nil {
			t.Fatal(err)
		}
		waive("Invented decision", 409)
		// A later successful keyed retry needs no admission. An unrelated
		// implementation failure after it does not invalidate the installation.
		for _, outcome := range []string{"succeeded", "failed"} {
			id := newID()
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,project_id,directed_by)
				VALUES($1,'agent_run',$2::execution_state,'confirmed','dep-a','desiign',$3)`, id, outcome, testOwnerEmail)
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				result, err := executionGetAs[agentExecution](q, id)
				if err != nil {
					return err
				}
				timestamp := now.Add(time.Second).UnixMilli()
				result.StartedAt, result.FinishedAt = jsonBytes(timestamp), jsonBytes(timestamp)
				result.Report = &contract.WorkerReport{Outcome: outcome, Summary: ptr("Invented report")}
				if outcome == "succeeded" {
					proof, err := q.db().TaskDeliveryProof(q.ctx(), "dep-a")
					if err != nil {
						return err
					}
					result.Report.LiveCheck = &proof.VerificationKey
				}
				return executionPut(q, &result)
			}); err != nil {
				t.Fatal(err)
			}
		}

		pm := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,directed_by,started_at)
			VALUES($1,'agent_run','running','confirmed','desiign',$2,now())`, pm, testOwnerEmail)
		req := &Request{app: e.app, r: httptest.NewRequest(http.MethodPost, "/api/ops/task_update", nil).WithContext(e.ctx),
			person: &Person{Email: testOwnerEmail, Owner: true}, agent: "execution:" + pm}
		_, err := e.app.runOp(req, "task_update", jsonBytes(doc{"taskId": "dep-b", "waiveDependencyId": "dep-a",
			"replaceDependencyId": "dep-c", "reason": "Invented decision"}), nil)
		var conflict *HTTPError
		if !errors.As(err, &conflict) || conflict.Code != 409 || !strings.HasPrefix(conflict.Msg, "This link creates a cycle.") {
			t.Fatalf("delegated replacement cycle: %v", err)
		}
		lifecycleSQL(t, e, "UPDATE execution SET task_id='dep-b' WHERE id=$1", pm)
		args := jsonBytes(doc{"taskId": "dep-b", "waiveDependencyId": "dep-a", "reason": "Invented decision"})
		if _, err := e.app.runOp(req, "task_update", args, nil); !errors.As(err, &conflict) || conflict.Code != 403 {
			t.Fatalf("task worker waiver: %v", err)
		}
		lifecycleSQL(t, e, "UPDATE execution SET task_id=NULL WHERE id=$1", pm)
		if _, err := e.app.runOp(req, "task_update", args, nil); err != nil {
			t.Fatal(err)
		}
		var actor, director, reason string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT actor,on_behalf_of,payload->>'reason' FROM audit_log WHERE target='task:dep-b'
			AND field='dependency' AND previous=to_jsonb('dep-a'::text) AND value=to_jsonb(''::text)`).Scan(&actor, &director, &reason); err != nil || actor != "execution:"+pm || director != testOwnerEmail || reason != "Invented decision" {
			t.Fatalf("waiver audit: %q on behalf of %q, reason %q: %v", actor, director, reason, err)
		}

		// A rewire rolls back on a cycle, then coalesces an existing new link and wakes a cross-project dependent.
		lifecycleSQL(t, e, "UPDATE task SET project_id='specq' WHERE id='dep-c'")
		lifecycleSQL(t, e, "UPDATE task_dependency SET project_id='specq' WHERE task_id='dep-c'")
		rewire := func() error {
			return e.app.store.Write(e.ctx, &Request{person: &Person{Email: testOwnerEmail, Owner: true}, botHome: "desiign"}, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				visible, err := q.db().TaskDependencyDownstream(q.ctx(), "dep-b")
				if err != nil {
					return err
				}
				if len(visible) != 0 {
					return fmt.Errorf("cross-project dependent exposed to scoped caller: %v", visible)
				}
				return rewireSupersededDependencies(q, "dep-b", "dep-a", "Invented duplicate")
			})
		}
		if code, body := link("dep-a", "dep-c"); code != 200 {
			t.Fatalf("cycle setup: %d %v", code, body)
		}
		if err := rewire(); !errors.As(err, &conflict) || conflict.Code != 409 || strings.Contains(conflict.Msg, "dep-c") {
			t.Fatalf("rewire cycle must omit the hidden dependent: %v", err)
		}
		lifecycleSQL(t, e, "DELETE FROM task_dependency WHERE task_id='dep-a' AND depends_on_task_id='dep-c'")
		if code, body := link("dep-c", "dep-a"); code != 200 {
			t.Fatalf("existing replacement setup: %d %v", code, body)
		}

		if err := rewire(); err != nil {
			t.Fatalf("rewire: %v", err)
		}
		var edges []string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT array_agg(depends_on_task_id ORDER BY depends_on_task_id)
			FROM task_dependency WHERE task_id='dep-c'`).Scan(&edges); err != nil || !slices.Equal(edges, []string{"dep-a"}) {
			t.Fatalf("dependent edges: %v, %v", edges, err)
		}
		code, reply := e.callJSON(t, "POST", "/api/ops/task_dependency_set",
			doc{"taskId": "dep-c", "dependsOn": "dep-a", "action": "replace", "replaceDependencyId": "dep-b"}, e.ownerHeaders())
		if code != 200 {
			t.Fatalf("ordinary replacement of an open predecessor: %d %v", code, reply)
		}
		lifecycleSQL(t, e, "UPDATE task SET state='cancelled' WHERE id='dep-b'")
		args = jsonBytes(doc{"taskId": "dep-c", "waiveDependencyId": "dep-b", "replaceDependencyId": "dep-a", "reason": "Invented replacement"})
		if _, err := e.app.runOp(req, "task_update", args, nil); err != nil {
			t.Fatalf("audited replacement of a terminal predecessor: %v", err)
		}
	})

	// A verdict or a child's end waits while its task waits for an answer or another task. An answer and a person's message go first.
	t.Run("notice to a waiting task", func(t *testing.T) {
		undo := errors.New("undo")
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			const project = "desiign"
			task, blocker, session, question := newID(), newID(), newID(), newID()
			owner := &Person{Email: testOwnerEmail, Owner: true}
			do := func(sql string, args ...any) {
				t.Helper()
				if _, err := q.tx.Exec(q.ctx(), sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			send := func(source, request string) {
				t.Helper()
				if source == "" {
					q.person = owner
					defer func() { q.person = nil }()
				}
				if _, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &session, RequestId: &request, Text: ptr("Invented")}, source, fleetFor(q, fleetWake)); err != nil {
					t.Fatal(request, err)
				}
			}
			// next: the present run ends, the queue moves, and the message that got the turn is want, or none did.
			next := func(want string) {
				t.Helper()
				do("UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE session_id=$1", session)
				if err := agentPromoteOnly(q, session); err != nil {
					t.Fatal(err)
				}
				var got string
				if err := q.tx.QueryRow(q.ctx(), "SELECT coalesce(max(m.request_id),'') FROM execution e JOIN message m ON m.execution_id=e.id WHERE e.session_id=$1 AND e.state='preparing'", session).Scan(&got); err != nil || got != want {
					t.Errorf("the turn went to %q, %v; want %q", got, err, want)
				}
			}
			// waits: why the notice is kept, and what the task names as its next action.
			waits := func(request, reason string, kind contract.TaskNextActionKind, by, since string) {
				t.Helper()
				var kept string
				if err := q.tx.QueryRow(q.ctx(), "SELECT payload->>'error' FROM queued_message WHERE session_id=$1 AND request_id=$2 AND state='queued'", session, request).Scan(&kept); err != nil || kept != reason {
					t.Errorf("%s is kept with %q, %v; want %q", request, kept, err, reason)
				}
				q.person = owner
				defer func() { q.person = nil }()
				if d, err := taskDetail(q, task); err != nil || d.NextAction == nil || d.NextAction.Kind != kind || d.NextAction.Owner != by || !strings.HasSuffix(d.NextAction.ReleaseCondition, since) {
					t.Errorf("next action beside %s: %+v, %v", request, d.NextAction, err)
				}
			}
			q.person = owner
			held, err := ensureProblemHeldTask(q, "Reader watch: no eligible action for invented rule", "Investigate the invented rule")
			if err != nil {
				return err
			}
			var heldID string
			if err := q.tx.QueryRow(q.ctx(), "SELECT id FROM task WHERE code=$1", held).Scan(&heldID); err != nil {
				return err
			}
			for _, legacy := range []bool{false, true} {
				if legacy {
					do("UPDATE task SET hold_reason=NULL WHERE id=$1", heldID)
				}
				d, err := taskDetail(q, heldID)
				if err != nil || (!legacy && !strings.Contains(deref(d.HoldReason), "Review the linked Problems")) ||
					d.NextAction == nil || d.NextAction.Kind != contract.TaskNextActionKindPause || d.NextAction.Owner != testOwnerEmail ||
					!strings.Contains(d.NextAction.ReleaseCondition, "no eligible recovery action") ||
					!strings.Contains(d.NextAction.ReleaseCondition, "release the task to start the investigation") {
					t.Errorf("Fleet hold (legacy %t): reason %q, action %+v (%v)", legacy, deref(d.HoldReason), d.NextAction, err)
				}
			}
			q.person = nil
			for _, id := range []string{task, blocker} {
				do("INSERT INTO task(id,project_id,title,state,directed_by) VALUES($1,$2,'Invented','in_progress',$3)", id, project, testOwnerEmail)
			}
			do(`INSERT INTO session(id,task_id,project_id,directed_by,payload) VALUES($1,$2,$3,$4,'{"access":"write"}')`, session, task, project, testOwnerEmail)
			do("INSERT INTO question(id,kind,project_id,task_id,text,asked_by,state) VALUES($1,'acceptance',$2,$3,'Invented','fleet','open')", newID(), project, task)
			send("wake", "beside an offer")
			send("wake", "verdict") // behind that run, before the question
			q.person = owner
			if d, err := taskDetail(q, task); err != nil || d.NextAction == nil || d.NextAction.Owner != "session:"+session {
				t.Errorf("active run next action: %+v, %v", d.NextAction, err)
			}
			q.person = nil
			do("INSERT INTO question(id,kind,project_id,task_id,text,asked_by,state,asked_at) VALUES($1,'agent_question',$2,$3,'Invented','invented','open','2026-12-29 00:05:26+00')", question, project, task)
			send("", "a person's message")
			next("a person's message")
			var code string
			if err := q.tx.QueryRow(q.ctx(), "SELECT coalesce(code,id) FROM question WHERE id=$1", question).Scan(&code); err != nil {
				t.Fatal(err)
			}
			next("")
			waits("verdict", "The task waits for the coordinator's answer to "+code+" since 00:05 UTC, 29 December", contract.TaskNextActionKindQuestion, "coordinator", " It has waited since 00:05 UTC, 29 December.")
			if s, err := sessionByID(q, session); err != nil {
				t.Fatal(err)
			} else if run, err := submitTaskContinuation(q, &s, "a registered turn", "Invented", fleetFor(q, fleetRecovery)); run != nil || err != nil {
				t.Errorf("a registered turn started beside the question: %+v, %v", run, err)
			}
			// The last run still releases its host: nothing starts, and a registered turn leaves no message behind.
			do("INSERT INTO session(id,project_id,directed_by) VALUES($1,$2,$3)", "releasing-"+session, project, testOwnerEmail)
			do(`INSERT INTO command(id,session_id,kind,status,payload) VALUES($1,$1,'teardown','started','{"payload":{"dehydrate":true}}')`, "releasing-"+session)
			if s, err := sessionByID(q, "releasing-"+session); err != nil {
				t.Fatal(err)
			} else if run, err := submitTaskContinuation(q, &s, "a registered turn", "Invented", fleetFor(q, fleetRecovery)); run != nil || err != nil {
				t.Errorf("a registered turn started beside the release: %+v, %v", run, err)
			}
			if rows, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: ptr("releasing-" + session)}); err != nil || len(rows) != 0 {
				t.Errorf("a registered turn waits as a message: %+v, %v", rows, err)
			}
			do("UPDATE question SET state='answered',answer='Invented',answered_at=now() WHERE id=$1", question)
			send("wake", "reply:"+question)
			send("wake", "child's end")
			do("INSERT INTO task_dependency(task_id,depends_on_task_id,kind,project_id) VALUES($1,$2,'blocks',$3)", task, blocker, project)
			next("")
			if err := q.tx.QueryRow(q.ctx(), "SELECT coalesce(code,id) FROM task WHERE id=$1", blocker).Scan(&code); err != nil {
				t.Fatal(err)
			}
			waits("verdict", "The task waits for the required task "+code, contract.TaskNextActionKindDependency, testOwnerEmail, "")
			do("DELETE FROM task_dependency WHERE task_id=$1", task)
			next("verdict")
			next("child's end")
			if err := q.tx.QueryRow(q.ctx(), "SELECT string_agg(m.request_id,', ' ORDER BY e.seq) FROM execution e JOIN message m ON m.execution_id=e.id WHERE e.session_id=$1", session).Scan(&code); err != nil ||
				code != "beside an offer, a person's message, reply:"+question+", verdict, child's end" {
				t.Errorf("the turns were %q, %v", code, err)
			}
			// The question comes after the admission: a start no host has taken goes back and starts after the answer.
			var run string
			if err := q.tx.QueryRow(q.ctx(), "SELECT id FROM execution WHERE session_id=$1 AND state='preparing'", session).Scan(&run); err != nil {
				t.Fatal(err)
			}
			do("UPDATE execution SET host_id='invented-notice-host' WHERE id=$1", run)
			do("INSERT INTO command(id,execution_id,session_id,host_id,kind,status,payload,handed_out) VALUES($1,$2,$3,'invented-notice-host','start','pending','{}',false)", newID(), run, session)
			do("INSERT INTO question(id,kind,project_id,task_id,text,asked_by,state) VALUES($1,'agent_question',$2,$3,'Invented','invented','open')", "late-"+question, project, task)
			if _, err := e.app.replaceUnhandedStart(q, run, nil); err != nil {
				t.Fatal(err)
			}
			if placed, err := executionGetAs[dispatchExecution](q, run); err != nil || placed.HostID != nil {
				t.Errorf("the start keeps its host: %v, %v", placed.HostID, err)
			} else if back, err := takeBackNotice(q, &placed); err != nil || !back {
				t.Errorf("the start was taken back: %t, %v", back, err)
			}
			next("")
			do("UPDATE question SET state='answered',answer='Invented',answered_at=now() WHERE id=$1", "late-"+question)
			q.person = owner
			if d, err := taskDetail(q, task); err != nil || d.NextAction == nil || d.NextAction.Owner != "session:"+session ||
				d.NextAction.ReleaseCondition != "The admitted message is promoted." {
				t.Errorf("queued message next action: %+v, %v", d.NextAction, err)
			}
			q.person = nil
			next("child's end")
			// The audit wakes a dependent when every required task is ready, or one of them cannot become ready any more.
			other := newID()
			do("INSERT INTO task(id,project_id,title,state,directed_by) VALUES($1,$2,'Invented','in_progress',$3)", other, project, testOwnerEmail)
			do("UPDATE task SET state='waiting',wait_reason='dependency' WHERE id=$1", task)
			do("INSERT INTO task_dependency(task_id,depends_on_task_id,kind,project_id) VALUES($1,$2,'blocks',$4),($1,$3,'blocks',$4)", task, blocker, other, project)
			do("INSERT INTO task_delivery_result(task_id,project_id,verification_key,proof) VALUES($1,$2,'invented','{}')", blocker, project)
			for _, c := range []struct {
				first, second  string
				accepted, wake bool
			}{{"completed", "in_progress", true, false}, {"completed", "completed", false, false}, {"completed", "completed", true, true}, {"failed", "in_progress", false, true}} {
				do("UPDATE task SET state=$2::task_state,accepted_at=CASE WHEN $3 THEN now() END WHERE id=$1", blocker, c.first, c.accepted)
				do("UPDATE task SET state=$2::task_state WHERE id=$1", other, c.second)
				do("DELETE FROM task_wake WHERE task_id=$1", task)
				ids, err := q.db().TaskWakeAuditTasks(q.ctx(), db.TaskWakeAuditTasksParams{Lim: 10000, RecoveryWindowSeconds: 3600})
				if err != nil || slices.Contains(ids, task) != c.wake {
					t.Errorf("required tasks %+v: %v", c, err)
				}
			}
			// A review is asked for again only when its task may continue; a refusal leaves its Problem open.
			reviewer, reviewed := newID(), newID()
			do(`INSERT INTO session(id,project_id,directed_by,created_by_session_id,payload) VALUES($1,$2,$3,$4,'{"role":"reviewer","branch":false}')`, reviewer, project, testOwnerEmail, session)
			do("INSERT INTO execution(id,kind,state,observation,session_id,project_id,directed_by,ended_at) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now())", reviewed, reviewer, project, testOwnerEmail)
			do("INSERT INTO review_result_work(execution_id,status,delivered_at) VALUES($1,'completed',now())", reviewed)
			missing := db.Problem{ID: "invented", Source: reviewResultQueue, Cause: reviewResultCause(reviewed), State: "open", ProjectID: ptr(project),
				Data: jsonBytes(doc{"executionId": reviewed, "sessionId": reviewer, "requesterSessionId": session, "unstoredReportId": "invented"})}
			for _, c := range []struct{ change, refusal string }{
				{"UPDATE task SET title=title WHERE id=$1", "open dependency"},
				{"DELETE FROM task_dependency WHERE task_id=$1", ""},
				{"UPDATE question SET state='open',answered_at=NULL WHERE task_id=$1 AND kind='agent_question'", "open question"},
				{"UPDATE question SET state='answered',answered_at=now() WHERE task_id=$1 AND kind='agent_question'", ""},
				{"UPDATE task SET wait_reason='" + finishingOutsideFleet + "' WHERE id=$1", "finished outside Fleet"},
			} {
				do(c.change, task)
				q.person = owner
				_, err := reviewRetryRequester(q, missing)
				q.person = nil
				if (err == nil) != (c.refusal == "") || err != nil && !strings.Contains(err.Error(), c.refusal) {
					t.Errorf("after %q the review retry says %v, want %q", c.change, err, c.refusal)
				}
			}
			if said, _, err := deliverProblemWake(q, now, db.TaskWake{TaskID: &task}); err != nil || said != "task stopped" {
				t.Errorf("a closed Problem of a task finished outside: %q, %v", said, err)
			}
			// A failed check of a paused task's change reaches its author after the task is resumed.
			do("UPDATE task SET state='paused',wait_reason=NULL WHERE id=$1", task)
			if err := ciRecoveryHandoff(q, db.PublishingCiRecovery{ID: "invented", ProjectID: project}, ciRecoveryPayload{Session: session, Task: task}); err != nil {
				t.Fatal(err)
			}
			next("")
			do("UPDATE task SET state='in_progress' WHERE id=$1", task)
			next("ci-recovery:invented")
			return undo
		}); !errors.Is(err, undo) {
			t.Error(err)
		}
	})

	t.Run("run mark", func(t *testing.T) {
		const project = "desiign"
		task, session := newID(), newID()
		lifecycleSQL(t, e, "INSERT INTO task(id,project_id,title,state,directed_by) VALUES($1,$2,'Invented','in_progress',$3)", task, project, testOwnerEmail)
		lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", session, task, project, testOwnerEmail)
		// A bot that has the Problems of the project does not get this one.
		lifecycleSQL(t, e, "INSERT INTO bot(id,project_id,director,revision) VALUES ('duty-bot',$1,$2,1)", project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
			VALUES ('duty-bot',1,'Invented','','pm','','','','',false,jsonb_build_object('problems',jsonb_build_object('projects',jsonb_build_array($1::text))))`, project)
		defer lifecycleSQL(t, e, "UPDATE bot_revision SET duty='{}' WHERE bot_id='duty-bot'")
		// ended adds a finished run; head: what it published.
		ended := func(head string) string {
			t.Helper()
			id := newID()
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,problem,started_at)
				VALUES($1,'agent_run','failed','confirmed',$2,$3,$4,$5,'Invented error',clock_timestamp())`, id, task, session, project, testOwnerEmail)
			if head != "" {
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,actor,target,field,project_id,at,value) VALUES (gen_random_uuid()::text,'invented','publishing:invented/project','publish_draft',$1,clock_timestamp(),
					jsonb_build_object('headSha',$2::text,'sourceExecutionId',$3::text))`, project, strings.Repeat(head, 40), id)
			}
			lifecycleSQL(t, e, "UPDATE execution SET ended_at=clock_timestamp() WHERE id=$1", id)
			return id
		}
		// The audit, then the open signal: its text and what each run changed. Nobody but the coordinator owns it.
		signal := func(name string, open bool) (text string, runs []taskRunFact) {
			t.Helper()
			for range 2 {
				if err := auditTaskRunBudgets(e.ctx, e.app); err != nil {
					t.Fatal(name, err)
				}
			}
			var data []byte
			var listed bool
			err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.text,p.data->'runs',p.owner_bot_id IS NULL AND problem_waiting_since(p) IS NOT NULL FROM problem p
				WHERE cause=$1 AND state='open'`, taskRunBudgetCause(task)).Scan(&text, &data, &listed)
			if errors.Is(err, pgx.ErrNoRows) != !open || open && (err != nil || !listed) {
				t.Fatalf("%s: open %t, on the coordinator's list %t, %v; want open %t", name, err == nil, listed, err, open)
			}
			if open {
				if err := json.Unmarshal(data, &runs); err != nil {
					t.Fatal(name, err)
				}
			}
			return text, runs
		}
		// Somebody looked. A note of work or a snooze does not hide the next signal.
		looked := func() {
			t.Helper()
			lifecycleSQL(t, e, "UPDATE problem SET work='Invented',phase='snoozed',snoozed_until=now()+interval '1 day' WHERE cause=$1", taskRunBudgetCause(task))
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return problemClose(q, taskRunBudgetCause(task)) }); err != nil {
				t.Fatal(err)
			}
		}
		for range defaultTaskRunBudget - 2 {
			ended("")
		}
		ended("a")
		signal("under the mark", false)
		ended("a") // the same head again is no change
		text, runs := signal("at the mark", true)
		if n := len(runs); n != defaultTaskRunBudget || runs[n-3].Changed != changedNothing || runs[n-2].Changed != "head "+strings.Repeat("a", 40) || runs[n-1].Changed != changedNothing ||
			!strings.Contains(text, "more than once: Invented error.") || strings.Contains(text, "changed nothing:") || !strings.Contains(text, "task_hold") {
			t.Errorf("the signal at the mark: %q, %+v", text, runs)
		}
		// Past the mark every start goes on.
		var last string
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + session}, func(q *Request) error {
			sent, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &session, RequestId: ptr("invented"), Text: ptr("Invented")}, "wake", fleetFor(q, fleetWake))
			if err == nil && sent.execution == nil {
				t.Error("a wake past the mark waits")
			} else if err == nil {
				last = sent.execution.ID
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, "UPDATE execution SET state='running',observation='confirmed',started_at=clock_timestamp() WHERE id=$1", last)
		if _, runs = signal("a run at work", true); len(runs) != defaultTaskRunBudget+1 || runs[defaultTaskRunBudget].Changed != "" {
			t.Errorf("a run at work: %+v", runs)
		}
		lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',ended_at=clock_timestamp() WHERE id=$1", last)
		looked()
		signal("closed after two runs without a change", false)
		ended("")
		signal("one run without a change", false)
		ended("b")
		ended("")
		signal("a change between them", false)
		second := ended("")
		if text, runs = signal("two runs in a row without a change", true); !strings.Contains(text, "The last 2 finished runs changed nothing: "+runs[len(runs)-2].ExecutionID+", "+second+".") {
			t.Errorf("the signal that came back: %q", text)
		}
		looked()
		ended("")
		lifecycleSQL(t, e, "UPDATE task SET state='completed' WHERE id=$1", task)
		ended("")
		signal("finished", false)
		// A review that waited for a fresh observation under the former hard stop starts nothing on a finished task.
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			for _, w := range []db.TaskWake{{ID: "progress-review:invented", Kind: "task", SourceID: task, TaskID: &task},
				{ID: "progress-timeout:invented", Kind: "task", SourceID: "progress-review:invented"}} {
				if got, due, err := decideTaskAction(q, now, w); err != nil || got != "task closed" || !due.IsZero() {
					t.Errorf("%s: %q, %v, %v", w.ID, got, due, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Far under the mark, the second failed review in a row gives the same signal and stops nothing.
		task, session = newID(), newID()
		lifecycleSQL(t, e, "INSERT INTO task(id,project_id,title,state,directed_by) VALUES($1,$2,'Invented','in_progress',$3)", task, project, testOwnerEmail)
		lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", session, task, project, testOwnerEmail)
		reviewed := func(head, verdict string, marks []string) {
			t.Helper()
			id := newID()
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,review_task_id,project_id,directed_by,started_at,ended_at)
				VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,clock_timestamp(),clock_timestamp())`, id, task, project, testOwnerEmail)
			lifecycleSQL(t, e, "INSERT INTO review_result_work(execution_id,status,review_head,verdict,earlier_findings,delivered_at) VALUES($1,'completed',$2,$3,$4,now())",
				id, strings.Repeat(head, 40), verdict, marks)
		}
		reviewed("a", "fail", nil)
		signal("one failed review", false)
		// The next reviewer gets every earlier report with the head its reviewer was started at, whatever the report
		// states, and only a head of the same pull request counts as the same change. Rolled back.
		undo := errors.New("undo")
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			insert := func(sql string, args ...any) {
				t.Helper()
				if _, err := q.tx.Exec(q.ctx(), sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			head := func(c string) string { return strings.Repeat(c, 40) }
			writer, now := newID(), time.Now()
			insert("INSERT INTO execution(id,kind,state,observation,task_id,project_id,directed_by) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4)", writer, task, project, testOwnerEmail)
			for number, c := range []string{"1", "2", "3"} {
				insert(`INSERT INTO audit_log(id,actor,target,field,project_id,value) VALUES(gen_random_uuid()::text,'invented','publishing:invented/project','publish_draft',$1,
					jsonb_build_object('headSha',$2::text,'number',$3::int,'sourceExecutionId',$4::text))`, project, head(c), max(number, 1), writer)
			}
			for i, c := range []string{"1", "3", "4"} {
				reviewer, run := newID(), newID()
				insert("INSERT INTO session(id,project_id,payload,directed_by) VALUES($1,$2,jsonb_build_object('reviewHead',$3::text),$4)", reviewer, project, head(c), testOwnerEmail)
				insert(`INSERT INTO execution(id,kind,state,observation,review_task_id,session_id,project_id,directed_by,started_at,ended_at)
					VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6,$6)`, run, task, reviewer, project, testOwnerEmail, now.Add(time.Duration(i)*time.Second))
				insert("INSERT INTO review_result_work(execution_id,status,review_head,verdict,artifact_id,delivered_at) VALUES($1,'completed','unverified','fail',$2,now())", run, "report-"+c)
			}
			got, err := earlierReviews(q, "next", task, head("2"))
			if want := []contract.EarlierReview{{ArtifactId: "report-1", Head: head("1"), SameChange: true}, {ArtifactId: "report-3", Head: head("3")}, {ArtifactId: "report-4", Head: head("4")}}; err != nil || fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
				t.Errorf("earlier reviews: %+v, %v", got, err)
			}
			// The checkout of a review conversation stays at its head, so message_send cannot ask it for a later one of its
			// change. Head 9 was pushed without a receipt: its review may be told of the head reviewed before it.
			q.person = q.peopleSnapshot().person(testOwnerEmail)
			for _, c := range []struct {
				at, text string
				refused  bool
			}{
				{"1", "new head " + head("2"), true}, {"1", "git diff 1111111..2222222", true}, {"1", "Restate the verdict of " + head("1"), false},
				{"9", "new head " + head("9") + ", last reviewed " + head("3"), false},
			} {
				reviewer := newID()
				insert("INSERT INTO session(id,project_id,payload,directed_by) VALUES($1,$2,jsonb_build_object('reviewHead',$3::text,'reviewTaskId',$4::text),$5)", reviewer, project, head(c.at), task, testOwnerEmail)
				q.body = jsonBytes(doc{"sessionId": reviewer, "requestId": newID(), "text": c.text})
				_, err := operations["message_send"].h(q)
				if hinted := err != nil && strings.Contains(err.Error(), "reviewHeadSha \""+head("2")+"\""); hinted != c.refused || err != nil && !hinted {
					t.Errorf("message %q to the review of head %s: %v, want refused %v", c.text, c.at, err, c.refused)
				}
			}
			return undo
		}); !errors.Is(err, undo) {
			t.Fatal(err)
		}
		reviewed("b", "pass", nil)
		reviewed("c", "fail", nil)
		signal("a Pass between two failed reviews", false)
		reviewed("d", "fail", []string{"F1 not fixed"})
		if text, _ = signal("two failed reviews in a row", true); !strings.Contains(text, "2 reviews in a row failed") || !strings.Contains(text, "A fix did not work: F1 not fixed") {
			t.Errorf("the signal of failed reviews: %q", text)
		}
		looked()
		reviewed("e", "fail", nil)
		signal("a third failed review of a new head", false)
		reviewed("e", "fail", nil)
		reviewed("e", "fail", nil)
		signal("the same head failed again and again", true)
		// A new series reaches the one who looks, also when the signal of the last one is snoozed.
		lifecycleSQL(t, e, "UPDATE problem SET phase='snoozed',snoozed_until=now()+interval '1 day' WHERE cause=$1", taskRunBudgetCause(task))
		reviewed("e", "pass", nil)
		reviewed("f", "fail", nil)
		reviewed("a", "fail", nil)
		signal("a second series while the first is snoozed", true)
		var problem string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id FROM problem WHERE cause=$1 AND state='open'", taskRunBudgetCause(task)).Scan(&problem); err != nil {
			t.Fatal(err)
		}
		for _, action := range []string{"replan", "restart_replan", "adopt_branch"} {
			if code, reply := e.callJSON(t, "POST", "/api/ops/problem_recover", doc{"id": problem, "action": action, "reason": "Invented"}, e.ownerHeaders()); code != 409 {
				t.Errorf("retired action %s: %d %v", action, code, reply)
			}
		}
	})

	t.Run("problem deadlines", func(t *testing.T) {
		start := coordinatorStart
		coordinatorStart = now.Add(-2 * time.Hour)
		t.Cleanup(func() { coordinatorStart = start })
		const project, repo, branch, head = "desiign", "invented/project", "fleet/taken", "3333333333333333333333333333333333333333"
		type work struct{ task, session, run, problem string }
		// A run that published PR 7, and a Problem about it that nobody has acted on for 40 minutes.
		add := func(source, kind, code string) work {
			w := work{newID(), newID(), newID(), newID()}
			lifecycleTask(t, e, w.task, w.session, w.run, "succeeded")
			lifecycleSQL(t, e, "UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting recovery' WHERE id=$1", w.task, project)
			lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", w.session, project)
			lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", w.run, project)
			lifecycleSQL(t, e, `INSERT INTO audit_log(id,actor,target,field,project_id,value) VALUES (gen_random_uuid()::text,'invented','publishing:' || $1::text,'publish_draft',$2,
				jsonb_build_object('provider','github','host','github.com','repo',$1::text,'number',7,'branch',$3::text,'headSha',$4::text,'sourceExecutionId',$5::text))`, repo, project, branch, head, w.run)
			cause := firstString(kind, taskRecoveryCause(w.task, code))
			data := jsonBytes(doc{"taskId": w.task, "executionId": w.run, "code": deliveryDecision})
			p := (Problem{Cause: cause}).withLifecycle(source, data)
			lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,phase,phase_at,lifecycle,target_kind,target_id,defect_class)
				VALUES ($1,$2,$3,$4,'Invented',$5,'new',now()-interval '40 minutes',$6,$7,$8,$9)`,
				w.problem, cause, source, project, data, string(p.Lifecycle), p.Target.Kind, p.Target.ID, p.Target.Defect)
			return w
		}
		pass := func() {
			t.Helper()
			if err := assignDueProblemOwners(e.ctx, e.app, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		limitPassed := func(w work) {
			lifecycleSQL(t, e, `UPDATE problem SET phase_at=now()-interval '40 minutes',
				data=data || jsonb_build_object('ownerDeadlineAt',now()-interval '31 minutes') WHERE id=$1`, w.problem)
		}
		expect := func(name string, w work, cards int, phase, rung string) {
			t.Helper()
			var open int
			var state, gotPhase, gotRung string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,phase,coalesce(data->>'ownerDeadlineRung',''),(SELECT count(*) FROM question q
				WHERE q.state='open' AND q.data->>'problemId'=p.id AND q.data->>'ownerDeadline'='true') FROM problem p WHERE id=$1`, w.problem).
				Scan(&state, &gotPhase, &gotRung, &open); err != nil || state != "open" || open != cards || gotPhase != phase || gotRung != rung {
				t.Errorf("%s: Problem %s %s, rung %q, %d cards, %v; want open %s, %q, %d", name, state, gotPhase, gotRung, open, err, phase, rung, cards)
			}
		}

		// waits: the Problems on the coordinator's list that this test added, read as the person.
		waits := func(name string, body doc) map[string]contract.ProblemWaiting {
			t.Helper()
			body["waiting"], body["limit"] = true, 200
			code, reply := e.callJSON(t, "POST", "/api/ops/problems_list", body, e.ownerHeaders())
			var list contract.ProblemsListReply
			if err := json.Unmarshal(jsonBytes(reply), &list); code != 200 || err != nil || list.HasMore {
				t.Fatal(name, code, reply, err)
			}
			out := map[string]contract.ProblemWaiting{}
			for _, row := range list.Problems {
				out[row.Id] = *row.Waiting
			}
			return out
		}
		critical := func(w work, rule string) {
			lifecycleSQL(t, e, "UPDATE problem SET severity='critical',rule=$2 WHERE id=$1", w.problem, rule)
		}
		delivery := add("task-recovery", "", deliveryRecoveryCause)
		others := map[string]work{
			"missing result":        add("task-recovery", "", "missing_result"),
			"run budget":            add("task-recovery", "", recoveryContinuationBlocked),
			"not a task Problem":    add("direct", "problem:invented", ""),
			"critical, not for him": add("rules", "problem:invented:critical", ""),
		}
		critical(others["critical, not for him"], flowIdleRule)
		// A disk that is full is for the owner, also when a paused bot holds the Problem.
		const cause = "problem:host:invented:disk-capacity"
		late, held := add("rules", cause, ""), add("rules", "problem:host:held:disk-capacity", "")
		critical(late, diskCapacityRule)
		critical(held, diskCapacityRule)
		paused := add("direct", "problem:invented:paused", "")
		lifecycleSQL(t, e, `INSERT INTO bot(id,project_id,director,revision,paused,paused_at) VALUES ('paused-bot',$1,$2,1,true,now()-interval '1 hour')`, project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
			VALUES ('paused-bot',1,'Invented','','pm','','','','',false,'{}')`)
		lifecycleSQL(t, e, "INSERT INTO trigger(id,bot_id,project_id,revision,name,text,when_kind,every_ms,if_changed,enabled) VALUES ('paused-bot-wake','paused-bot',$1,1,'Invented','Invented','every',600000,'{problem}',true)", project)
		lifecycleSQL(t, e, "UPDATE problem SET owner_bot_id='paused-bot' WHERE id=ANY($1)", []string{held.problem, paused.problem})
		pass()
		// The owner reads a card in Telegram: the end of a card ends that message.
		card := func(name string, announced bool) string {
			t.Helper()
			var id string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT question_id FROM problem WHERE id=$1", late.problem).Scan(&id); err != nil {
				t.Fatal(name, err)
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				rows, err := q.db().TelegramPrivateDecisions(q.ctx(), db.TelegramPrivateDecisionsParams{})
				if err != nil {
					return err
				}
				sends := slices.ContainsFunc(rows, func(row db.TelegramPrivateDecisionsRow) bool {
					var data telegramDecisionData
					return row.ID == id && row.Pushed == "" && lenientDecode(row.Data, &data) == nil && !data.SuppressTelegram
				})
				gate, err := telegramProblemAlertGate(q, id)
				if err == nil && (sends != announced || (gate == "allow") != announced) {
					t.Errorf("%s: Telegram candidate %v, send gate %q, want announced %v", name, sends, gate, announced)
				}
				return err
			}); err != nil {
				t.Fatal(name, err)
			}
			lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,kind,text,state,telegram_message_id,sent_at)
				VALUES ('qp:' || $1::text,77,'text','Invented','sent',(SELECT 900+count(*) FROM telegram_outbox),now())`, id)
			return id
		}
		ended := func(name, id string) {
			t.Helper()
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				rows, err := q.db().TelegramQuestionsEnded(q.ctx())
				if err == nil && !slices.ContainsFunc(rows, func(row db.TelegramQuestionsEndedRow) bool { return row.ID == id && row.State == "withdrawn" }) {
					t.Errorf("%s: the sent message is not closed", name)
				}
				return err
			}); err != nil {
				t.Fatal(name, err)
			}
		}
		first := card("first card", true)
		expect("delivery recovery", delivery, 0, "new", "coordinator")
		expect("full disk", late, 1, "escalated", "owner")
		expect("full disk, paused bot", held, 1, "escalated", "owner")
		expect("paused bot", paused, 0, "new", "")
		for name, w := range others {
			expect(name, w, 0, "new", "coordinator")
		}
		var words string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT text FROM question WHERE id=$1", first).Scan(&words); err != nil || !strings.Contains(words, "Decide what may be deleted there") {
			t.Errorf("full disk: the card does not say what to decide: %q, %v", words, err)
		}

		if list := waits("list", doc{}); list[delivery.problem].Reason == "" || list[late.problem].Reason != "" || list[held.problem].Reason != "" ||
			!strings.Contains(list[paused.problem].Reason, "paused") || !slices.Contains(list[paused.problem].Actions, "bot_pause paused=false") {
			t.Errorf("waiting list %v", list)
		} else {
			for name, w := range others {
				if row := list[w.problem]; row.Reason != "No bot owns it." || !slices.Contains(row.Actions, "problem_escalate") {
					t.Errorf("%s: waiting %v", name, row)
				}
			}
		}
		if err := e.app.store.Write(e.ctx, nil, []string{"problems:watch"}, withdrawUnwatchedCard); err != nil {
			t.Fatal(err)
		}
		var notices int
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM question WHERE cause=$1 AND state='open'", unwatchedCause).Scan(&notices); err != nil || notices != 0 {
			t.Errorf("unattended Problems wrote %d owner notices: %v", notices, err)
		}

		// A live run works on its Problem, unless that the run lives is the fault.
		live := map[string]work{}
		for _, fault := range []string{"", "stuck", "missing-capability", nativeInactivity, handoffStall, silentStall} {
			w := add("direct", "problem:invented:live:"+fault, "")
			live[fault] = w
			lifecycleSQL(t, e, "UPDATE execution SET state=CASE WHEN $2 IN ('missing-capability','handoff') THEN 'preparing' ELSE 'running' END::execution_state,ended_at=NULL WHERE id=$1", w.run, fault)
			lifecycleSQL(t, e, "UPDATE problem SET rule=CASE WHEN $2 IN ('handoff','silent') THEN '' ELSE $2 END,data=data || jsonb_build_object('stallKind',$2::text) WHERE id=$1", w.problem, fault)
		}
		for _, given := range []string{"nobody", "the run that it is about", "another run"} { // the run that has the Problem
			onList := waits("live runs", doc{})
			for fault, w := range live {
				if _, waiting := onList[w.problem]; waiting != (fault != "" && given != "another run") {
					t.Errorf("live run, fault %q, given to %s: on the list %v", fault, given, waiting)
				}
				if given == "nobody" {
					lifecycleSQL(t, e, "UPDATE problem SET given_to=data->>'executionId' WHERE id=$1", w.problem)
				} else {
					lifecycleSQL(t, e, "UPDATE problem SET given_to=$2 WHERE id=$1", w.problem, live[""].run)
				}
			}
		}
		for _, w := range live {
			lifecycleSQL(t, e, "UPDATE problem SET state='closed' WHERE id=$1", w.problem)
		}

		later := add("direct", "problem:invented:later", "")
		run := &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail), agent: "execution:" + delivery.run}
		// Asking the owner needs the name of what only he can give.
		escalate := doc{"id": later.problem, "kind": "product", "text": "Which of the two pages do you want?"}
		if code, reply := e.callJSON(t, "POST", "/api/ops/problem_escalate", escalate, e.ownerHeaders()); code != 400 {
			t.Errorf("escalation without a need: %d %v", code, reply)
		}
		escalate["need"] = "design"
		var refused *HTTPError
		if _, err := e.app.runOp(run, "problem_escalate", jsonBytes(escalate), nil); !errors.As(err, &refused) || refused.Code != 403 {
			t.Errorf("a run asks about a Problem that its bot does not own: %v", err)
		}
		if code, reply := e.callJSON(t, "POST", "/api/ops/problem_escalate", escalate, e.ownerHeaders()); code != 200 || reply["questionId"] == "" {
			t.Errorf("escalation: %d %v", code, reply)
		}
		// One holder: what a person took or the bot handed up stays off the bot after it resumes, until it is given back. A
		// question to the paused bot is on the same list.
		handed := add("direct", "problem:invented:handed", "")
		lifecycleSQL(t, e, "UPDATE problem SET owner_bot_id='paused-bot',wake_reason='changed' WHERE id=ANY($1)", []string{paused.problem, handed.problem})
		lifecycleSQL(t, e, "INSERT INTO question(id,kind,project_id,text,asked_by,state,addressed_to) VALUES ('to-bot','operator_decision',$1,'Invented','fleet','open','bot:paused-bot')", project)
		if code, reply := e.callJSON(t, "POST", "/api/ops/problems_list", doc{"waiting": true}, e.ownerHeaders()); code != 200 || !strings.Contains(string(jsonBytes(reply["questions"])), "to-bot") {
			t.Errorf("question to a paused bot: %d %v", code, reply["questions"])
		}
		cluster := add("stuck-cluster", "problem:stuck-cluster:invented", "")
		lifecycleSQL(t, e, "UPDATE problem SET owner_bot_id='paused-bot' WHERE id=$1", cluster.problem)
		if code, reply := e.callJSON(t, "POST", "/api/ops/problem_update", doc{"id": paused.problem, "note": "Looking"}, e.ownerHeaders()); code != 200 {
			t.Errorf("take: %d %v", code, reply)
		}
		lifecycleSQL(t, e, "UPDATE execution SET bot_id='paused-bot',state='running' WHERE id=$1", handed.run)
		lifecycleSQL(t, e, "UPDATE bot SET paused=false WHERE id='paused-bot'")
		asBot := &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail), agent: "execution:" + handed.run}
		if _, err := e.app.runOp(asBot, "problem_escalate", jsonBytes(doc{"id": handed.problem, "kind": "coordinator", "text": "Restart the invented service"}), nil); err != nil {
			t.Errorf("hand up: %v", err)
		}
		for _, w := range []work{cluster} {
			if _, err := e.app.runOp(asBot, "problem_escalate", jsonBytes(doc{"id": w.problem, "kind": "coordinator", "text": "Invented"}), nil); err != nil {
				t.Errorf("hand up: %v", err)
			}
		}
		if _, err := e.app.runOp(run, "problem_update", jsonBytes(doc{"id": handed.problem, "giveBack": true}), nil); !errors.As(err, &refused) || refused.Code != 403 {
			t.Errorf("a run gives a held Problem back: %v", err)
		}
		// Until somebody takes it, the bot may go on with what it handed up: repeat, another host, a repair task, another
		// agent. How the Problem ends is not its decision, nor is anything on the list that is closed to every agent.
		holder := func(name string, id, want string) {
			t.Helper()
			var got string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT CASE WHEN held_at IS NULL THEN 'free' ELSE held_by END || coalesce('/' || wake_reason,'') FROM problem WHERE id=$1", id).Scan(&got); err != nil || got != want {
				t.Errorf("%s: holder %q, want %q: %v", name, got, want, err)
			}
		}
		refusedBot := func(name, op string, body doc, code int, words string) {
			t.Helper()
			refused = nil
			if _, err := e.app.runOp(asBot, op, jsonBytes(body), nil); !errors.As(err, &refused) || refused.Code != code || !strings.Contains(refused.Msg, words) {
				t.Errorf("%s: %v, want %d %q", name, err, code, words)
			}
		}
		// One question that the run may not withdraw keeps none of the others; alone, it is refused by name.
		lifecycleSQL(t, e, "INSERT INTO question(id,kind,project_id,text,asked_by,state) VALUES ('ask-mine','operator_decision',$1,'Invented',$2,'open'),('ask-others','operator_decision',$1,'Invented','fleet','open')", project, "execution:"+handed.run)
		if out, err := e.app.runOp(asBot, "questions_withdraw", jsonBytes(doc{"ids": []string{"ask-others", "ask-mine"}, "reason": "Answered elsewhere"}), nil); err != nil || js(out) != `{"skipped":[{"id":"ask-others","state":"open"}],"withdrawn":["ask-mine"]}` {
			t.Errorf("withdraw one of two: %s, %v", js(out), err)
		}
		refusedBot("the bot withdraws the question of another", "questions_withdraw", doc{"ids": []string{"ask-others"}, "reason": "Invented"}, 403, "ask-others")
		lifecycleSQL(t, e, "DELETE FROM question WHERE id IN ('ask-mine','ask-others')")
		refusedBot("the bot closes its hand-up", "problem_update", doc{"id": handed.problem, "close": "fixed", "note": "Invented"}, 409, "handed up")
		for name, body := range map[string]doc{"watches": {"phase": "watching"}, "snoozes": {"phase": "snoozed", "snoozedUntil": now.Add(time.Hour).Format(time.RFC3339)}, "sets a wait for": {"snoozedUntil": now.Add(time.Hour).Format(time.RFC3339)}} {
			body["id"] = handed.problem
			refusedBot("the bot "+name+" its hand-up", "problem_update", body, 409, "handed up")
		}
		for _, action := range []string{"offer", "complete_with_gap", "fail", "supersede"} {
			body := doc{"id": handed.problem, "action": action, "reason": "Invented"}
			if action == "supersede" {
				body["sourceTaskId"], body["prUrl"] = paused.task, "https://github.com/invented/invented/pull/1"
			}
			refusedBot("the bot ends its hand-up with "+action, "problem_recover", body, 409, "handed up")
		}
		refusedBot("a retry passes the hold", "problem_recover", doc{"id": handed.problem, "action": "retry", "reason": "Invented"}, 409, "task recovery actions do not apply")
		refusedBot("the bot works on a Problem that a person took", "problem_update", doc{"id": paused.problem, "note": "Mine"}, 409, "holds this Problem")
		refusedBot("the bot hands the same Problem up again", "problem_escalate", doc{"id": handed.problem, "kind": "coordinator", "text": "Again"}, 409, "already")
		for name, open := range map[string]bool{"task_delivery_check_request": true, "task_retry": true, "session_start": true, "task_create": true, "task_release": true,
			"message_send": true, "price_add": true, "access_onboard": false, "youtrack_project_connect": true, "youtrack_project_disconnect": true, "balance_set": true, "balance_undo": true,
			"connections_set_intake": true, "connections_set_limits": true, "connections_set_key_policy": false, "budget_set": false, "person_group_change": false, "access_grant_people": false, "connections_set_access": false, "artifact_purge": false} {
			if err := agentMayCall(asBot, name); (err == nil) != open {
				t.Errorf("%s for a bot: %v, want open %v", name, err, open)
			}
			if err := agentMayCall(&Request{agent: asBot.agent, botHome: "desiign"}, name); slices.Contains(installationWide, name) && err == nil {
				t.Errorf("%s is open to a general bot", name)
			}
		}
		if _, err := e.app.runOp(asBot, "problem_update", jsonBytes(doc{"id": handed.problem, "note": "More evidence"}), nil); err != nil {
			t.Errorf("a note on a hand-up: %v", err)
		}
		holder("a note alone", handed.problem, "bot:paused-bot")
		var repair string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT code FROM task WHERE id=$1", paused.task).Scan(&repair); err != nil {
			t.Fatal(err)
		}
		if _, err := e.app.runOp(asBot, "problem_update", jsonBytes(doc{"id": handed.problem, "work": repair}), nil); err != nil {
			t.Errorf("a repair task for a hand-up: %v", err)
		}
		holder("with an open repair task", handed.problem, "free")
		lifecycleSQL(t, e, "UPDATE problem SET work='' WHERE id=$1", handed.problem)
		if _, err := e.app.runOp(asBot, "problem_escalate", jsonBytes(doc{"id": handed.problem, "kind": "coordinator", "text": "Restart the invented service"}), nil); err != nil {
			t.Errorf("hand up after the repair: %v", err)
		}
		// The run woken because nobody took the hand-up may close it with a proof, until a person takes it.
		untaken := add("direct", "problem:invented:untaken", "")
		lifecycleSQL(t, e, "UPDATE problem SET owner_bot_id='paused-bot',held_by='bot:paused-bot',held_at=now(),held_need='Invented' WHERE id=$1", untaken.problem)
		end := doc{"id": untaken.problem, "close": "nothing-to-do", "note": "The fault is gone"}
		refusedBot("no wake for this hand-up", "problem_update", end, 409, "handed up")
		lifecycleSQL(t, e, `UPDATE execution SET data=data || jsonb_build_object('wakeProblems',jsonb_build_object($2::text,'untaken')) WHERE id=$1`, handed.run, untaken.problem)
		refusedBot("no proof", "problem_update", end, 400, "with proof")
		end["proof"] = doc{"version": "invented", "check": "Invented", "evidence": "Invented"}
		lifecycleSQL(t, e, "UPDATE problem SET held_by='person' WHERE id=$1", untaken.problem)
		refusedBot("a person took it", "problem_update", end, 409, "holds this Problem")
		lifecycleSQL(t, e, "UPDATE problem SET held_by='bot:paused-bot' WHERE id=$1", untaken.problem)
		if _, err := e.app.runOp(asBot, "problem_update", jsonBytes(end), nil); err != nil {
			t.Errorf("the bot closes a hand-up that nobody took: %v", err)
		}
		lifecycleSQL(t, e, "UPDATE execution SET data=data-'wakeProblems' WHERE id=$1", handed.run)
		// The watch of a route Problem ends once: at another cause, or at a failed test while nothing open is linked.
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,text,data) VALUES ('route-watch','problem:route:invented','route-health','Invented','{"routeCause":"host-checkout"}')`)
		for _, c := range []struct {
			name, work, cause string
			tested            time.Duration
			ends              bool
		}{
			{"no test since the watch began", "", "host-checkout", -time.Hour, false},
			{"the awaited test failed", "", "host-checkout", time.Hour, true},
			{"the same failure while the repair is open", repair, "host-checkout", time.Hour, false},
			{"the same failure while the repair is paused", repair, "host-checkout", time.Hour, false},
			{"another cause while the repair is open", repair, "host-remote", -time.Hour, true},
		} {
			lifecycleSQL(t, e, "UPDATE problem SET phase='watching',phase_at=now(),wake_reason=NULL,work=$1 WHERE id='route-watch'", c.work)
			if strings.HasSuffix(c.name, "paused") {
				lifecycleSQL(t, e, "UPDATE task SET state='paused',state_before_pause='waiting',wait_reason=NULL WHERE id=$1", paused.task)
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				for _, want := range []bool{c.ends, false} {
					if ended, err := routeWatchEnds(q, "problem:route:invented", []string{c.cause}, ptr(time.Now().Add(c.tested))); err != nil || ended != want {
						t.Errorf("%s: the watch ended %v, want %v: %v", c.name, ended, want, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(c.name, err)
			}
		}
		lifecycleSQL(t, e, "UPDATE task SET state='waiting',state_before_pause=NULL,wait_reason='awaiting recovery' WHERE id=$1", paused.task)
		lifecycleSQL(t, e, "DELETE FROM problem WHERE id='route-watch' AND $1<>''", repair)
		lifecycleSQL(t, e, "UPDATE execution SET state='succeeded' WHERE id=$1", handed.run)
		woken := func(name string, want bool) {
			t.Helper()
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				got, err := q.db().ProblemsWakePending(q.ctx(), db.ProblemsWakePendingParams{Bot: "paused-bot", BatchAt: tstz(time.Now())})
				if err == nil && got != want {
					t.Errorf("%s: bot woken %v, want %v", name, got, want)
				}
				return err
			}); err != nil {
				t.Fatal(name, err)
			}
		}
		lifecycleSQL(t, e, "UPDATE problem SET wake_reason=CASE WHEN held_at IS NULL THEN NULL ELSE 'changed' END WHERE owner_bot_id='paused-bot'")
		woken("held", false)
		// Nobody took the hand-up: its bot is woken once, and a person's hold of the same age wakes nobody.
		aged := "UPDATE problem SET held_at=now()-interval '31 minutes',wake_reason='changed' WHERE held_at IS NOT NULL AND $1<>''"
		for _, c := range []struct {
			name, change string
			want         bool
		}{
			{"a hand-up of this minute", "UPDATE problem SET wake_reason='changed' WHERE id=$1", false},
			{"untaken, with a question to the owner", "UPDATE question SET data=jsonb_build_object('problemId',$1::text) WHERE id='to-bot'", false},
			{"untaken", "UPDATE question SET data='{}' WHERE id='to-bot' AND $1<>''", true},
			{"the pass after its wake", aged, false},
			{"raised again with the same evidence", `INSERT INTO audit_log(id,actor,target,field,value) SELECT gen_random_uuid()::text,'fleet','problem:P-'||seq,x.f,x.v::jsonb
				FROM problem,(VALUES ('open','"back"'),('holder','"coordinator"')) x(f,v) WHERE problem.id=$1`, false},
			{"it waits for a task", "UPDATE problem SET work='" + repair + "' WHERE id=$1", false},
			{"that task ended", "UPDATE task SET state='cancelled',state_at=now(),wait_reason=NULL WHERE code='" + repair + "' AND $1<>''", true},
			{"the pass after that", aged, false},
		} {
			if strings.HasPrefix(c.name, "untaken,") {
				lifecycleSQL(t, e, aged, handed.problem)
				lifecycleSQL(t, e, "UPDATE problem SET phase='snoozed' WHERE id=$1", cluster.problem)
			}
			lifecycleSQL(t, e, c.change, handed.problem)
			if err := e.app.store.Write(e.ctx, nil, []string{"problems:watch"}, func(q *Request) error {
				n, err := wakeUntakenHandUps(q)
				if err == nil && (n == 1) != c.want {
					t.Errorf("%s: %d bots woken, want one: %v", c.name, n, c.want)
				}
				return err
			}); err != nil {
				t.Fatal(c.name, err)
			}
			woken(c.name, c.want)
		}
		if reason := waits("the task ended", doc{})[handed.problem].Reason; !strings.Contains(reason, ": Restart the invented service. What it waited for has ended: "+repair+" (cancelled) at ") {
			t.Errorf("the list does not say what ended: %q", reason)
		}
		lifecycleSQL(t, e, "UPDATE task SET state='waiting',wait_reason='awaiting recovery' WHERE code=$1", repair)
		lifecycleSQL(t, e, "UPDATE problem SET work='' WHERE id=$1", handed.problem)
		lifecycleSQL(t, e, "UPDATE problem SET phase='snoozed' WHERE id=$1", cluster.problem)
		if list := waits("held", doc{}); list[cluster.problem].Reason == "" || !strings.HasPrefix(list[paused.problem].Reason, "Taken by "+signatureWord(e.app.peopleSnapshot().person(testOwnerEmail).Name, signatureLetters)+" at ") ||
			!strings.HasPrefix(list[handed.problem].Reason, "Handed up by Invented at ") || !strings.HasSuffix(list[handed.problem].Reason, ": Restart the invented service") {
			t.Errorf("held Problems: %v", list)
		}
		// problem_get and every problems_list row carry the hold, and only the hold.
		holds := map[string]*contract.ProblemHold{}
		if code, reply := e.callJSON(t, "POST", "/api/ops/problems_list", doc{"limit": 200}, e.ownerHeaders()); code != 200 {
			t.Errorf("list: %d %v", code, reply)
		} else {
			var out contract.ProblemsListReply
			if err := json.Unmarshal(jsonBytes(reply), &out); err != nil {
				t.Fatal(err)
			}
			for _, row := range out.Problems {
				holds[row.Id] = row.Held
			}
		}
		for name, id := range map[string]string{"handed up": handed.problem, "not held": later.problem} {
			code, reply := e.callJSON(t, "POST", "/api/ops/problem_get", doc{"id": id}, e.ownerHeaders())
			var out contract.ProblemGetReply
			if err := json.Unmarshal(jsonBytes(reply), &out); code != 200 || err != nil {
				t.Fatal(name, code, reply, err)
			}
			listed, ok := holds[id]
			hold := out.Problem.Held
			if !ok || !reflect.DeepEqual(hold, listed) || (hold != nil) != (id == handed.problem) {
				t.Errorf("%s: problem_get %v, problems_list %v (listed %v)", name, hold, listed, ok)
			} else if hold != nil && (hold.By != "Invented" || hold.Since == "" || !strings.HasSuffix(hold.Reason, ": Restart the invented service")) {
				t.Errorf("%s: hold %+v", name, *hold)
			}
		}
		// The outside agent of a person with full access takes it through the hub, and reads there that it is the holder.
		lifecycleSQL(t, e, `INSERT INTO oauth_client(client_id,client_name,redirect_uris) VALUES ('taker-client','fixture',ARRAY['http://localhost/callback'])`)
		lifecycleSQL(t, e, `INSERT INTO agent_connection(id,person_email,label,client_id,client_claim,run_token_id) VALUES ('taker',$1,'Invented agent','taker-client','fixture','')`, testOwnerEmail)
		taker := &hubFleetCall{auth: &hubAuthContext{person: e.app.peopleSnapshot().person(testOwnerEmail), connID: "taker", label: "Invented agent"}, sessionID: "ms_taker.signature", started: time.Now()}
		request, name := httptest.NewRequest("POST", "/mcp", nil), "Session for "+signatureWord(taker.auth.person.Name, signatureLetters)
		lifecycleSQL(t, e, `UPDATE problem p SET held_at=(SELECT max(at) FROM audit_log WHERE target='problem:P-'||p.seq AND project_id=p.project_id AND field='holder' AND value='"coordinator"') WHERE id=$1`, handed.problem)
		reference := ""
		if out, err := e.app.dispatchHubTool(e.ctx, request, taker.auth, "problem_get", jsonBytes(doc{"projectId": project, "id": handed.problem})); err != nil {
			t.Fatal(err)
		} else if got := out.result.(contract.ProblemGetReply); got.Takeover == nil || got.Takeover.Accepted {
			t.Errorf("the reference of a hand-up through the hub: %+v", got.Takeover)
		} else {
			reference = got.Takeover.Reference
		}
		// Two sessions act with the reference that both read: the second is refused and learns who has the Problem.
		rival := &hubFleetCall{auth: taker.auth, sessionID: "ms_rival.signature", started: time.Now()}
		for _, c := range []struct {
			by     *hubFleetCall
			refuse string
		}{{taker, ""}, {rival, "already accepted. Taken by " + name + " at "}} {
			_, err := e.app.dispatchHubFleetOp(e.ctx, request, c.by, "problem_update", jsonBytes(doc{"projectId": project, "id": handed.problem, "note": "On it", "work": "Restarting for " + c.by.sessionID, "takeover": reference}))
			if (err == nil) != (c.refuse == "") || err != nil && !strings.Contains(err.Error(), c.refuse) {
				t.Errorf("%s takes the hand-up: %v, want %q", c.by.sessionID, err, c.refuse)
			}
		}
		lifecycleSQL(t, e, "UPDATE problem SET work='' WHERE id=$1 AND work='Restarting for ms_taker.signature'", handed.problem)
		holder("taken from the bot", handed.problem, testOwnerEmail+"/changed") // a recorded wake: a held Problem delivers none
		if out, err := e.app.dispatchHubTool(e.ctx, request, taker.auth, "problem_get", jsonBytes(doc{"projectId": project, "id": handed.problem})); err != nil {
			t.Errorf("read the holder through the hub: %v", err)
		} else if got, ok := out.result.(contract.ProblemGetReply); !ok || got.Problem.Held == nil || got.Problem.Held.By != name {
			t.Errorf("the holder through the hub: %s", jsonBytes(out.result))
		}
		// A title the session states later changes no signature of the act.
		lifecycleSQL(t, e, `INSERT INTO audit_log(id,actor,target,field,value) VALUES (gen_random_uuid()::text,'invented','agent-session:taker/ms_taker','title','"Later"')`)
		// Since: the time of the holder's own act. held_at has the hand-up, and after a reopening the reopening.
		lifecycleSQL(t, e, "UPDATE problem SET held_at=now()-interval '6 days' WHERE id=$1", handed.problem)
		lifecycleSQL(t, e, "UPDATE audit_log SET at=now()-interval '2 days' WHERE target='problem:P-'||(SELECT seq FROM problem WHERE id=$1) AND payload->>'transition'='taken'", handed.problem)
		for _, when := range []string{"taken", "raised again"} {
			if when == "raised again" { // only a source with known evidence keeps its holder
				lifecycleSQL(t, e, "UPDATE problem SET source='task-recovery' WHERE id=$1", handed.problem)
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					p, err := q.db().ProblemGet(q.ctx(), handed.problem)
					if err != nil {
						return err
					}
					if err := problemsCloseIDs(q, []string{p.ID}, "cleared"); err != nil {
						return err
					}
					return problemReopen(q, db.ProblemReopenParams{ID: p.ID, Text: p.Text, Data: p.Data, Severity: "normal"})
				}); err != nil {
					t.Fatal(err)
				}
				lifecycleSQL(t, e, "UPDATE problem SET source='direct' WHERE id=$1", handed.problem)
			}
			code, reply := e.callJSON(t, "POST", "/api/ops/problem_get", doc{"id": handed.problem}, e.ownerHeaders())
			var out contract.ProblemGetReply
			if err := json.Unmarshal(jsonBytes(reply), &out); code != 200 || err != nil || out.Problem.Held == nil || out.Problem.Responsibility == nil {
				t.Fatal(when, code, reply, err)
			}
			since, err := time.Parse(time.RFC3339, out.Problem.Held.Since)
			if err != nil || time.Since(since).Round(time.Hour) != 48*time.Hour || out.Problem.Held.By != name || deref(out.Problem.Responsibility.ActionAt) != out.Problem.Held.Since {
				t.Errorf("%s: held %+v, action at %s, %v", when, *out.Problem.Held, deref(out.Problem.Responsibility.ActionAt), err)
			}
		}
		// Whose hold it is comes from the record of the act, never from how the name is written. Another person's hold is
		// named only to a reader with full access, whom the site names it to as well.
		const limited, other = "limited@example.test", "other@example.test"
		lifecycleSQL(t, e, `INSERT INTO person(email,name,roles) VALUES ($1,$1,'{operator}')`, limited)
		lifecycleSQL(t, e, `INSERT INTO person_grant(email,object_kind,object_id) VALUES ($1,'project',$2)`, limited, project)
		limitedPerson := &Person{Email: limited, Roles: []string{"operator"}, Grants: []personGrant{{Kind: "project", ID: project}}}
		people := map[string]*Person{limited: limitedPerson}
		for _, p := range e.app.peopleSnapshot().list() {
			people[p.Email] = p
		}
		e.app.publishPeople(people)
		for _, c := range []struct {
			reader             *Person
			text, holder, want string
		}{
			{limitedPerson, "A name in another form", limited, name},
			{limitedPerson, "Their agent for " + limited, other, ""},
			{taker.auth.person, "Their agent for " + limited, other, name},
		} {
			lifecycleSQL(t, e, "UPDATE problem SET held_by=$2 WHERE id=$1", handed.problem, c.text)
			lifecycleSQL(t, e, "UPDATE audit_log SET on_behalf_of=$2 WHERE target='problem:P-'||(SELECT seq FROM problem WHERE id=$1) AND payload->>'transition'='taken'", handed.problem, c.holder)
			auth := *taker.auth
			auth.person = c.reader
			if out, err := e.app.dispatchHubTool(e.ctx, request, &auth, "problem_get", jsonBytes(doc{"projectId": project, "id": handed.problem})); err != nil {
				t.Errorf("%s reads the holder %q through the hub: %v", c.reader.Email, c.text, err)
			} else if got, ok := out.result.(contract.ProblemGetReply); !ok || got.Problem.Held == nil || got.Problem.Held.By != c.want || strings.Contains(got.Problem.Held.Reason, "Restart") ||
				(got.Takeover != nil) != (c.reader == taker.auth.person) || got.Problem.Responsibility.CanUpdate != (c.reader == taker.auth.person) {
				t.Errorf("%s reads the holder %q of %s through the hub, want %q: %s", c.reader.Email, c.text, c.holder, c.want, jsonBytes(out.result))
			}
		}
		// The stall of a run that its host did not take quotes the run's wait, which can name an account of others. The
		// record keeps it; a reader with a project scope gets the short text. The transaction is taken back.
		takenBack := errors.New("the invented stall is taken back")
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			task, run := newID(), newID()
			for _, sql := range []string{
				"INSERT INTO task(id,project_id,title,state) VALUES ($1,'" + project + "','Invented '||$2::text,'in_progress')",
				"INSERT INTO execution(id,kind,state,observation,task_id,project_id,host_id,data) VALUES ($2,'agent_run','preparing','confirmed',$1,'" + project + "','invented-host',jsonb_build_object('waitDetail','" + (&handoutAccountLock{"invented-account"}).Error() + "'))",
				"INSERT INTO command(id,execution_id,host_id,kind,status,handed_out,payload) VALUES ($1,$2,'invented-host','start','pending',false,'{}')",
			} {
				if _, err := q.tx.Exec(q.ctx(), sql, task, run); err != nil {
					return err
				}
			}
			if err := recordTaskStallSignal(q, task, time.Now().Add(2*executionHandoffLimit), false); err != nil {
				return err
			}
			for _, reader := range []*Person{nil, limitedPerson} {
				q.person = reader
				got, err := problemGetOp(q, &contract.ProblemGetRequest{Cause: ptr(taskRecoveryCause(task, "stalled"))})
				if err != nil {
					return err
				}
				if reply := string(jsonBytes(got)); strings.Contains(reply, "invented-account") == (reader != nil) || strings.Contains(reply, "Waiting for the account row lock.") != (reader != nil) {
					t.Errorf("problem_get of a hand-out stall for a scoped reader (%t): %s", reader != nil, reply)
				}
				home, err := homeProblemsList(q, db.HomeProblemsSummaryParams{})
				if err != nil {
					return err
				}
				if i := slices.IndexFunc(home, func(p db.Problem) bool { return p.ID == got.Problem.Id }); i < 0 || strings.Contains(home[i].Text, "invented-account") == (reader != nil) {
					t.Errorf("the home view of the stall for a scoped reader (%t): %+v", reader != nil, home)
				}
				if status, err := executionStatus(q, &contract.ExecutionStatusRequest{ExecutionId: run}); err != nil || strings.Contains(string(jsonBytes(status)), "invented-account") == (reader != nil) {
					t.Errorf("execution_status of the same run for a scoped reader (%t): %s, %v", reader != nil, jsonBytes(status), err)
				}
				view, err := workStallsView(q, &contract.WorkStallsViewRequest{})
				if err != nil {
					return err
				}
				detail, err := taskDetail(q, task)
				if err != nil {
					return err
				}
				listed := slices.IndexFunc(view.Stalls, func(s contract.WorkStallRow) bool { return s.TaskId == task })
				if listed < 0 || detail.Stall == nil {
					return fmt.Errorf("the invented stall is not shown: %+v, %+v", view.Stalls, detail.Stall)
				}
				for place, reason := range map[string]string{"work_stalls_view": view.Stalls[listed].Reason, "task_get": detail.Stall.Reason} {
					if strings.Contains(reason, "invented-account") == (reader != nil) || strings.HasSuffix(reason, "Waiting for the account row lock.") != (reader != nil) {
						t.Errorf("%s of a hand-out stall for a scoped reader (%t): %q", place, reader != nil, reason)
					}
				}
			}
			return takenBack
		}); !errors.Is(err, takenBack) {
			t.Fatal(err)
		}
		// Fleet's own Problem has no project. Only a person with full access reads and takes it through the hub, under project fleet.
		for id, settings := range map[string]string{
			"fleet":           `"name":"Fleet","repos":[]`,
			"invented-closed": `"name":"Invented closed","data":"personal","repos":[{"id":"main","remote":"git@git.invented:group/closed-repo.git"}]`,
		} {
			lifecycleSQL(t, e, `INSERT INTO definition SELECT (jsonb_populate_record(d, jsonb_build_object('id', $2::text, 'path', 'config/projects/' || $2 || '/project.json'))).* FROM definition d WHERE kind='project' AND id=$1`, project, id)
			lifecycleSQL(t, e, `INSERT INTO definition_revision SELECT (jsonb_populate_record(r, jsonb_build_object('id', $2::text, 'content', $3::text))).* FROM definition_revision r WHERE kind='project' AND id=$1`,
				project, id, `{"settings":{"id":"`+id+`",`+settings+`,"contextFiles":[]},"contextFiles":[]}`)
		}
		lifecycleSQL(t, e, `INSERT INTO person_grant(email,object_kind,object_id) VALUES ($1,'project','fleet')`, limited)
		limitedPerson.Grants = append(limitedPerson.Grants, personGrant{Kind: "project", ID: "fleet"})
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data) VALUES ('hub-own','problem:signal:hub-own','direct',NULL,'Harmless','{}'),('hub-fleet','problem:signal:hub-fleet','direct','fleet','Harmless','{}'),
			('hub-closed','problem:signal:hub-closed','direct',NULL,'Harmless','{"raw":"no answer from\nclosed-repo"}')`)
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,phase,snoozed_until) VALUES ('hub-snoozed','problem:signal:hub-snoozed','direct',NULL,'Harmless','{}','snoozed',now()+interval '1 day'),
			('hub-snoozed-fleet','problem:signal:hub-snoozed-fleet','direct','fleet','Harmless','{}','snoozed',now()+interval '1 day')`)
		lifecycleSQL(t, e, `INSERT INTO activity(kind,verb,outcome,section,subject,group_key) VALUES ('release','changed','info','system','host:hub-own','hub-own'),('settings','changed','info','system','host:hub-setting','hub-setting')`)
		lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,title) VALUES ('hub-talk','nobody@invented.test','Talk outside projects')`)
		lifecycleSQL(t, e, `INSERT INTO telegram_person(email,telegram_user_id,username,language,linked_at) VALUES ($1,990,'invented','en',now())`, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,kind,text,state,telegram_message_id,sent_at) VALUES ('daily-summary:2026-01-01',990,'text','Invented','sent',801,now())`)
		lifecycleSQL(t, e, `INSERT INTO trigger(id,session_id,revision,name,text,when_kind,enabled) VALUES ('hub-talk-wake','hub-talk',1,'Invented','Invented','manual',true)`)
		lifecycleSQL(t, e, `INSERT INTO trigger(id,project_id,revision,name,text,when_kind,enabled,op,op_input) VALUES ('hub-own-job','fleet',1,'Invented job','','manual',true,'fleet_job','{"job":"daily-summary"}')`)
		for _, c := range []struct {
			reader  *Person
			project string
			sees    bool
		}{{taker.auth.person, "fleet", true}, {taker.auth.person, project, false}, {limitedPerson, "fleet", false}} {
			auth := *taker.auth
			auth.person = c.reader
			call := func(op, id string) (string, error) {
				body, hub := jsonBytes(doc{"projectId": c.project, "id": id}), &hubFleetCall{auth: &auth, sessionID: taker.sessionID, started: time.Now()}
				switch op {
				case "problems_list":
					body = jsonBytes(doc{"projectId": c.project, "limit": 200})
				case "schedule_view", "schedule_outside":
					body = jsonBytes(doc{"projectId": c.project})
				case "problem_update":
					body = jsonBytes(doc{"projectId": c.project, "id": id, "note": "On it"})
				case "problem_recover":
					body = jsonBytes(doc{"projectId": c.project, "id": id, "action": "retry", "reason": "Invented"})
				}
				if slices.Contains(hubFleetOps, op) {
					out, err := e.app.dispatchHubFleetOp(e.ctx, request, hub, op, body)
					return string(jsonBytes(out.result)), err
				}
				out, err := e.app.dispatchHubTool(e.ctx, request, &auth, op, body)
				return string(jsonBytes(out.result)), err
			}
			for _, op := range []string{"problem_get", "problem_history", "problem_update"} {
				_, unknown := call(op, "hub-none")
				got, err := call(op, "hub-own")
				if c.sees && (err != nil || op == "problem_get" && !strings.Contains(got, `"fleetOwn":true`) || op == "problem_update" && !strings.Contains(got, `"by":"Later`+strings.TrimPrefix(name, "Session")+`"`)) ||
					!c.sees && (err == nil || unknown == nil || err.Error() != unknown.Error()) {
					t.Errorf("%s of Fleet's own Problem by %s under %s: %v (unknown: %v) %s", op, c.reader.Email, c.project, err, unknown, got)
				}
			}
			_, unknown := call("problem_recover", "hub-none")
			if _, err := call("problem_recover", "hub-own"); err == nil || unknown == nil || strings.Contains(err.Error(), "task recovery actions do not apply") != c.sees || !c.sees && err.Error() != unknown.Error() {
				t.Errorf("problem_recover of Fleet's own Problem by %s under %s: %v (unknown: %v)", c.reader.Email, c.project, err, unknown)
			}
			// A host's release is Fleet's own too; no other entry without a project is.
			if got, err := call("history_view", ""); err != nil || strings.Contains(got, "host:hub-own") != c.sees || strings.Contains(got, "host:hub-setting") {
				t.Errorf("History of %s for %s: %v %.2000s", c.project, c.reader.Email, err, got)
			}
			if out, err := e.app.dispatchHubTool(e.ctx, request, &auth, "history_view", jsonBytes(doc{"projectId": c.project, "sessionId": "hub-talk"})); err == nil || strings.Contains(err.Error(), "Talk") {
				t.Errorf("History under %s for %s of a conversation without a project: %v %s", c.project, c.reader.Email, err, jsonBytes(out.result))
			}
			// The schedule has the same bounds: a snooze of Fleet's own Problem shows to full access under fleet only, and
			// a person limited to project fleet reads that project's snooze and no other row. A trigger of a conversation outside projects shows to nobody. Fleet's own daily jobs show as its own Problems do.
			// What runs outside Fleet reads through the hub too, never a server's timers: those are not one project's.
			if _, noProject := e.app.dispatchHubTool(e.ctx, request, &auth, "schedule_outside", []byte(`{}`)); noProject == nil || !strings.Contains(noProject.Error(), "projectId is required") {
				t.Errorf("schedule_outside without a project on the hub: %v", noProject)
			}
			if got, err := call("schedule_outside", ""); err != nil || strings.Contains(got, `"timer:`) || strings.Contains(got, `"server:`) {
				t.Errorf("schedule_outside under %s for %s: %v %s", c.project, c.reader.Email, err, got)
			}
			if got, err := call("schedule_view", ""); err != nil || strings.Contains(got, `"problem:hub-snoozed"`) != c.sees || strings.Contains(got, `"problem:hub-snoozed-fleet"`) != (c.project == "fleet") || strings.Contains(got, "hub-talk-wake") || strings.Contains(got, "hub-own-job") != (c.project == "fleet") {
				t.Errorf("Schedule of %s for %s: %v %.2000s", c.project, c.reader.Email, err, got)
			}
			// Entries outside Fleet: a source that cannot be read is one row, never nothing; server timers are for full access only.
			outside, err := e.app.runOp(&Request{app: e.app, r: request.WithContext(e.ctx), person: c.reader}, "schedule_outside", []byte(`{}`), nil)
			if text := string(jsonBytes(outside)); err != nil || !strings.Contains(text, "GitHub could not be read") || strings.Contains(text, "full access only") != (c.reader == limitedPerson) || strings.Contains(text, `"timer:`) {
				t.Errorf("schedule_outside for %s: %v %s", c.reader.Email, err, text)
			}
			byRun, err := e.app.runOp(&Request{app: e.app, r: request.WithContext(e.ctx), person: c.reader, agent: "execution:invented"}, "schedule_outside", []byte(`{}`), nil)
			if text := string(jsonBytes(byRun)); err != nil || !strings.Contains(text, "with server_timers") || strings.Contains(text, `"timer:`) {
				t.Errorf("schedule_outside for an agent run of %s: %v %s", c.reader.Email, err, text)
			}
			list, err := call("problems_list", "")
			if err != nil || strings.Contains(list, "signal:hub-own") != c.sees || strings.Count(list, `"fleetOwn":true`) > 0 != c.sees || strings.Contains(list, "signal:hub-fleet") != (c.project == "fleet") {
				t.Errorf("Problems of %s for %s: %v %s", c.project, c.reader.Email, err, list)
			}
			// A Problem that names a project closed to outside agents gives its code and state, not its words.
			if one, err := call("problem_get", "hub-closed"); c.sees {
				changed, refused := call("problem_update", "hub-closed")
				for _, got := range []string{one, list, changed} {
					if err != nil || refused != nil || !strings.Contains(got, `"id":"hub-closed"`) || !strings.Contains(got, "The details are on the site.") || strings.Contains(got, "closed-repo") || strings.Contains(got, "signal:hub-closed") {
						t.Errorf("a Problem that names a closed project: %v %v %s", err, refused, got)
					}
				}
			}
		}
		lifecycleSQL(t, e, "DELETE FROM trigger WHERE id IN ('hub-talk-wake','hub-own-job')")
		lifecycleSQL(t, e, "DELETE FROM telegram_outbox WHERE id='daily-summary:2026-01-01'")
		lifecycleSQL(t, e, "DELETE FROM telegram_person WHERE telegram_user_id=990")
		lifecycleSQL(t, e, "DELETE FROM problem WHERE id IN ('hub-own','hub-fleet','hub-closed','hub-snoozed','hub-snoozed-fleet')")
		lifecycleSQL(t, e, "DELETE FROM session WHERE id='hub-talk'")
		lifecycleSQL(t, e, "DELETE FROM definition_revision WHERE kind='project' AND id IN ('fleet','invented-closed')")
		lifecycleSQL(t, e, "DELETE FROM definition WHERE kind='project' AND id IN ('fleet','invented-closed')")
		delete(people, limited) // later cases count the people of the project
		e.app.publishPeople(people)
		lifecycleSQL(t, e, "DELETE FROM person_grant WHERE email=$1", limited)
		lifecycleSQL(t, e, "DELETE FROM person WHERE email=$1", limited)
		lifecycleSQL(t, e, "UPDATE problem SET held_by=$2 WHERE id=$1", handed.problem, testOwnerEmail)
		lifecycleSQL(t, e, "WITH x AS (DELETE FROM execution_totals t USING execution e WHERE e.id=t.execution_id AND e.kind='tool_run' AND e.data->>'tool'='problem_update') SELECT 1") // later cases count the calls
		lifecycleSQL(t, e, "DELETE FROM execution WHERE kind='tool_run' AND data->>'tool'='problem_update'")
		if reason := waits("taken", doc{})[handed.problem].Reason; !strings.HasPrefix(reason, "Taken by "+name) || !strings.HasSuffix(reason, ": Restart the invented service") {
			t.Errorf("taken from the bot: %q", reason)
		}
		if code, reply := e.callJSON(t, "POST", "/api/ops/problem_update", doc{"id": handed.problem, "giveBack": true}, e.ownerHeaders()); code != 200 {
			t.Errorf("give back: %d %v", code, reply)
		}
		woken("given back", true)
		if _, waiting := waits("given back", doc{})[handed.problem]; waiting {
			t.Error("a Problem that is back with its bot still waits for the coordinator")
		}
		if _, waiting := waits("escalated", doc{})[later.problem]; waiting {
			t.Error("a Problem with an open question still waits for the coordinator")
		}
		// The next look at the task rewrites the Problem; that does not make it due before the next limit.
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			p, err := q.db().ProblemGet(q.ctx(), delivery.problem)
			if err != nil {
				return err
			}
			return refreshTaskRecoveryProblem(q, p, Problem{Cause: p.Cause, ProjectID: project, Text: "Another reason",
				Data: doc{"taskId": delivery.task, "executionId": delivery.run, "code": deliveryDecision}})
		}); err != nil {
			t.Fatal(err)
		}
		var due int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE id=$1 AND (data->>'ownerDeadlineAt')::timestamptz > now()-interval '30 minutes'`, delivery.problem).Scan(&due); err != nil || due != 1 {
			t.Errorf("a refreshed Problem is due again before the next limit: %d, %v", due, err)
		}
		// A handed-up Problem that Fleet clears and raises again with the same evidence stays handed up; new evidence goes to the bot.
		lifecycleSQL(t, e, "UPDATE problem SET owner_bot_id='paused-bot',held_by='bot:paused-bot',held_at=now()-interval '1 hour',held_need='Invented need' WHERE id=$1", delivery.problem)
		for _, c := range []struct{ code, want string }{{string(deliveryDecision), "bot:paused-bot"}, {"invented-new-reason", "free/back"}} {
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				p, err := q.db().ProblemGet(q.ctx(), delivery.problem)
				if err != nil {
					return err
				}
				if err := problemsCloseIDs(q, []string{p.ID}, "cleared"); err != nil {
					return err
				}
				data := map[string]any{}
				if err := json.Unmarshal(p.Data, &data); err != nil {
					return err
				}
				data["code"] = c.code
				return problemReopen(q, db.ProblemReopenParams{ID: p.ID, Text: p.Text, Data: jsonBytes(data), Severity: "normal"})
			}); err != nil {
				t.Fatal(err)
			}
			holder("back with "+c.code, delivery.problem, c.want)
		}
		lifecycleSQL(t, e, "UPDATE problem SET owner_bot_id=NULL,wake_reason=NULL WHERE id=$1", delivery.problem)

		// The release ends an open card of the old kind: its Problem stays on the list, and a question asked later is
		// announced. A card that still has a reason stays.
		old := others["missing result"]
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,cause,text,asked_by,state,data) SELECT 'old-card','operator_decision',$2,cause,'Invented','fleet','open',
			jsonb_build_object('problemId',id,'escalation','only-you','ownerDeadline',true) FROM problem WHERE id=$1`, old.problem, project)
		lifecycleSQL(t, e, "UPDATE problem SET phase='escalated',question_id='old-card' WHERE id=$1", old.problem)
		lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,kind,text,state,telegram_message_id,sent_at) VALUES ('qp:old-card',77,'text','Invented','sent',800,now())`)
		pausedCard := others["critical, not for him"] // a refresh rewrote this card and it has no mark
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,cause,text,asked_by,state,data) SELECT 'critical-card','operator_decision',$2,cause,'Critical problem P-' || seq || ' needs your attention. Check',
			'fleet','open',jsonb_build_object('problemId',id,'escalation','only-you') FROM problem WHERE id=$1`, pausedCard.problem, project)
		lifecycleSQL(t, e, "UPDATE problem SET phase='escalated',question_id='critical-card' WHERE id=$1", pausedCard.problem)
		migration, err := os.ReadFile("migrations/20261223T0640Z_owner_deadline_cards_end.sql")
		if err != nil {
			t.Fatal(err)
		}
		_, endCards, _ := strings.Cut(string(migration), "SELECT migration_save_changes('problem');")
		for _, statement := range strings.SplitAfter(endCards, ";\n") {
			if strings.TrimSpace(statement) != "" {
				lifecycleSQL(t, e, statement)
			}
		}
		expect("old card ended", old, 0, "working", "coordinator")
		ended("old card ended", "old-card")
		expect("card that stays", late, 1, "escalated", "owner")
		if list := waits("old card", doc{}); list[old.problem].Reason == "" || list[pausedCard.problem].Reason == "" {
			t.Errorf("the Problem of an ended card left the list: %v", list)
		}
		// Who answers: a worker's question on a task without a managing bot, Fleet's choice about a stall and a review that
		// does not converge go to the coordinator, although the project has a live PM bot. The owner is asked when a result
		// would be lost, or for access.
		lifecycleSQL(t, e, "DELETE FROM question WHERE id='to-bot'")
		lifecycleSQL(t, e, "INSERT INTO session(id,project_id,bot_id,directed_by,subject) VALUES ('problem-talk',$1,'paused-bot',$2,'problems')", project, testOwnerEmail)
		lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,project_id,session_id,bot_id,data) VALUES ('problem-run','agent_run','succeeded',$1,'problem-talk','paused-bot','{}')", project)
		lifecycleSQL(t, e, "UPDATE problem SET given_to='problem-run' WHERE id=$1", old.problem)
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			// The last stage of a stall without a recovery action: no bot of another duty, no card, one holder.
			if _, err := q.tx.Exec(q.ctx(), `UPDATE problem SET stall_since=now()-interval '2 hours',stall_stage='owner',data=data||'{"stallKind":"idle"}' WHERE id=$1`, old.problem); err != nil {
				return err
			}
			p, err := q.db().ProblemGet(q.ctx(), old.problem)
			if err != nil {
				return err
			}
			if bots, err := stallDiagnosticCandidates(q, p); err != nil || slices.Contains(bots, "paused-bot") {
				t.Errorf("a PM bot diagnoses a stall: %v, %v", bots, err)
			}
			asked, err := askWorkStallDecision(q, p, "")
			if err != nil {
				return err
			}
			if p, err = q.db().ProblemGet(q.ctx(), old.problem); err != nil || asked != "" || p.QuestionID != nil || p.HeldAt == nil {
				t.Errorf("a stall without a recovery action: question %q, held %v, %v", asked, p.HeldAt, err)
			}
			if _, err := q.tx.Exec(q.ctx(), `UPDATE problem SET stall_since=NULL,stall_stage=NULL,held_by=NULL,held_at=NULL,held_need=NULL,data=data-'stallKind' WHERE id=$1`, old.problem); err != nil {
				return err
			}
			// A task waits for its own recovery Problem only while somebody has that Problem; then an idle stall that repeats it ends.
			later := time.Now().Add(2 * taskIdleInterval())
			if _, err := q.tx.Exec(q.ctx(), "UPDATE execution SET updated_at=now()-interval '9 days' WHERE bot_id='paused-bot'"); err != nil {
				return err
			}
			bot, snoozed := "phase='working',owner_bot_id='paused-bot',wake_reason=NULL,given_to='problem-run'", "phase='snoozed',wake_reason=NULL,snoozed_until=now()+interval '60 days'"
			for _, c := range []struct {
				name, set, by string
				idle          bool
			}{{"closed", "state='closed'", "", true}, {"stuck at a running bot", bot + ",phase='stuck'", "", true}, {"at a bot after its last wake", bot, "", true},
				{"at a bot, waiting for another task", bot + ",work=(SELECT code FROM task WHERE id='" + paused.task + "')", "", true},
				{"with a pending wake", bot + ",wake_reason='changed'", "", false}, {"with a wake that nothing fires", bot + ",wake_reason='changed'", "no trigger", false},
				{"with a live run", bot, "running", false}, {"beside a stall's own pass", bot + ",given_to=NULL", "running", true},
				{"with a run that no host takes", bot, "preparing", true}, {"with a run that a host starts", bot, "started", false},
				{"with a run that waits for a quota reset", bot, "quota", false},
				{"snoozed by a bot", snoozed, "execution:" + handed.run, true}, {"snoozed by a person", snoozed, testOwnerEmail, false},
				{"snoozed by a person until now", snoozed + ",snoozed_until=now()", testOwnerEmail, true}, {"on the list", "phase='working',owner_bot_id=NULL", "", false}} {
				set := map[string]string{}
				for _, v := range strings.Split("state='open',"+c.set, ",") {
					column, value, _ := strings.Cut(v, "=")
					set[column] = value
				}
				columns, values := slices.Collect(maps.Keys(set)), []string{}
				for _, column := range columns {
					values = append(values, set[column])
				}
				if _, err := q.tx.Exec(q.ctx(), "UPDATE problem SET ("+strings.Join(columns, ",")+")=ROW("+strings.Join(values, ",")+") WHERE id=$1", old.problem); err != nil {
					return err
				}
				state := map[string]string{"running": "running", "preparing": "preparing", "started": "preparing", "quota": "preparing"}[c.by]
				for _, statement := range []string{"DELETE FROM command WHERE execution_id='problem-run'",
					"UPDATE trigger SET enabled=" + fmt.Sprint(c.by != "no trigger") + " WHERE id='paused-bot-wake'",
					"UPDATE execution SET state='" + firstString(state, "succeeded") + "',data='{}' WHERE id='problem-run'",
					map[string]string{"started": "INSERT INTO command(id,execution_id,kind) VALUES ('problem-start','problem-run','start')",
						"quota": `UPDATE execution SET data=jsonb_build_object('dispatchQuotaWait',jsonb_build_object('resetAt',(extract(epoch FROM now())*1000)::bigint+60000)) WHERE id='problem-run'`}[c.by]} {
					if statement == "" {
						continue
					}
					if _, err := q.tx.Exec(q.ctx(), statement); err != nil {
						return err
					}
				}
				if c.by == "no trigger" {
					var listed bool
					if err := q.tx.QueryRow(q.ctx(), "SELECT problem_waiting_since(problem) IS NOT NULL FROM problem WHERE id=$1", old.problem).Scan(&listed); err != nil || !listed {
						t.Errorf("own Problem %s is on the list: %v, %v", c.name, listed, err)
					}
				}
				if strings.HasPrefix(c.name, "snoozed") {
					if _, err := q.tx.Exec(q.ctx(), "INSERT INTO audit_log(id,actor,target,field,project_id,value) SELECT gen_random_uuid()::text,$2,'problem:P-'||seq,'phase',project_id,'\"snoozed\"' FROM problem WHERE id=$1", old.problem, c.by); err != nil {
						return err
					}
				}
				if ids, err := q.db().TaskLivenessDue(q.ctx(), db.TaskLivenessDueParams{IdleBefore: tsOf(&later), TaskID: &old.task}); err != nil || len(ids) == 1 != c.idle {
					t.Errorf("own Problem %s: %d idle tasks, %v", c.name, len(ids), err)
				}
			}
			task, err := taskLoad(q, old.task)
			if err != nil {
				return err
			}
			latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &old.task})
			if err != nil {
				return err
			}
			if err := recordWorkStall(q, now, idleStallSince(task, latest, taskIdleInterval()), project, "Invented", workStallEvidence{TaskID: old.task, ExecutionID: latest.ID, Kind: "idle", Reason: "Invented"}); err != nil {
				return err
			}
			stalls, err := q.db().OpenWorkStalls(q.ctx())
			if err != nil {
				return err
			}
			for _, stall := range stalls {
				if stall.TaskID == old.task {
					if err := advanceWorkStall(q, later, stall, false, false); err != nil {
						return err
					}
					if left, err := q.db().ProblemGet(q.ctx(), stall.ID); err != nil || left.State != "closed" {
						t.Errorf("an idle stall beside the task's own Problem: %s, %v", left.State, err)
					}
				}
			}
			if err := recordWriterDecision(q, old.run, old.task, project, ptr("Decision needed: whose scope?")); err != nil {
				return err
			}
			for id, data := range map[string]any{
				"ask-review": doc{"reviewConvergence": doc{}}, "ask-stall": workStallDecision{StallEscalation: true, Escalation: "work-stall"},
				"ask-lost": doc{"reviewConvergence": doc{}, "need": "lost_result"}, "ask-access": workStallDecision{StallEscalation: true, Escalation: "work-stall", Need: "access"},
			} {
				if _, err := askQuestionAs(q, questionAsk{ID: id, Kind: "operator_decision", ProjectID: project, Text: "Invented", AskedBy: ptr("fleet"), Data: jsonBytes(data)}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var answered string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT string_agg(CASE WHEN id LIKE 'ask-%' THEN id ELSE 'writer' END || '=' ||
			CASE WHEN class LIKE 'owner_%' THEN 'owner' WHEN question_waiting_since(question) IS NOT NULL THEN 'coordinator' ELSE class END, ' ' ORDER BY id LIKE 'ask-%', id)
			FROM question WHERE state='open' AND (id LIKE 'ask-%' OR request_id=$1)`, "writer-decision:"+old.run).Scan(&answered); err != nil ||
			answered != "writer=coordinator ask-access=owner ask-lost=owner ask-review=coordinator ask-stall=coordinator" {
			t.Errorf("who answers: %q, %v", answered, err)
		}
		lifecycleSQL(t, e, "DELETE FROM question WHERE id LIKE 'ask-%' OR request_id=$1", "writer-decision:"+old.run)
		// Two tasks whose Problems wait for each other's task: both are idle, so both stalls take the ladder.
		undo := errors.New("undo")
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			later := time.Now().Add(2 * taskIdleInterval())
			for _, c := range []struct {
				of, other work
				state     string
			}{{old, paused, "state='waiting',wait_reason='awaiting delivery proof (project delivery observer)'"}, {paused, old, "state='in_progress',wait_reason=NULL"}} {
				if _, err := q.tx.Exec(q.ctx(), "UPDATE task SET "+c.state+" WHERE id=$1", c.of.task); err != nil {
					return err
				}
				if _, err := q.tx.Exec(q.ctx(), `UPDATE problem SET state='open',phase='working',owner_bot_id='paused-bot',wake_reason=NULL,given_to=NULL,held_by=NULL,held_at=NULL,held_need=NULL,question_id=NULL,
					work=(SELECT code FROM task WHERE id=$2) WHERE id=$1`, c.of.problem, c.other.task); err != nil {
					return err
				}
			}
			for _, w := range []work{old, paused} {
				var waits bool
				if err := q.tx.QueryRow(q.ctx(), "SELECT problem_waits_for(problem) IS NOT NULL FROM problem WHERE id=$1", w.problem).Scan(&waits); err != nil {
					return err
				}
				if ids, err := q.db().TaskLivenessDue(q.ctx(), db.TaskLivenessDueParams{IdleBefore: tsOf(&later), TaskID: &w.task}); err != nil || !waits || len(ids) != 1 {
					t.Errorf("a pair that waits for each other: waits %v, %d idle tasks, %v", waits, len(ids), err)
				}
			}
			return undo
		}); !errors.Is(err, undo) {
			t.Fatal(err)
		}
		// Whatever a worker asks is recorded and has one addressee: the owner for access, the managing bot when it runs and is no
		// PM bot, else the coordinator at once. HAL0-like bots have the PM profile and Problems duty.
		lifecycleSQL(t, e, "INSERT INTO bot_task(bot_id,task_id,project_id,link_kind) VALUES ('paused-bot',$1,$2,'managed')", old.task, project)
		worker := &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail), agent: "execution:" + old.run}
		lifecycleSQL(t, e, `INSERT INTO trigger(id,bot_id,project_id,revision,name,text,when_kind,every_ms,if_changed,enabled) VALUES ('for-questions','paused-bot',$1,1,'Invented','Invented','every',600000,'{question}',true)`, project)
		choice := func(need string) doc {
			c := doc{"decision": "Which sorting?", "onSilence": "It stays.", "options": []string{"old", "new"},
				"optionDetails": doc{"old": doc{"label": "Old order", "effect": "Nothing changes."}, "new": doc{"label": "New order", "effect": "The newest is first."}}}
			if need != "" {
				c["need"] = need
			}
			return c
		}
		pictures := &contract.ProductChoice{Options: []string{"a"}, OptionDetails: map[string]contract.ProductChoiceOption{"a": {ImageArtifactIds: []string{"invented"}}}}
		if hint := deref(productChoiceHint(&contract.QuestionAskRequest{Choice: pictures})); !strings.Contains(hint, "choice.need design") {
			t.Errorf("the hint for a design choice with pictures: %q", hint)
		}
		for _, c := range []struct{ name, bot, blocker, want string }{
			{"choice", "paused=false", "choice:", "coordinator"}, {"choice, managing bot", "paused=false,duty", "choice:", "bot:paused-bot"}, {"choice of money", "paused=false,duty", "choice:money", "owner"},
			{"no trigger for questions", "paused=false,duty", "technical", "coordinator"}, {"failing bot", "paused=false,duty", "technical", "coordinator"},
			{"the bot started the conversation", "paused=false,duty", "technical", "coordinator"},
			{"plain", "paused=true", "", "coordinator"}, {"plain, PM bot", "paused=false", "", "coordinator"},
			{"technical, no PM bot runs", "paused=true", "technical", "coordinator"}, {"technical, PM bot", "paused=false", "technical", "coordinator"},
			{"product", "paused=false", "product", "coordinator"}, {"access", "paused=false", "access", "owner"}, {"agent_question", "paused=false", "", "coordinator"},
			{"technical, managing bot", "paused=false,duty", "technical", "bot:paused-bot"}, {"access, managing bot", "paused=false,duty", "access", "owner"},
			{"technical, managing bot paused", "paused=true,duty", "technical", "coordinator"},
		} {
			paused, duty := strings.HasPrefix(c.bot, "paused=true"), "{}"
			if strings.HasSuffix(c.bot, "duty") {
				duty = `{"problems":{"projects":["` + project + `"]}}`
			}
			lifecycleSQL(t, e, "UPDATE bot SET paused=$1 WHERE id='paused-bot'", paused)
			lifecycleSQL(t, e, "UPDATE bot_revision SET duty=$1::jsonb WHERE bot_id='paused-bot'", duty)
			lifecycleSQL(t, e, "UPDATE trigger SET enabled=$1 WHERE id='for-questions'", c.name != "no trigger for questions")
			lifecycleSQL(t, e, "UPDATE bot SET failed_wakes=CASE WHEN $1 THEN 3 ELSE 0 END WHERE id='paused-bot'", c.name == "failing bot")
			lifecycleSQL(t, e, "UPDATE session SET created_by_session_id=CASE WHEN $2 THEN 'problem-talk' END WHERE id=$1", old.session, c.name == "the bot started the conversation")
			var err error
			if c.name == "agent_question" {
				err = e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					return agentQuestionPut(q, &agentQuestion{ID: "asked", Question: "Invented?", TaskID: &old.task, ProjectID: ptr(project), ExecutionID: old.run, SessionID: old.session, State: "open", CreatedAt: nowMs()})
				})
			} else {
				ask := doc{"projectId": project, "requestId": c.name, "text": "Invented?"}
				if need, ok := strings.CutPrefix(c.blocker, "choice:"); ok {
					ask["choice"], ask["addressedTo"] = choice(need), testOwnerEmail
				} else if c.blocker != "" {
					ask["blocker"] = c.blocker
				}
				_, err = e.app.runOp(worker, "question_ask", jsonBytes(ask), nil)
			}
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
				continue
			}
			var got string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT string_agg(CASE WHEN class LIKE 'owner_%' AND coalesce(addressed_to,'') NOT LIKE 'bot:%' THEN 'owner' WHEN class='coordinator' AND question_waiting_since(question)=asked_at AND addressed_to IS NULL THEN 'coordinator'
				ELSE coalesce(addressed_to,'nobody') END,' ') FROM question WHERE state='open' AND task_id=$1`, old.task).Scan(&got); err != nil || got != c.want {
				t.Errorf("%s: %q answers, %v, want %q", c.name, got, err, c.want)
			}
			lifecycleSQL(t, e, "DELETE FROM question WHERE state='open' AND task_id=$1", old.task)
		}
		// A conversation without a task that the running bot started: its trigger leaves the question out, so the coordinator gets it.
		lifecycleSQL(t, e, "UPDATE bot SET paused=false WHERE id='paused-bot'")
		lifecycleSQL(t, e, "INSERT INTO session(id,project_id,bot_id,directed_by) VALUES ('bot-talk',$1,'paused-bot',$2)", project, testOwnerEmail)
		lifecycleSQL(t, e, "INSERT INTO session(id,project_id,created_by_session_id,directed_by) VALUES ('child-talk',$1,'bot-talk',$2)", project, testOwnerEmail)
		lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,project_id,session_id,data) VALUES ('child-run','agent_run','running',$1,'child-talk','{}')", project)
		if _, err := e.app.runOp(&Request{app: e.app, person: worker.person, agent: "execution:child-run"}, "question_ask", jsonBytes(doc{"projectId": project, "requestId": "child", "text": "Invented?"}), nil); err != nil {
			t.Error(err)
		}
		var listed bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT addressed_to IS NULL AND question_waiting_since(question)=asked_at FROM question WHERE asked_by='execution:child-run'").Scan(&listed); err != nil || !listed {
			t.Errorf("a question without a task is on the coordinator's list: %v, %v", listed, err)
		}
		lifecycleSQL(t, e, "DELETE FROM question WHERE asked_by='execution:child-run'")
		lifecycleSQL(t, e, "DELETE FROM execution WHERE id='child-run'")
		lifecycleSQL(t, e, "DELETE FROM session WHERE id IN ('child-talk','bot-talk')")
		lifecycleSQL(t, e, "DELETE FROM bot_task WHERE bot_id='paused-bot'")
		// A task that waits only for an acceptance is the coordinator's: the offer is on his list and raises no stall for the owner.
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,asked_by,asked_at,state) VALUES ('old-offer','acceptance',$1,$2,'Invented','fleet',now()-interval '90 days','open')`, project, old.task)
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			var listed bool
			if err := q.tx.QueryRow(q.ctx(), "SELECT class NOT LIKE 'owner_%' AND question_waiting_since(question)=asked_at FROM question WHERE id='old-offer'").Scan(&listed); err != nil {
				return err
			}
			stalls, err := workStallSignals(q, old.task, time.Now())
			if err == nil && (!listed || slices.ContainsFunc(stalls, func(s db.TaskStallSignalsRow) bool { return s.QuestionID != "" })) {
				t.Errorf("an overdue acceptance offer: on the coordinator's list %v, stalls %v", listed, stalls)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		// Only a person's own login may accept some results: the row says so, and has no action for anybody else.
		lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"acceptance":"human"}' WHERE id=$1`, old.task)
		for caller, want := range map[*Request]int{{app: e.app, person: worker.person}: 1, worker: 0} {
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				q.person, q.agent = caller.person, caller.agent
				list, err := problemsList(q, &contract.ProblemsListRequest{Waiting: ptr(true)})
				if err == nil && !slices.ContainsFunc(list.Questions, func(w contract.WaitingQuestion) bool {
					return w.Id == "old-offer" && strings.Contains(w.Text, "A person's own login must accept") && len(w.Actions) == want
				}) {
					t.Errorf("a result that a person must accept, for %q: %v", caller.agent, list.Questions)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		lifecycleSQL(t, e, "UPDATE task SET completion_requirements='{}' WHERE id=$1", old.task)
		lifecycleSQL(t, e, "DELETE FROM question WHERE id='old-offer'")
		lifecycleSQL(t, e, "UPDATE bot_revision SET duty='{}' WHERE bot_id='paused-bot'")
		// A question that a conversation with a Telegram room asks about the same Problem is announced there as well.
		lifecycleSQL(t, e, `INSERT INTO telegram_room(id,chat_id,thread_id,kind,title,chat_title) VALUES ('taken-room',78,0,'group','Invented','Invented')`)
		lifecycleSQL(t, e, `INSERT INTO telegram_work(id,room_id,session_id,title,created_by) VALUES ('taken-work','taken-room',$1,'Invented',$2)`, old.session, testOwnerEmail)
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			p, err := q.db().ProblemGet(q.ctx(), old.problem)
			if err != nil {
				return err
			}
			asked, err := createProblemDecision(q, p, questionAsk{Kind: "operator_decision", Text: "Invented?", AskedBy: ptr("invented"),
				ProjectID: project, SessionID: &old.session, Data: jsonBytes(workStallDecision{ProblemID: p.ID, Escalation: "only-you"})}, testOwnerEmail)
			if err != nil {
				return err
			}
			rows, err := q.db().TelegramQuestionsToPush(q.ctx())
			if err == nil && !slices.ContainsFunc(rows, func(row db.TelegramQuestionsToPushRow) bool { return row.ID == asked.QuestionId }) {
				t.Error("a room question after the old card ended is not announced")
			}
			if err != nil {
				return err
			}
			if err := questionsWithdrawReason(q, []string{asked.QuestionId}, "Invented"); err != nil {
				return err
			}
			return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Phase: ptr("working"), ClearQuestion: true})
		}); err != nil {
			t.Fatal(err)
		}
		// A question that an agent asks takes the place of Fleet's card. A card that an older version left behind ends in the
		// audit. The agent's question about a task stays its own through close, reopening and the hand-off.
		second, about, unowned := first, late, Problem{Cause: taskRecoveryCause(old.task, "missing_result"), ProjectID: project, Text: "Again", Data: doc{"taskId": old.task, "executionId": old.run}}
		full := Problem{Cause: cause, ProjectID: project, Text: "Again", Rule: diskCapacityRule, Severity: contract.ProblemSeverityCritical}
		source, raised := "rules", full
		write := func(name string, change func(q *Request, p db.Problem) error) {
			t.Helper()
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				p, err := q.db().ProblemGet(q.ctx(), about.problem)
				if err != nil {
					return err
				}
				return change(q, p)
			}); err != nil {
				t.Fatal(name, err)
			}
		}
		closeAndAudit := func(name string) {
			t.Helper()
			write(name, func(q *Request, _ db.Problem) error { return problemClose(q, raised.Cause) })
			if err := auditStaleLifecycleDecisions(e.ctx, e.app); err != nil {
				t.Fatal(name, err)
			}
		}
		reopen := func(name string) {
			t.Helper()
			write(name, func(q *Request, _ db.Problem) error {
				return problemRaise(q, source, raised)
			})
			limitPassed(about)
			pass()
		}
		cardState := func(name, id, want string) {
			t.Helper()
			var got string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM question WHERE id=$1", id).Scan(&got); err != nil || got != want {
				t.Errorf("%s: card %s, %v, want %s", name, got, err, want)
			}
		}
		ask := func(name string) (asked string) {
			t.Helper()
			write(name, func(q *Request, p db.Problem) error {
				reply, err := createProblemDecision(q, p, questionAsk{Kind: "operator_decision", Text: "Which way?", AskedBy: ptr("invented"), ProjectID: project,
					Data: jsonBytes(workStallDecision{ProblemID: p.ID, Problem: problemCode(p.Seq), Escalation: "only-you"})}, testOwnerEmail)
				asked = reply.QuestionId
				return err
			})
			return asked
		}
		// The row forgets each close, so the audit keeps one record of the close and one of the return.
		var recorded, grown string
		history := `SELECT coalesce(string_agg(concat_ws('/', a.field, a.previous->>0, a.value->>0, a.actor, a.payload->>'reason'), ' ' ORDER BY a.seq), '')
			FROM audit_log a JOIN problem p ON a.target='problem:P-' || p.seq WHERE p.id=$1 AND a.field IN ('open','close')`
		if err := e.ownerStore.pool.QueryRow(e.ctx, history, late.problem).Scan(&recorded); err != nil {
			t.Fatal("history", err)
		}
		closeAndAudit("closed")
		cardState("closed", second, "withdrawn")
		ended("closed", second)
		reopen("reopened")
		if err := e.ownerStore.pool.QueryRow(e.ctx, history, late.problem).Scan(&grown); err != nil ||
			strings.TrimSpace(strings.TrimPrefix(grown, recorded)) != "close/cleared/fleet open/cleared/back/fleet/Again" {
			t.Errorf("%s: history %q after %q, %v, want one close and one return", "history", grown, recorded, err)
		}
		// A run that only changed a Problem did change something: its verdict is not quiet.
		write("history", func(q *Request, p db.Problem) error {
			run := newID()
			if before, err := q.db().BotExecutionMutated(q.ctx(), run); err != nil || before {
				t.Errorf("%s: a run without changes: %v, %v", "history", before, err)
			}
			if _, err := q.tx.Exec(q.ctx(), "SELECT set_config('fleet.actor',$1,true)", "execution:"+run); err != nil {
				return err
			}
			if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Work: ptr("Invented " + run)}); err != nil {
				return err
			}
			if after, err := q.db().BotExecutionMutated(q.ctx(), run); err != nil || !after {
				t.Errorf("%s: a run that changed a Problem: %v, %v, want a change", "history", after, err)
			}
			return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Work: &p.Work})
		})
		expect("reopened", late, 1, "escalated", "owner")
		second = card("reopened", true)
		// Closed by a version that kept the card.
		lifecycleSQL(t, e, "UPDATE problem SET state='closed',closed_at=now(),close_reason='cleared' WHERE id=$1", late.problem)
		if err := auditStaleLifecycleDecisions(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		cardState("left behind", second, "withdrawn")
		reopen("reopened again")
		second = card("reopened again", true)
		if asked := ask("agent question"); asked == second || card("agent question", true) != asked {
			t.Errorf("the Problem does not link the agent's own question %s", asked)
		}
		cardState("agent question", second, "withdrawn")

		about, source, raised = old, "task-recovery", unowned
		for _, c := range []struct {
			name string
			end  string // how the agent's question ends
		}{{"question withdrawn", "withdrawn"}, {"question answered", "answered"}} {
			asked := ask(c.name)
			kept := func(name string) {
				t.Helper()
				var ok bool
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state='open' AND text='Which way?' AND holds_work AND options IS NULL FROM question WHERE id=$1", asked).Scan(&ok); err != nil || !ok {
					t.Errorf("%s: the agent's question changed, %v", name, err)
				}
			}
			for _, asker := range []string{"invented", "fleet"} { // Fleet: an agent's question that an older version took over in place
				lifecycleSQL(t, e, "UPDATE question SET asked_by=$2 WHERE id=$1", asked, asker)
				closeAndAudit(c.name)
				kept(c.name + ", closed")
				reopen(c.name)
				kept(c.name + ", reopened")
				expect(c.name+", reopened beside the question", old, 0, "escalated", "question")
				var linked string
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(question_id,'') FROM problem WHERE id=$1", about.problem).Scan(&linked); err != nil || linked != asked {
					t.Errorf("%s: linked %q, %v, want %q", c.name, linked, err, asked)
				}
			}
			lifecycleSQL(t, e, "UPDATE question SET asked_by='invented' WHERE id=$1", asked)
			limitPassed(about)
			pass()
			expect(c.name+", still open", old, 0, "escalated", "question")
			// The question ends while the Problem stays open: the rule asks again, one limit later.
			write(c.name, func(q *Request, p db.Problem) error {
				if c.end == "withdrawn" {
					return questionsWithdrawReason(q, []string{asked}, "Invented")
				}
				row, err := q.db().TaskQuestionForAnswer(q.ctx(), asked)
				if err != nil {
					return err
				}
				if _, err := recordQuestionAnswer(q, row, "This way", testOwnerEmail); err != nil {
					return err
				}
				return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Phase: ptr("working")})
			})
			pass()
			var links int
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM question WHERE state='open' AND data->>'problemId'=$1", about.problem).Scan(&links); err != nil || links != 0 {
				t.Errorf("%s: %d questions before the limit, %v", c.name, links, err)
			}
			limitPassed(about)
			lifecycleSQL(t, e, "ALTER TABLE question DISABLE TRIGGER USER")
			lifecycleSQL(t, e, "UPDATE question SET updated_at=now()-interval '40 minutes',answered_at=answered_at-interval '40 minutes' WHERE id=$1", asked)
			lifecycleSQL(t, e, "ALTER TABLE question ENABLE TRIGGER USER")
			pass()
			expect(c.name+", after the question ended", old, 0, "working", "coordinator")
		}

	})

	// Without auto-merge a reviewed commit with passed checks is merged by one answer: the owner's, in person, for that commit.
	t.Run("the owner's merge", func(t *testing.T) {
		const project, host, repo = "ownermerge", "gitlab.example.test", "invented/ownermerge"
		if code, reply := e.callJSON(t, "POST", "/api/ops/project_create", doc{"id": project, "requestId": project, "content": doc{"contextFiles": []doc{{"path": "rules.md", "text": "Invented"}}, "settings": doc{
			"id": project, "name": "Invented", "contextFiles": []string{"rules.md"}, "integration": doc{"mode": "pr", "autoMerge": false, "mergeMethod": "merge"}, "execution": doc{"forge": true},
			"delivery": doc{"gitlab": doc{"branch": "main", "deployJobs": []string{"deploy"}}}, "branchPrefix": "fleet", "repos": []doc{{"id": "main", "remote": "git@" + host + ":" + repo + ".git", "forge": "gitlab", "defaultBranch": "main"}}}}}, e.ownerHeaders()); code != 200 {
			t.Fatal(code, reply)
		}
		repos, cached := deliveryLast.repos, pubRecords
		t.Cleanup(func() { deliveryLast.repos, pubRecords = repos, cached })
		task, sid, run := newID(), newID(), newID()
		lifecycleTask(t, e, task, sid, run, "running")
		lifecycleSQL(t, e, "UPDATE task SET project_id=$2 WHERE id=$1", task, project)
		lifecycleSQL(t, e, `UPDATE session SET project_id=$2,payload=payload || '{"access":"write","branch":true,"harness":"claude"}' WHERE id=$1`, sid, project)
		lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,harness='claude',data=data || '{"agentConfig":{"id":"coding-worker","publishing":true},"dispatch":{"projectId":"ownermerge","access":"write"}}' WHERE id=$1`, run, project)
		lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES('merge-host',now(),jsonb_build_object('capabilities',jsonb_build_array($1::text,$2::text)))`,
			contract.ForgeCapability(host+"/"+repo), string(contract.CapabilityPublishingMergeAdmissionV1))
		body := contract.PublishingHostRecord{ProjectId: ptr(project), Provider: "gitlab", Host: host, Repo: repo, Kind: "mr", Number: 7, State: "OPEN",
			Url: "https://" + host + "/" + repo + "/-/merge_requests/7", Branch: "fleet/" + sid, BaseBranch: ptr("main"), SourceExecutionId: &run}
		observe := func(head string, checks *string, reviewed bool) {
			body.HeadSha, body.ChecksState = head, checks
			lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,project_id,at,value) VALUES($1,'invented',$2,'publish_draft',$3,now(),$4::text::jsonb)",
				newID(), "publishing:"+repo, project, string(jsonBytes(body)))
			if reviewed {
				lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,project_id,at,value) VALUES($1,'invented',$2,'code-review',$3,now(),$4::text::jsonb)", newID(), "forge:"+repo+":"+head, project,
					string(jsonBytes(doc{"provider": "gitlab", "host": host, "branch": body.Branch, "headSha": head, "independent": true})))
			}
			rec := publishingRecordToContract(&body, time.Now().UTC().Format(time.RFC3339))
			deliveryMu.Lock()
			deliveryLast.repos = map[string]*deliveryRepo{}
			deliveryMu.Unlock()
			pubMu.Lock()
			pubRecords = map[string]cachedPublishingRecord{publishingRecordKey(project, rec): {PublishingRecord: rec, observedAt: time.Now()}}
			pubMu.Unlock()
		}
		change := forgeChange{project, contract.RepoRef{Provider: "gitlab", Host: host, Slug: repo}, 7}
		live := forgeChangeRead{err: errors.New("invented")} // what the forge says now
		stops := []forgeStopEvent{{"1", forgeMergeOff, "anna", time.Now().Add(-time.Hour)}}
		write := func(who func(*Request), f func(q *Request) error) error {
			return e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				q.forgeReads, q.forgeStops = map[forgeChange]forgeChangeRead{change: live}, map[forgeChange][]forgeStopEvent{change: stops}
				who(q)
				return f(q)
			})
		}
		worker := func(q *Request) { q.agent = "execution:" + run }
		ask := func(head, what string) (reply contract.ApprovalAskReply, err error) {
			err = write(worker, func(q *Request) error {
				reply, err = approvalAsk(q, &contract.ApprovalAskRequest{ExecutionId: run, RequestId: newID(), Action: "live-deploy", What: what, Where: "live", Version: &head, Rollback: ptr("Revert it.")})
				return err
			})
			return reply, err
		}
		answer := func(who func(*Request), id, text string) error {
			return write(who, func(q *Request) error { _, err := answerQuestion(q, id, text, "invented", nil); return err })
		}
		// The writer gets the tool only here, only for this merge, and only as its own run.
		for _, c := range []struct {
			autoMerge, access string
			want              bool
		}{{"false", "write", true}, {"true", "write", false}, {"false", "read", false}} {
			_ = write(func(*Request) {}, func(q *Request) error { // rolled back
				_, err := q.tx.Exec(q.ctx(), `UPDATE definition_revision SET content=jsonb_set(jsonb_set(content::jsonb,'{settings,integration,autoMerge}',$2::text::jsonb),
					'{settings,environments}','[{"hostId":"merge-host","checkoutPath":"/invented/ownermerge"}]')::text WHERE kind='project' AND id=$1`, project, c.autoMerge)
				_, err2 := q.tx.Exec(q.ctx(), "UPDATE session SET payload=jsonb_set(payload,'{access}',to_jsonb($2::text)) WHERE id=$1", sid, c.access)
				x, err3 := executionGetAs[dispatchExecution](q, run)
				start, err4 := e.app.startCommand(q, &x, "merge-host", nil)
				var p contract.StartPayload
				if err := errors.Join(err, err2, err3, err4, lenientDecode(start.Payload, &p)); err != nil {
					t.Error(err)
				}
				got := slices.ContainsFunc(p.FleetOperations, func(raw json.RawMessage) bool { return agentView[agentOperation](raw).Name == "approval_ask" })
				if got != c.want {
					t.Errorf("autoMerge %s, access %s: the writer has approval_ask %t", c.autoMerge, c.access, got)
				}
				return errors.New("rolled back")
			})
		}
		_ = write(worker, func(q *Request) error {
			head := strings.Repeat("1", 40)
			for action, version := range map[contract.ApprovalAction]*string{"money": &head, "live-deploy": nil} {
				var refused *HTTPError
				if _, err := approvalAsk(q, &contract.ApprovalAskRequest{ExecutionId: run, RequestId: newID(), Action: action, What: "A change.", Where: "live", Version: version}); !errors.As(err, &refused) || refused.Code != 403 {
					t.Errorf("a writer asked for %s: %v", action, err)
				}
			}
			bound, err := agentBoundArguments(q, "approval_ask", map[string]json.RawMessage{"executionId": jsonBytes("another")}, run)
			if own, _ := jsonText(bound["executionId"]); err != nil || own != run {
				t.Errorf("a writer asks as %q, %v", own, err)
			}
			return errors.New("rolled back")
		})
		owner := func(q *Request) { q.person = &Person{Email: testOwnerEmail, Owner: true} }
		merges := func(want int) (last contract.PublishingCommandPayload) {
			t.Helper()
			var n int
			var id string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*),coalesce((array_agg(id ORDER BY seq DESC))[1],'') FROM command WHERE project_id=$1 AND kind=$2", project, string(contract.CommandKindPublishing)).Scan(&n, &id); err != nil || n != want {
				t.Fatalf("%d merge requests, %v, want %d", n, err, want)
			}
			if n > 0 {
				if err := write(func(*Request) {}, func(q *Request) error {
					c, err := commandGet(q, id)
					if err == nil {
						err = json.Unmarshal(c.Payload, &last)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			return last
		}
		first, second, third := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
		for _, c := range []struct {
			name     string
			checks   *string
			reviewed bool
			head     string
		}{{"unknown checks", nil, false, first}, {"running checks", ptr("running"), true, first}, {"failed checks", ptr("failed"), true, first},
			{"no review", ptr("completed"), false, second}, {"another commit", ptr("completed"), true, third}} {
			observe(c.head, c.checks, c.reviewed)
			if c.name == "another commit" {
				c.head = first
			}
			if reply, err := ask(c.head, "A change."); err == nil {
				t.Errorf("%s: asked anyway: %+v", c.name, reply)
			}
		}
		observe(first, ptr("completed"), true)
		review := func(q *Request, head string) (run, report string, err error) { // a Fail
			run, report = newID(), newID()
			_, err = q.tx.Exec(q.ctx(), "INSERT INTO execution(id,kind,state,observation,project_id,review_task_id,started_at,ended_at) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,now(),now())", run, project, task)
			_, err2 := q.tx.Exec(q.ctx(), "INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,task_id,state) VALUES($1,$2,'prod','h',1,'text/plain','review.md',$3,$4,'stored')", report, project, run, task)
			_, err3 := q.tx.Exec(q.ctx(), "INSERT INTO review_result_work(execution_id,status,review_head,verdict,artifact_id,delivered_at) VALUES($1,'completed',$2,'fail',$3,now())", run, head, report)
			return run, report, errors.Join(err, err2, err3)
		}
		// A later Fail of the same commit ends its Pass. A card says that a merge deploys only where deploy jobs are on record.
		_ = write(worker, func(q *Request) error {
			owner(q)
			run2, report, err := review(q, first)
			again := &contract.ApprovalAskRequest{ExecutionId: run, RequestId: newID(), Action: "live-deploy", What: "A change.", Where: "live", Version: &first, Rollback: ptr("Revert it.")}
			var refused *HTTPError
			if _, err := approvalAsk(q, again); !errors.As(err, &refused) || refused.Code != 409 || !strings.Contains(refused.Msg, report) {
				t.Errorf("asked after a later failed review: %v", err)
			}
			_, err4 := q.tx.Exec(q.ctx(), "UPDATE review_result_work SET verdict='pass' WHERE execution_id=$1", run2)
			_, err5 := q.tx.Exec(q.ctx(), "UPDATE definition_revision SET content=(content::jsonb #- '{settings,delivery}')::text WHERE kind='project' AND id=$1", project)
			reply, err6 := approvalAsk(q, again)
			if err := errors.Join(err, err4, err5, err6); err != nil {
				t.Error(err)
				return err
			}
			for lang, want := range map[string]string{"en": "into main. Fleet has no deployment on record", "ru": "в ветку main. Выкладка для этой ветки в Fleet не записана"} {
				spec, err := telegramRoomCardSpec(q, *reply.QuestionId, lang, true)
				if err != nil || len(spec.Options) != 2 || spec.Options[0].Value != ownerMergeOnlyYes || !strings.Contains(spec.Options[0].Effect, want) {
					t.Errorf("the %s card of a merge without deploy jobs: %+v, %v", lang, spec, err)
				}
			}
			return errors.New("rolled back")
		})
		card, err := ask(first, "A change.")
		if err != nil || card.State != contract.ApprovalStateOpen || deref(card.QuestionId) == "" {
			t.Fatalf("no card: %+v, %v", card, err)
		}
		for name, who := range map[string]func(*Request){
			"the asking run": func(q *Request) { owner(q); worker(q) },
			"another agent":  func(q *Request) { owner(q); q.agent = "execution:" + newID() },
			"a bot":          func(q *Request) { owner(q); q.agent, q.host = "execution:"+newID(), &authHost{HostID: "merge-host"} },
			"outside agent":  func(q *Request) { owner(q); q.hubFleet, q.hubProject = &hubFleetCall{}, project },
			"site-agents": func(q *Request) {
				q.person = &Person{Email: "site-agents", Owner: true, AccessCommonName: "invented.access"}
			},
			"machine login": func(q *Request) {
				q.person = &Person{Email: testOwnerEmail, Owner: true, MachineProjects: []string{project}}
			},
			"another person": func(q *Request) {
				q.person = &Person{Email: "writer@trial.test", Roles: []string{"operator"}, Grants: []personGrant{{Kind: "*"}}}
			},
		} {
			for _, text := range []string{ownerMergeYes, approvalNo} {
				var refused *HTTPError
				if err := answer(who, *card.QuestionId, text); !errors.As(err, &refused) || refused.Code != 403 {
					t.Errorf("%s answered %q: %v", name, text, err)
				}
			}
		}
		if err := answer(owner, *card.QuestionId, "fine"); err == nil {
			t.Error("a free text counts as an answer")
		}
		merges(0)
		// A new commit: the yes for the old one merges nothing, and the periodic sweep withdraws the card.
		observe(second, ptr("completed"), true)
		if err := answer(owner, *card.QuestionId, ownerMergeYes); err == nil {
			t.Error("a yes for the old commit was accepted")
		}
		merges(0)
		e.app.staleDecisionCursor = passCursor{}
		if err := auditStaleLifecycleDecisions(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		if again, err := ask(second, "A change."); err != nil || deref(again.QuestionId) == *card.QuestionId {
			t.Errorf("the new commit has no card of its own: %+v, %v", again, err)
		} else if err := answer(owner, *again.QuestionId, approvalNo); err != nil {
			t.Error(err)
		} else if same, err := ask(second, "Other words."); err != nil || same.State != contract.ApprovalStateDeclined || *same.QuestionId != *again.QuestionId {
			t.Errorf("asked again after Not now: %+v, %v", same, err)
		}
		var old string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT concat_ws(' ',state,addressed_to) FROM question WHERE id=$1", *card.QuestionId).Scan(&old); err != nil || old != "withdrawn "+testOwnerEmail {
			t.Errorf("the card of the old commit is %s, %v", old, err)
		}
		merges(0)
		observe(third, ptr("completed"), true)
		if card, err = ask(third, "A change.\nWhere: elsewhere"); err != nil {
			t.Fatal(err)
		}
		// Fleet's own words stand on the card, whatever a bot stored.
		lifecycleSQL(t, e, `UPDATE question SET data=data || $2::text::jsonb WHERE id=$1`, *card.QuestionId, string(jsonBytes(doc{
			"inboxRecommendation": doc{"option": ownerMergeYes, "reason": "Swapped."},
			"inboxPresentation": doc{"language": "ru", "summary": "Swapped.", "options": doc{
				ownerMergeYes: doc{"label": "Не сейчас", "effect": "Swapped."}, approvalNo: doc{"label": "Влить и выложить", "effect": "Swapped."}}}})))
		for lang, want := range map[string][]string{"en": {"Merge and deploy", "Not now", "This deploys to production."}, "ru": {"Влить и выложить", "Не сейчас", "Это выложит изменения в продакшен."}} {
			if err := write(owner, func(q *Request) error {
				spec, err := telegramRoomCardSpec(q, *card.QuestionId, lang, true)
				if err != nil {
					return err
				}
				if o := spec.Options; len(o) != 2 || o[0].Value != ownerMergeYes || o[0].Label != want[0] || o[1].Label != want[1] || !strings.HasSuffix(o[0].Effect, want[2]) || o[0].Recommended ||
					strings.Contains(string(jsonBytes(spec)), "Swapped.") || !strings.Contains(spec.Summary, "A change. Where: elsewhere") || !strings.Contains(spec.Details, "anna switched off its auto-merge") {
					t.Errorf("the %s card is %+v", lang, spec)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		// The yes reads everything again. After a restart Fleet knows no status, only what the forge says.
		refused := func(why, want string) {
			t.Helper()
			var no *HTTPError
			if err := answer(owner, *card.QuestionId, ownerMergeYes); !errors.As(err, &no) || no.Code != 409 || !strings.Contains(no.Msg, want) {
				t.Errorf("a yes with %s: %v", why, err)
			}
			merges(0)
		}
		pubMu.Lock()
		pubRecords = map[string]cachedPublishingRecord{}
		pubMu.Unlock()
		refused("unknown checks", "cannot read that the checks")
		live.err, live.pr.HeadSHA, live.pr.checks = nil, third, "running"
		refused("running checks", "cannot read that the checks")
		live.pr.checks = "success"
		stops = append(stops, forgeStopEvent{"2", forgeDraft, "boris", time.Now()})
		refused("a later stop", "boris set it to draft")
		stops = stops[:1]
		lifecycleSQL(t, e, `UPDATE question SET data=jsonb_set(data,'{approval,where}','"https://other.example.test/7"') WHERE id=$1`, *card.QuestionId)
		refused("another change", changedDeliveryHead) // and that card is withdrawn
		if card, err = ask(third, "A change."); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, "UPDATE task SET state='paused',state_before_pause='in_progress' WHERE id=$1", task)
		if err := answer(owner, *card.QuestionId, ownerMergeYes); !errors.Is(err, errPausedTaskMerge) {
			t.Errorf("a yes while the task is paused: %v", err)
		}
		merges(0)
		lifecycleSQL(t, e, "UPDATE task SET state='in_progress',state_before_pause=NULL WHERE id=$1", task)
		if err := answer(owner, *card.QuestionId, ownerMergeYes); err != nil {
			t.Fatal(err)
		}
		if got := merges(1); got.Action != "request_merge" || !got.AutoMerge || deref(got.ExpectedHeadSha) != third || valueOr(got.Number) != 7 || got.MergeMethod != "merge" {
			t.Errorf("the merge request is %+v", got)
		}
		if same, err := ask(third, "Other words."); err != nil || same.State != contract.ApprovalStateApproved {
			t.Errorf("after the yes: %+v, %v", same, err)
		}
		merges(1)
		// The host asks once more before it merges. A review that failed since the yes stops the merge there.
		_ = write(func(*Request) {}, func(q *Request) error {
			q.host = &authHost{HostID: "merge-host"}
			var command string
			err := q.tx.QueryRow(q.ctx(), "SELECT id FROM command WHERE project_id=$1 ORDER BY seq DESC LIMIT 1", project).Scan(&command)
			c, err2 := commandGet(q, command)
			look := body
			look.HostId, look.Action, look.RequestId = "merge-host", ptr(contract.ForgeMergeScopeCheck), ptr(ownerMergeRequest+*card.QuestionId)
			_, before := recordLegacyMergePermission(q, &look, c, "")
			_, report, err3 := review(q, third)
			_, after := recordLegacyMergePermission(q, &look, c, "")
			var refused *HTTPError
			if err := errors.Join(err, err2, err3, before); err != nil || !errors.As(after, &refused) || !strings.Contains(refused.Msg, report) {
				t.Errorf("the last look of the host: %v; after a failed review: %v", err, after)
			}
			return errors.New("rolled back")
		})
		// The forge refuses: the worker gets the reason, once, and the owner can be asked again.
		body.RequestId, body.Error = ptr(ownerMergeRequest+*card.QuestionId), ptr("Invented refusal.")
		var told []agentQueued
		for range 2 {
			if err := write(func(*Request) {}, func(q *Request) error {
				if err := ownerMergeFailed(q, *body.RequestId, project, *body.Error); err != nil {
					return err
				}
				told, err = queuedMessages(q, db.QueuedMessagesParams{SessionID: &sid, RequestID: ptr("failed:" + *body.RequestId)})
				return err
			}); err != nil || len(told) != 1 || !strings.Contains(told[0].Text, "Invented refusal.") {
				t.Fatalf("the worker was told %+v, %v", told, err)
			}
		}
		again, err := ask(third, "A change.")
		if err != nil || again.State != contract.ApprovalStateOpen || *again.QuestionId == *card.QuestionId {
			t.Fatalf("after the refusal: %+v, %v", again, err)
		}
		// The command of the next yes is refused at the handover: it ends without a result, and the worker is told too.
		if err := answer(owner, *again.QuestionId, ownerMergeYes); err != nil {
			t.Fatal(err)
		}
		request := merges(2).RequestId
		if err := write(func(*Request) {}, func(q *Request) error {
			var command, job string
			if err := q.tx.QueryRow(q.ctx(), "SELECT id,execution_id FROM command WHERE project_id=$1 ORDER BY seq DESC LIMIT 1", project).Scan(&command, &job); err != nil {
				return err
			}
			// A host that stopped polling loses the job after five minutes, not before.
			for _, c := range []struct{ minutes, lost int }{{4, 0}, {6, 1}} {
				if _, err := q.tx.Exec(q.ctx(), `WITH job AS (UPDATE execution SET last_seen_at=now()-make_interval(mins => $2) WHERE id=$1 RETURNING host_id)
					UPDATE host_observation SET last_seen_at=now()-make_interval(mins => $2) WHERE id=(SELECT host_id FROM job)`, job, c.minutes); err != nil {
					return err
				}
				rows, err := q.db().DispLostCandidates(q.ctx(), lostCandidateParams([]string{job}))
				if err != nil {
					return err
				}
				if len(rows) != c.lost || c.lost == 1 && lostCandidateCause(rows[0]) != "retirement_host_offline" {
					t.Errorf("a merge whose host is silent for %d minutes: %+v", c.minutes, rows)
				}
			}
			if err := stopPipelineCommand(q, agentCommand{ID: command}, "refused: invented"); err != nil {
				return err
			}
			if _, err := executionAbandon(q, job, "no result"); err != nil {
				return err
			}
			told, err = queuedMessages(q, db.QueuedMessagesParams{SessionID: &sid, RequestID: ptr("failed:" + request)})
			return err
		}); err != nil || len(told) != 1 || !strings.Contains(told[0].Text, "refused: invented") {
			t.Fatalf("after a merge without a result the worker was told %+v, %v", told, err)
		}
		if next, err := ask(third, "A change."); err != nil || next.State != contract.ApprovalStateOpen || *next.QuestionId == *again.QuestionId {
			t.Errorf("after a merge without a result: %+v, %v", next, err)
		}
	})

	// Delivery recovery is about to wake the writer of a draft. A draft that Fleet left gets its turn; one that a person set
	// holds the task until a person releases it, and a run can neither mark it ready nor release it.
	t.Run("stopped on the forge", func(t *testing.T) {
		const project, repo = "stopped", "invented/stopped"
		if code, reply := e.callJSON(t, "POST", "/api/ops/project_create", doc{"id": project, "requestId": project, "content": doc{"contextFiles": []doc{{"path": "rules.md", "text": "Invented"}}, "settings": doc{
			"id": project, "name": "Invented", "contextFiles": []string{"rules.md"}, "integration": doc{"mode": "pr"}, "execution": doc{"forge": true},
			"branchPrefix": "fleet", "repos": []doc{{"id": "main", "remote": "git@github.com:" + repo + ".git", "defaultBranch": "main"}}}}}, e.ownerHeaders()); code != 200 {
			t.Fatal(code, reply)
		}
		head, at := strings.Repeat("9", 40), time.Now().UTC()
		ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: repo}
		change := forgeChange{project, ref, 7}
		for _, byPerson := range []bool{false, true} {
			task, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, sid, run, "succeeded")
			lifecycleSQL(t, e, "UPDATE task SET project_id=$2 WHERE id=$1", task, project)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2,payload=payload || '{"access":"write","branch":true,"harness":"codex"}' WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, "UPDATE execution SET project_id=$2,harness='codex',ended_at=now()-interval '1 minute' WHERE id=$1", run, project)
			var events []forgeStopEvent
			if byPerson {
				events = []forgeStopEvent{{"1", forgeDraft, "anna", at.Add(-time.Second)}}
			}
			target := deliveryRecoveryTarget{ref: ref, sole: true, latestChange: true, worker: db.DeliveryCIWorkersRow{TaskID: &task, ProjectID: ptr(project),
				SessionID: &sid, ExecutionID: run, Number: "7", Branch: "fleet/" + sid, BaseBranch: "main", Head: head}}
			var asked *forgeStopsNeeded
			admit := func(events map[forgeChange][]forgeStopEvent) error {
				return e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					q.forgeStops = events
					err := admitDeliveryCIWorker(q, target, deliveryRecoveryObservation{head: head, draft: true, readAt: at, startedAt: at}, nil)
					if errors.As(err, &asked) {
						return errKitSkip
					}
					return err
				})
			}
			if err := admit(nil); !errors.Is(err, errKitSkip) || asked == nil || asked.change != change {
				t.Fatalf("a turn started without a read of who made the draft: %v, %+v", err, asked)
			}
			if err := admit(map[forgeChange][]forgeStopEvent{change: events}); err != nil {
				t.Fatal(err)
			}
			state := func() (state, reason, by string, runs int) {
				t.Helper()
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,coalesce(hold_reason,''),coalesce(held_by_name,''),
					(SELECT count(*) FROM execution WHERE task_id=t.id) FROM task t WHERE id=$1`, task).Scan(&state, &reason, &by, &runs); err != nil {
					t.Fatal(err)
				}
				return
			}
			got, reason, by, runs := state()
			if !byPerson {
				if got != "in_progress" || runs != 2 {
					t.Errorf("a draft of Fleet: task %s (%s), %d runs, want a second one", got, reason, runs)
				}
				continue
			}
			if got != "paused" || runs != 1 || by != "anna on GitHub" || !strings.Contains(reason, repo+"#7: anna set it to draft at ") {
				t.Errorf("a draft of a person: task %s by %q (%s), %d runs", got, by, reason, runs)
			}
			for _, note := range []string{"Ends when ana is done", "Ends when anna is done"} { // the second corrects the first
				if code, reply := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": task, "holdReason": note}, e.ownerHeaders()); code != 200 ||
					reply["holdReason"] != reason+". Note: "+note || reply["heldBy"] != "github:anna" && reply["heldBy"] != "gitlab:anna" {
					t.Errorf("a note on the stop: %d %v", code, reply)
				}
			}
			ready := func() error {
				return e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					if err := checkTaskMerge(q, "mark_ready", project, repo, 7, "", task); err != nil {
						return err
					}
					q.forgeStops = map[forgeChange][]forgeStopEvent{change: events}
					return checkHumanStop(q, project, ref, 7, "", task)
				})
			}
			if err := ready(); !errors.Is(err, errPausedTaskMerge) {
				t.Errorf("mark ready while held: %v", err)
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				q.person, q.agent = &Person{Email: testOwnerEmail, Owner: true}, "execution:"+run
				_, err := taskTransition(q, task, "release", "")
				return err
			}); err == nil || !strings.Contains(err.Error(), forgeStopRelease) {
				t.Errorf("release by a run: %v", err)
			}
			if code, reply := e.callJSON(t, "POST", "/api/ops/task_release", doc{"taskId": task}, e.ownerHeaders()); code != 200 {
				t.Fatal(code, reply)
			}
			if got, _, _, _ := state(); got == "paused" {
				t.Error("the release left the task held")
			}
			if err := ready(); err != nil {
				t.Errorf("mark ready after the release: %v", err)
			}
			// One request to merge is sent once, until the forge definitely refuses it: then the same request may ask again.
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				b := &contract.PublishingHostRecord{ProjectId: ptr(project), RequestId: ptr(newID()), Provider: "gitlab", Host: "gitlab.example.test",
					Repo: repo, BaseBranch: ptr("main"), Branch: "fleet/" + run, Number: 7, HeadSha: head}
				command := agentCommand{ID: newID()}
				b.CommandId = ptr(command.ID)
				stable, binding := mergeRequestBinding(project, b), mergeReceiptBinding(project, command.ID, b)
				for i, want := range []bool{false, true, false, true} {
					admitted, err := legacyMergeAlreadyAdmitted(q, project, command.ID, b, stable, binding)
					if err != nil {
						return err
					}
					if admitted != want {
						t.Errorf("merge request, step %d: admitted %v, want %v", i, admitted, want)
					}
					if pending, err := draftRebaseMergePending(q, b, task, at); err != nil || pending != want {
						t.Errorf("draft rebase, step %d: merge pending %v, want %v, error %v", i, pending, want, err)
					}
					if admitted {
						err = releaseMergeAdmission(q, b, command)
					} else {
						err = recordMergeAdmission(q, b, command.ID, task, "", 0)
					}
					if err != nil {
						return err
					}
				}
				if err := recordMergeAdmission(q, b, command.ID, task, "", 0); err != nil {
					return err
				}
				other := *b
				other.RequestId = ptr(newID())
				if err := audit(q, "publishing:"+repo, "request_merge", nil, &other, auditExtra{ProjectID: ptr(project)}); err != nil {
					return err
				}
				if pending, err := draftRebaseMergePending(q, b, task, at); err != nil || !pending {
					t.Errorf("another request's receipt settled a pending merge: %v, %v", pending, err)
				}
				if err := audit(q, "publishing:"+repo, "request_merge", nil, b, auditExtra{ProjectID: ptr(project)}); err != nil {
					return err
				}
				if pending, err := draftRebaseMergePending(q, b, task, at); err != nil || pending {
					t.Errorf("the matching receipt did not settle a pending merge: %v, %v", pending, err)
				}
				entry, err := mergeEntry(q, project, task, &other)
				if err != nil {
					return err
				}
				historical := mergeReceiptBinding(project, command.ID, &other)
				if err := audit(q, historical, "merge_admitted", nil, nil, entry); err != nil {
					return err
				}
				if pending, err := draftRebaseMergePending(q, b, task, at); err != nil || !pending {
					t.Errorf("the receipt from before a historical admission settled it: %v, %v", pending, err)
				}
				return releaseMergeAdmission(q, &other, command)
			}); err != nil {
				t.Fatal(err)
			}
			// An agent releases it like a person (fleet.md R7): a machine login, an outside agent on a person's connection and
			// a run of other work. The task's own run and a retry leave the stop in force.
			otherRun := newID()
			lifecycleSQL(t, e, "INSERT INTO execution(id,kind,project_id,state,started_at,last_seen_at,data) VALUES($1,'agent_run',$2,'running',now(),now(),'{}')", otherRun, project)
			// A reviewer of the task and a helper that the task's run started work for the task, though neither names it.
			reviewer, helper, reviewSession, helperSession := newID(), newID(), newID(), newID()
			lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,project_id,payload) VALUES($1,$2,$3,jsonb_build_object('reviewTaskId',$4::text))`, reviewSession, testOwnerEmail, project, task)
			lifecycleSQL(t, e, "INSERT INTO session(id,created_by_execution_id,directed_by,project_id) VALUES($1,$2,$3,$4)", helperSession, run, testOwnerEmail, project)
			for id, session := range map[string]string{reviewer: reviewSession, helper: helperSession} {
				lifecycleSQL(t, e, "INSERT INTO execution(id,kind,project_id,session_id,state,started_at,last_seen_at,data) VALUES($1,'agent_run',$2,$3,'running',now(),now(),'{}')", id, project, session)
			}
			managed := func(id string) func(*Request) { // as /api/hosts/agent-tools binds the call of a run or a bot
				return func(q *Request) {
					q.person, q.agent, q.host = &Person{Email: testOwnerEmail, Owner: true}, "execution:"+id, &authHost{HostID: "stop-host"}
				}
			}
			held := "UPDATE task SET state='paused',state_before_pause='in_progress',wait_reason=NULL,pause_reason='held',held_by='github:anna',hold_reason='Anybody may release this' WHERE id=$1"
			for _, c := range []struct {
				name, trigger string
				ends          bool
				who           func(*Request)
			}{
				{"site-agents", "release", true, func(q *Request) { q.person = &Person{Email: "site-agents", Owner: true} }},
				{"an outside agent", "release", true, func(q *Request) { q.person, q.hubProject = &Person{Email: testOwnerEmail, Owner: true}, project }},
				{"a run of other work", "release", true, managed(otherRun)},
				{"the task's own run", "release", false, managed(run)},
				{"a reviewer of the task", "release", false, managed(reviewer)},
				{"a helper of the task's run", "release", false, managed(helper)},
				{"a person's retry", "retry", false, func(q *Request) { q.person = &Person{Email: testOwnerEmail, Owner: true} }},
			} {
				events = []forgeStopEvent{{"2", forgeDraft, "anna", time.Now()}}
				if c.trigger == "retry" {
					lifecycleSQL(t, e, "UPDATE task SET state='failed',state_before_pause=NULL,wait_reason=NULL,pause_reason=NULL,held_by=NULL WHERE id=$1", task)
				} else {
					lifecycleSQL(t, e, held, task)
				}
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					c.who(q)
					_, err := taskTransition(q, task, c.trigger, "")
					return err
				}); (err != nil) != (c.trigger == "release" && !c.ends) {
					t.Errorf("%s: %v", c.name, err)
				}
				if c.trigger == "release" && !c.ends {
					continue // still held
				}
				err := ready()
				if c.ends && err != nil {
					t.Errorf("mark ready after the release by %s: %v", c.name, err)
				}
				if !c.ends && (err == nil || !strings.Contains(err.Error(), "anna set it to draft") || !strings.Contains(err.Error(), forgeStopRelease)) {
					t.Errorf("mark ready after the %s by %s: %v", c.trigger, c.name, err)
				}
			}
			lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',ended_at=now() WHERE id IN ($1,$2,$3)", otherRun, reviewer, helper)
			// An ordinary hold and a pause cover the stops too, and so does the person's own request to go on.
			for i, letGo := range []func() (int, map[string]any){
				func() (int, map[string]any) {
					lifecycleSQL(t, e, "UPDATE task SET state='paused',state_before_pause='in_progress',wait_reason=NULL,pause_reason='held',held_by=$2 WHERE id=$1", task, testOwnerEmail)
					return e.callJSON(t, "POST", "/api/ops/task_release", doc{"taskId": task}, e.ownerHeaders())
				},
				func() (int, map[string]any) {
					lifecycleSQL(t, e, "UPDATE task SET state='paused',state_before_pause='in_progress',wait_reason=NULL WHERE id=$1", task)
					return e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": task, "action": "resume"}, e.ownerHeaders())
				},
				func() (int, map[string]any) {
					// The same request by a machine login ends nothing: it was not shown the stop. It releases the task first.
					if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
						q.person, q.forgeStops = &Person{Email: "site-agents", Owner: true}, map[forgeChange][]forgeStopEvent{change: events}
						_, _, _, err := resolvePublishingTarget(q, publishingMutationParams{action: "mark_ready", requestID: newID(), projectID: ptr(project), sourceExecutionID: &run, number: ptr(int64(7)), hostID: ptr("stop-host")})
						return err
					}); err == nil || !strings.Contains(err.Error(), forgeStopRelease) {
						t.Errorf("mark ready by site-agents: %v", err)
					}
					lifecycleSQL(t, e, "UPDATE task SET state='in_progress',state_before_pause=NULL,wait_reason=NULL,pause_reason=NULL,held_by=NULL,held_by_name=NULL,hold_reason=NULL WHERE id=$1", task)
					return 200, map[string]any{"error": e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
						q.person = &Person{Email: testOwnerEmail, Owner: true}
						_, _, _, err := resolvePublishingTarget(q, publishingMutationParams{action: "mark_ready", requestID: newID(), projectID: ptr(project), sourceExecutionID: &run, number: ptr(int64(7)), hostID: ptr("stop-host")})
						if err != nil && strings.Contains(err.Error(), "is not online") { // the last step: this test has no host
							return nil
						}
						return err
					})}
				},
			} {
				events = []forgeStopEvent{{"2", forgeDraft, "anna", time.Now()}}
				if code, reply := letGo(); code != 200 || reply["error"] != nil && reply["error"] != error(nil) {
					t.Errorf("let go %d: %d %v", i, code, reply)
				} else if err := ready(); err != nil {
					t.Errorf("mark ready after a person let the task go on (%d): %v", i, err)
				}
			}
			// A key that may not read who stopped a change: the run goes on, and one Problem of the repository says so until
			// a good answer for the same repository.
			cause, other := "problem:forge-stops:github:"+repo, forgeChange{project, contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/other"}, 1}
			refused := errors.New("FORBIDDEN: Resource not accessible by integration")
			for _, c := range []struct {
				change forgeChange
				err    error
				open   int
			}{{change, refused, 1}, {change, refused, 1}, {other, nil, 1}, {change, nil, 0}} {
				if err := forgeStopsBlind(e.ctx, e.app, "github", c.change, c.err); err != nil {
					t.Fatal(err)
				}
				var open int
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM problem WHERE cause=$1 AND state='open' AND text LIKE '%Resource not accessible by integration%'", cause).Scan(&open); err != nil || open != c.open {
					t.Errorf("read error %v: %d open Problems, %v, want %d", c.err, open, err, c.open)
				}
			}
			// A fault that does not pass shows in the stall row after the limit of the other delivery waits, not before.
			for _, late := range []bool{false, true} {
				if late {
					lifecycleSQL(t, e, "UPDATE audit_log SET at=at-interval '1 hour' WHERE target='task:'||$1::text AND field='delivery-recovery-skip'", task)
				}
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					return waitForStopRead(q, target, deliveryRecoveryObservation{head: head, draft: true, readAt: at, startedAt: at}, &forgeStopsUnread{errors.New("provider-timeout")})
				}); err != nil {
					t.Fatal(err)
				}
				var shown int
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM problem WHERE cause=$1 AND state='open' AND data->>'reason' LIKE '%who stopped the change: provider-timeout'", taskRecoveryCause(task, deliveryRecoveryCause)).Scan(&shown); err != nil || (shown == 1) != late {
					t.Errorf("a read that keeps failing, past the limit %v: %d Problems, %v", late, shown, err)
				}
			}
			events = append(events, forgeStopEvent{"3", forgeDequeued, "anna", time.Now().Add(time.Second)})
			if err := ready(); err == nil || !strings.Contains(err.Error(), "anna took it out of the merge queue") {
				t.Errorf("mark ready after a new stop: %v", err)
			}
			if got, _, _, _ := state(); got != "paused" {
				t.Errorf("the refused run left the task %s", got)
			}
		}
		// A cancelled or failed task has its merge switched off like a held one: its wake stays open and repeats a failed
		// command until one succeeds. Later a run's merge request is switched off too, a person's is not.
		lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ('ended-host',now(),jsonb_build_object('capabilities',jsonb_build_array($1::text)))`,
			contract.PublishingHostCapability("github", "github.com", repo))
		for number, trigger := range map[int64]string{8: "cancel", 9: "recovery_fail", 10: "hold"} {
			task, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, sid, run, "succeeded")
			lifecycleSQL(t, e, "UPDATE task SET project_id=$2 WHERE id=$1", task, project)
			lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
			lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", run, project)
			receipt := func(field, source string) {
				lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,project_id,value) VALUES($1,'invented',$2,$3,$4,$5::text::jsonb)", newID(), "publishing:"+repo, field, project,
					string(jsonBytes(doc{"provider": "github", "host": "github.com", "repo": repo, "number": number, "branch": "fleet/" + sid, "headSha": head, "state": "open", "sourceExecutionId": source})))
			}
			write := func(fn func(*Request) error) {
				t.Helper()
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, fn); err != nil {
					t.Fatalf("%s: %v", trigger, err)
				}
			}
			wake := func(name string, commands int, open bool) {
				t.Helper()
				write(func(q *Request) error {
					w, err := q.db().TaskWakeGet(q.ctx(), "task:"+task)
					if err != nil || w.Disposition != nil {
						return err
					}
					return applyTaskWake(q, w.NextAttemptAt.Add(time.Second), &kitClaim{Key: w.ID, Guard: []any{w.Revision}})
				})
				var sent int
				var stays bool
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM command WHERE payload->'payload'->>'action'='cancel_merge_request' AND payload->'payload'->>'number'=$2::text),
					disposition IS NULL FROM task_wake WHERE id='task:'||$1::text`, task, strconv.FormatInt(number, 10)).Scan(&sent, &stays); err != nil || sent != commands || stays != open {
					t.Errorf("%s, %s: %d switch-off commands, wake open %t, %v, want %d, %t", trigger, name, sent, stays, err, commands, open)
				}
			}
			ends := func(status string) {
				lifecycleSQL(t, e, "UPDATE command SET status=$2::command_status WHERE payload->'payload'->>'action'='cancel_merge_request' AND payload->'payload'->>'number'=$1::text", strconv.FormatInt(number, 10), status)
			}
			merge := func(source string) {
				receipt("request_merge", source)
				write(func(q *Request) error { return wakeStoppedTaskMerge(q, project, repo, number) })
			}
			change := func(trigger string) {
				t.Helper()
				write(func(q *Request) error {
					q.person = &Person{Email: testOwnerEmail, Owner: true}
					_, err := taskTransition(q, task, trigger, "Invented")
					return err
				})
			}
			shown := func(want string) { // the open wake is the ended task's next action, in task_get's read-only transaction
				t.Helper()
				code, reply := e.callJSON(t, "POST", "/api/ops/task_get", doc{"taskId": task}, e.ownerHeaders())
				var got string
				if next, _ := reply["nextAction"].(map[string]any); next != nil {
					got = fmt.Sprintf("%v: %v: %v", next["kind"], next["owner"], next["error"])
				}
				if code != 200 || got != want {
					t.Errorf("%s: task_get %d %v, next action %q, want %q", trigger, code, reply["error"], got, want)
				}
			}
			receipt("publish_draft", run)
			receipt("request_merge", run)
			if trigger == "cancel" { // release:now is for a break that was known before the change was written
				lifecycleSQL(t, e, "UPDATE execution SET started_at=now()-interval '1 hour' WHERE id=$1", run)
				for _, c := range []struct{ state, age, branch, says string }{
					{"open", "2 hours", "fleet/" + sid, ""},
					{"open", "1 minute", "fleet/" + sid, "is younger than the run that wrote this change"},
					{"closed", "2 hours", "fleet/" + sid, "is closed"},
					{"open", "2 hours", "fleet/unknown", "no record of the run"},
					{"", "", "fleet/" + sid, "takes the number of the open Problem"},
				} {
					code := "the outage"
					if c.state != "" {
						var seq int64
						if err := e.ownerStore.pool.QueryRow(e.ctx, `INSERT INTO problem(id,cause,source,text,data,state,phase,phase_at,opened_at,closed_at,project_id)
							VALUES($1,$1,'direct','Invented','{}',$2,'new',now(),now()-$3::text::interval,CASE WHEN $2='closed' THEN now() END,$4) RETURNING seq`, newID(), c.state, c.age, project).Scan(&seq); err != nil {
							t.Fatal(err)
						}
						code = problemCode(seq)
					}
					write(func(q *Request) error {
						err := checkReleaseNow(q, &Person{Email: testOwnerEmail, Owner: true}, project, repo, c.branch, code)
						if (err == nil) != (c.says == "") || err != nil && !strings.Contains(err.Error(), c.says) {
							t.Errorf("release now, Problem %+v: %v", c, err)
						}
						if err := checkReleaseNow(q, &Person{Email: "limited@example.test"}, project, repo, c.branch, code); err == nil || c.state != "" && !strings.Contains(err.Error(), "There is no Problem") {
							t.Errorf("release now for a Problem that the person may not see: %v", err)
						}
						return nil
					})
				}
			}
			if trigger == "hold" { // the cancel of a held task gives no new reason: a person may have set a merge since
				lifecycleSQL(t, e, "UPDATE task SET state='queued' WHERE id=$1", task)
				change("hold")
				wake("held", 1, true)
				ends("completed")
				wake("the forge confirmed the hold", 1, false)
				change("cancel")
				wake("cancelled after the hold", 1, false)
				continue
			}
			// A replacement draft never requested merge; the wake still acts on the earlier PR.
			newSession, newRun := newID(), newID()
			lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", newSession, task, project, testOwnerEmail)
			lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,task_id,session_id,project_id) VALUES($1,'agent_run','succeeded',$2,$3,$4)", newRun, task, newSession, project)
			lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,project_id,value) VALUES($1,'invented',$2,'publish_draft',$3,$4)", newID(), "publishing:"+repo, project,
				jsonBytes(doc{"provider": "github", "host": "github.com", "repo": repo, "number": number + 100, "branch": "fleet/" + newSession,
					"headSha": head, "state": "open", "sourceExecutionId": newRun}))
			change(trigger)
			// The ended task's own run is refused when it asks for a merge. A request without a run and a completed task are not.
			refused := func(action, source string, want error) {
				t.Helper()
				write(func(q *Request) error {
					if err := checkTaskMerge(q, action, project, repo, number, "", source); !errors.Is(err, want) {
						t.Errorf("%s by task %q after %s: %v, want %v", action, source, trigger, err, want)
					}
					return nil
				})
			}
			refused("request_merge", task, errEndedTaskMerge)
			refused("request_merge", "", nil)
			refused("mark_ready", task, nil)
			// Fleet's own repository goes through its App, which derives the run from the branch when the command names none:
			// that request is still the person's. The project "fleet" and its host exist only in this transaction.
			// A failed task's settled conversation is archived, which the App refuses earlier; here it is still open.
			undo := errors.New("undo")
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				const app = projectpublisher.Executor
				for _, sql := range []string{
					`INSERT INTO definition SELECT (jsonb_populate_record(d,'{"id":"fleet","path":"invented-fleet"}')).* FROM definition d WHERE kind='project' AND id='` + project + `'`,
					`INSERT INTO definition_revision SELECT (jsonb_populate_record(r,jsonb_build_object('id','fleet','content',
						jsonb_set(replace(replace(content,'` + repo + `','` + projectpublisher.Repo + `'),'"` + project + `"','"fleet"')::jsonb,'{settings,integration,autoMerge}','true')::text))).*
						FROM definition_revision r WHERE kind='project' AND id='` + project + `'`,
					`INSERT INTO host_observation(id,last_seen_at,payload) VALUES ('` + app + `',now(),'{"capabilities":["` + projectpublisher.Capability + `"]}')`,
					`UPDATE session SET project_id='fleet',archived_at=NULL WHERE id='` + sid + `'`,
					`UPDATE execution SET project_id='fleet',host_id='ended-host' WHERE id='` + run + `'`,
				} {
					if err := exec(q, sql); err != nil {
						return err
					}
				}
				q.person = &Person{Email: testOwnerEmail, Owner: true}
				for _, c := range []struct {
					source *string
					want   error
				}{{&run, errEndedTaskMerge}, {nil, nil}} {
					id, err := queuePublishingCommand(q, app, contract.PublishingCommandPayload{Action: "request_merge", RequestId: newID(), ProjectId: "fleet",
						Provider: "github", Host: projectpublisher.Host, Repo: projectpublisher.Repo, Prefix: ptr("fleet"), Branch: ptr("fleet/" + sid), BaseBranch: "main",
						Number: ptr(number), ExpectedHeadSha: &head, MergeMethod: "squash", AutoMerge: true, SourceExecutionId: c.source})
					if err != nil {
						return err
					}
					if err := exec(q, "UPDATE command SET status='started' WHERE id=$1", id); err != nil {
						return err
					}
					command, err := commandGet(q, id)
					if err != nil {
						return err
					}
					if _, err := appPublishingScope(q, &contract.PublishingAppRequest{Action: "request_merge", HostId: app, ExecutionId: command.ExecutionID,
						CommandId: id, ExpectedHeadSha: &head}); !errors.Is(err, c.want) {
						t.Errorf("App merge after %s, source %q: %v, want %v", trigger, deref(c.source), err, c.want)
					}
				}
				return undo
			}); !errors.Is(err, undo) {
				t.Fatalf("App merge after %s: %v", trigger, err)
			}
			wake("ended", 1, true)
			wake("the command is on its way", 1, true)
			ends("failed")
			wake("the command failed", 2, true)
			shown("reconcile: session:" + sid + ": switching off the merge of a closed task")
			ends("completed")
			wake("the forge confirmed", 2, false)
			shown("")
			merge("")
			wake("a person's merge request", 2, false)
			merge(run)
			wake("a run's late merge request", 3, true)
			lifecycleSQL(t, e, "UPDATE task SET state='completed' WHERE id=$1", task)
			refused("request_merge", task, nil)
		}
	})

	// A rule that fires without a fault sends an agent to look at nothing. A closed Bugsink problem comes back at the bar of
	// a new one, counted after its close; a withdrawn owner question counts only when somebody took it back in mid-task.
	t.Run("rules without a fault", func(t *testing.T) {
		keyed, read, events := bugsinkKeyed, bugsinkIssueRead, bugsinkEventsRead
		t.Cleanup(func() { bugsinkKeyed, bugsinkIssueRead, bugsinkEventsRead = keyed, read, events })
		bugsinkKeyed = func(context.Context, *App) (bool, error) { return true, nil }
		bugsinkIssueRead = func(context.Context, *App, string, string) (bugsinkIssue, error) {
			return bugsinkIssue{LastSeen: &now, Title: "Invented"}, nil
		}
		issue, times := newID(), []time.Time{now, now, now, now, now.Add(-2 * time.Hour)}
		bugsinkEventsRead = func(context.Context, *App, string, string) ([]time.Time, error) { return slices.Clone(times), nil }
		// The old report: its facts are only in the note, and the reopen rewrites its text.
		reported := newID()
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,text,data,state,phase,phase_at,closed_at,close_reason,project_id,note)
			VALUES($1,$2,'direct','Invented','{"issueId":"invented"}','closed','new',now(),now()-interval '1 hour','fixed','specq',
			'2026-12-24 events: executions_list 524 at 13:44-13:45 and 520 at 14:08-14:23 UTC. Not 502/503.')`, reported, bugsinkCause+issue)
		for _, want := range []string{"closed", "open"} { // four events after the close and one before it, then five after it
			if err := bugsinkReopenPass(e.ctx, e.app); err != nil {
				t.Fatal(err)
			}
			var state string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM problem WHERE cause=$1", bugsinkCause+issue).Scan(&state); err != nil || state != want {
				t.Errorf("the problem is %s after %d events, %v, want %s", state, len(times), err, want)
			}
			times = append(times, now)
		}
		observed := func(want string) {
			t.Helper()
			code, reply := e.callJSON(t, "POST", "/api/ops/problem_get", doc{"id": reported}, e.ownerHeaders())
			row, _ := reply["problem"].(map[string]any)
			if got := string(jsonBytes(row["observation"])); code != 200 || got != want {
				t.Errorf("observation %d %s, want %s", code, got, want)
			}
		}
		update := func(body doc, status int) {
			t.Helper()
			body["id"] = reported
			if code, reply := e.callJSON(t, "POST", "/api/ops/problem_update", body, e.ownerHeaders()); code != status {
				t.Errorf("problem_update %v: %d %v, want %d", body, code, reply, status)
			}
		}
		old := `{"codes":[520,524],"observedOn":"2026-12-24","operation":"executions_list"}`
		observed(old)
		update(doc{"note": "A newer context without the facts"}, 200)
		observed(old)
		update(doc{"observation": doc{"observedOn": "2026-12-27", "operation": "https://invented/trace", "codes": []int{524}}}, 400)
		update(doc{"observation": doc{"observedOn": "2026-12-27", "operation": "tasks_list", "codes": []int{}}}, 400)
		update(doc{"observation": doc{"observedOn": "2026-12-27", "operation": "tasks_list", "codes": []int{504}}}, 200)
		observed(`{"codes":[504],"observedOn":"2026-12-27","operation":"tasks_list"}`)
		for _, note := range []string{"", "events: executions_list 524", "2026-12-24 events: executions_list 524 at 13:44-13:45 maybe", "2026-12-24 events: executions_list failed"} {
			if got := noteObservation(note); got != nil {
				t.Errorf("note %q read as %+v", note, got)
			}
		}
		// A number in work is a change only with the task's own publication or delivery record.
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			change, err := problemWorkChange(q, "specq", "T-INVENTED-1 · https://github.com/invented/repo/pull/7")
			if change != nil {
				t.Errorf("an unrecorded pull request read as %+v", change)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for text, want := range map[string]string{"T-X-1 ACCESS-20261228-R1 · CLEAN · remove three duplicates · v1 open": "remove three duplicates", "T-X-1 · github:github.com/a/b#9. Invented": "PR #2934", "Fix #2934": ""} {
			data := json.RawMessage(`{}`)
			if want == "PR #2934" {
				data = json.RawMessage(`{"change":"github:github.com/taskqorg/fleet#2934"}`)
			}
			if got := deref(problemTopic("task-recovery", text, data)); got != want {
				t.Errorf("topic of %q: %q, want %q", text, got, want)
			}
		}

		const owner = "routing@example.test"
		want := []string{}
		for name, c := range map[string]struct {
			withdrawal, task string
			counts           bool
		}{
			"by its agent":     {`{"actor":"execution:invented","reason":"Invented"}`, "in_progress", true},
			"after the task":   {`{"actor":"execution:invented","reason":"Invented"}`, "completed", false},
			"without a record": {"", "in_progress", false},
			"by Fleet":         {`{"actor":"fleet","reason":"Invented"}`, "in_progress", false},
			"by a Fleet part":  {`{"actor":"system:invented","reason":"Invented"}`, "in_progress", false},
			"as a consequence": {`{"actor":"somebody","reason":"Invented","automatic":true}`, "in_progress", false},
		} {
			id, task := newID(), newID()
			lifecycleSQL(t, e, "INSERT INTO task(id,title,state,state_at,directed_by) VALUES($1,$1,$2::task_state,now()-interval '1 minute',$3)", task, c.task, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,text,asked_by,asked_at,state,addressed_to,data)
				VALUES($1,'operator_decision',$2,$3,'invented',now()-interval '1 minute','withdrawn',$4,jsonb_strip_nulls(jsonb_build_object('need','access','withdrawal',nullif($5,'')::jsonb)))`, id, task, name, owner, c.withdrawal)
			if c.counts {
				want = append(want, id)
			}
		}
		rows, err := db.New(e.ownerStore.pool).RulesOwnerQuestions(e.ctx, db.RulesOwnerQuestionsParams{OwnerEmail: owner, ObservedAt: tstz(time.Now().Add(time.Minute)), CausePrefix: ownerQuestionCause})
		got := []string{}
		for _, r := range rows {
			if isTrue(r.Finding) {
				got = append(got, r.ID)
			}
		}
		if err != nil || len(rows) != 6 || !slices.Equal(got, want) {
			t.Errorf("findings %v of %d questions, %v; want %v", got, len(rows), err, want)
		}
	})

	// The lists on every open page ask the same facts for each of their rows, or sum rows they do not show. Risk: Live and
	// the balance line answer only after seconds, and a shared answer or a dropped branch changes what they say; or a
	// host card warns of swap that is no trouble, or is silent while it grows.
	t.Run("list reads", func(t *testing.T) {
		until := now.Add(3 * time.Hour).UnixMilli()
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,holder,harness,intake,payload) VALUES('invented','Invented',$1,'codex','paused','{}')`, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO audit_log(id,actor,target,field,payload) VALUES('invented','invented','account:invented','intake',jsonb_build_object('until',$1::bigint))`, until)
		runs := []string{newID(), newID(), newID()}
		for _, run := range runs {
			lifecycleTask(t, e, newID(), newID(), run, "preparing")
			lifecycleSQL(t, e, `UPDATE execution SET data='{"dispatch":{"account":"invented","harness":"codex"}}' WHERE id=$1`, run)
		}
		lifecycleSQL(t, e, "INSERT INTO tool_call_receipt(id,connection,tool,started_at) VALUES('invented-call','invented','read',now())")
		var line contract.BalanceSummaryReply
		var spend contract.ExecutionsRunnersReply
		counted, subscriptions := &countedTx{}, 0
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) {
			st, _ := txLockStates.Load(q.tx)
			counted.Tx = q.tx
			txLockStates.Store(counted, st)
			defer txLockStates.Delete(counted)
			q.tx = counted
			defer func() { q.tx = counted.Tx }()
			if line, err = balanceSummary(q, nil); err != nil {
				return err
			}
			subscriptions = counted.accounts
			spend, err = executionsRunners(q, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		want := "Subscription Invented is Paused until " + time.UnixMilli(until).UTC().Format("Jan 2, 15:04 UTC")
		if waits := string(jsonBytes(line.Groups)); !strings.Contains(waits, want) || subscriptions > 2 {
			t.Errorf("%d reads of the subscriptions for %d waiting runs, waits %s; want one shared read and %q", subscriptions, len(runs), waits, want)
		}
		calls := int64(0)
		for _, s := range spend.Spend {
			if s.Kind == "all" && s.HostId != nil && *s.HostId == "@coordinator" {
				t.Errorf("spend row %+v counts tool receipts, which carry no spend", s)
			}
			if s.Kind == "tool_run" {
				calls += s.Runs
			}
		}
		if calls != 1 {
			t.Errorf("%d tool calls today, want 1", calls)
		}
		// A month's sum that is due is shown once more while the background renews it.
		st, monthKey := e.app.store, "month"+time.Now().UTC().Format(time.DateOnly)
		st.runnerSpendMu.Lock()
		st.runnerSpendReads[monthKey] = runnerSpendRead{drop: time.Now().Add(time.Hour), rows: []contract.RunnerSpend{{Kind: "all", Period: "earlier"}}}
		st.runnerSpendMu.Unlock()
		if err := st.Read(e.ctx, nil, func(q *Request) (err error) { spend, err = executionsRunners(q, nil); return err }); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(spend.Spend, func(s contract.RunnerSpend) bool { return s.Period == "earlier" }) {
			t.Error("the read waited for the month's new sum")
		}
		for until := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			st.runnerSpendMu.Lock()
			renewed := !slices.ContainsFunc(st.runnerSpendReads[monthKey].rows, func(s contract.RunnerSpend) bool { return s.Period == "earlier" })
			st.runnerSpendMu.Unlock()
			if renewed {
				break
			}
			if time.Now().After(until) {
				t.Fatal("the month's sum was not renewed")
			}
		}
		// Grouped calls, read live and then from the summed hours: a call that its caller stopped is not a failed call and
		// never names the cause of another one. A finished call without an end time is no call of today.
		for _, call := range [][2]string{{"mixed", "step:bad-request"}, {"mixed", "unknown:caller-cancelled"}, {"stopped", "unknown:caller-cancelled"},
			{"uncoded", ""}, {"uncoded", "unknown:caller-cancelled"}, {"endless", "step:bad-request"},
			{"refused", ""}, {"refused", "step:query-refused"}, {"denied", "step:not-granted"}} {
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,problem,directed_by,ended_at,data)
				VALUES($1,'tool_run','failed',nullif($2,''),$3,CASE WHEN $4::text<>'endless' THEN now()-interval '2 hours' END,jsonb_build_object('connection',$4::text,
				'status',CASE $4::text WHEN 'refused' THEN 404 WHEN 'denied' THEN 403 END,'errorClass',CASE WHEN $4::text IN ('refused','denied') AND $2::text<>'' THEN 'caller' END))`, newID(), call[1], testOwnerEmail, call[0])
		}
		for _, source := range []string{"live", "summed"} {
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) { spend, err = executionsRunners(q, nil); return err }); err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, r := range spend.Runs {
				got[r.Id] = fmt.Sprint(r.State, " ", valueOr(r.FailedCalls), " ", deref(r.Problem))
			}
			if mixed, stopped := got["calls:/conn:mixed"], got["calls:/conn:stopped"]; mixed != "failed 1 step:bad-request" || stopped != "succeeded 0 unknown:caller-cancelled" {
				t.Errorf("%s calls: mixed %q, stopped %q", source, mixed, stopped)
			}
			// Refused for what was asked, and refused for a lost grant.
			if refused, denied := got["calls:/conn:refused"], got["calls:/conn:denied"]; refused != "succeeded 0 step:query-refused" || denied != "failed 1 step:not-granted" {
				t.Errorf("%s calls: refused %q, denied %q", source, refused, denied)
			}
			if uncoded, endless := got["calls:/conn:uncoded"], got["calls:/conn:endless"]; uncoded != "failed 1 " || endless != "" {
				t.Errorf("%s calls: uncoded %q, endless %q", source, uncoded, endless)
			}
			if err := runnerCallHours(e.ctx, e.app); err != nil {
				t.Fatal(err)
			}
		}
		// Swap on Live's host cards: readings of one hour in GB of 10, and what the last one says.
		for _, c := range []struct{ platform, level, readings, want string }{
			{"linux", "", "3 3 3", ""}, {"linux", "", "3 3 4", "growing"}, {"linux", "", "4 4 3", ""}, {"linux", "", "8 8 8", ""}, {"linux", "", "9 9 9", "high"},
			{"darwin", "normal", "3 5 9", ""}, {"darwin", "warning", "9 9 9", "high"}, {"linux", "", "3 11 3", ""},
		} {
			var b contract.LiveHostBucket
			first := map[string]float64{}
			for _, reading := range strings.Fields(c.readings) {
				used, err := strconv.ParseFloat(reading, 64)
				if err != nil {
					t.Fatal(err)
				}
				b = contract.LiveHostBucket{}
				recordLiveSwap(&b, liveHostPoint{Host: "h", Platform: &c.platform, MemoryPressureLevel: &c.level, SwapUsed: ptr(used * 1e9), SwapTotal: ptr(10e9)}, first)
			}
			if got := deref(b.SwapPressure); got != c.want {
				t.Errorf("swap %s on %s %s says %q, want %q", c.readings, c.platform, c.level, got, c.want)
			}
		}
		from := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
		end := from.Add(time.Hour)
		h := contract.LiveHostHourly{AsOfMs: end.UnixMilli(), Points: []contract.LiveHostInterval{liveHostInterval(from, end, false)},
			Current: liveHostInterval(end, end, false), Recent15m: liveHostInterval(end.Add(-15*time.Minute), end, false)}
		early, last, late := from.Add(time.Minute).UnixMilli(), end.Add(-time.Minute).UnixMilli(), from.Add(2*time.Minute).UnixMilli()
		points := []liveHostPoint{
			{Stamp: early, Load: ptr(5.0), Cpus: ptr(int64(4)), MemFree: ptr(0.0), MemTotal: ptr(100.0), DiskFree: ptr(10.0), DiskTotal: ptr(100.0)},
			{Stamp: last, Load: ptr(0.0), Cpus: ptr(int64(4)), DiskFree: ptr(20.0)},
		}
		applyLiveHostResources(&h, points)
		p := h.Points[0]
		if p.CpuLoadPct == nil || p.CpuLoadPct.Value != 125 || p.CpuLoadPct.AtMs != early || p.CpuLoadPct.ObservedMinutes != 2 ||
			p.RamUsedPct == nil || p.RamUsedPct.Value != 100 || p.RamUsedPct.ObservedMinutes != 1 ||
			p.DiskFreeBytes == nil || p.DiskFreeBytes.Value != 10 || valueOr(p.DiskTotalBytes) != 100 {
			t.Fatalf("hourly resource peaks or coverage: %s", jsonBytes(p))
		}
		if h.Latest == nil || h.Latest.AtMs != last || h.Latest.RamUsedPct != nil || h.Latest.DiskTotalBytes != nil {
			t.Fatalf("latest heartbeat must keep missing readings: %s", jsonBytes(h.Latest))
		}
		h.Points[0] = liveHostInterval(from, end, false)
		applyLiveHostResources(&h, append(points, liveHostPoint{Stamp: late, DiskFree: ptr(0.0), DiskSource: ptr("invented-volume")}))
		p = h.Points[0]
		if p.DiskFreeBytes == nil || p.DiskFreeBytes.Value != 0 || p.DiskFreeBytes.AtMs != late ||
			p.DiskFreeBytes.ObservedMinutes != 3 || p.DiskTotalBytes != nil || deref(p.DiskSource) != "invented-volume" {
			t.Fatalf("late disk reading must fill its own minute and keep its own provenance: %s", jsonBytes(p))
		}
	})

	// After a restart no finding is in memory. While the span table is behind, nobody judged a silent host, so its Problem
	// stays; one whose rule did run closes.
	t.Run("span table behind", func(t *testing.T) {
		store, writer, findings := spanStore, spanWriter, rulesFindings
		t.Cleanup(func() { spanStore, spanWriter, rulesFindings = store, writer, findings })
		spanStore, spanWriter, rulesFindings = &obs.ClickHouse{URL: "http://127.0.0.1:1"}, &obs.Writer{}, nil // its store is not open
		lifecycleSQL(t, e, "INSERT INTO host(id,host_id,state) VALUES('behind','behind','active')")
		kept := []string{"problem:absence:pass.watch", "problem:execution:x:orphans", "problem:host:behind:silent"}
		for _, cause := range append([]string{"problem:host:gone:silent", "problem:store:x:fill"}, kept...) {
			lifecycleSQL(t, e, "INSERT INTO problem(id,cause,source,text,data,phase,phase_at) VALUES ($1,$2,'rules','Invented','{}','new',now())", newID(), cause)
		}
		lifecycleSQL(t, e, "UPDATE problem SET rule='absence-pass' WHERE cause='problem:absence:pass.watch'")
		// A cause that is gone keeps its Problem for problemQuiet: open, off the coordinator's list and without a bot wake,
		// unless it is critical. Meanwhile no rule for a Problem that nobody acts on counts it: silent (reader watch), counted and
		// down (its bot is not working), critical (the owner is asked) and ownerless (a bot turn). A reading over the limit brings it
		// back to the list, with new time to act on it, once per opening. A watched one stays quiet, unless its repair has ended.
		lifecycleSQL(t, e, "INSERT INTO bot(id,project_id,director,revision) SELECT 'quiet-bot',project_id,director,1 FROM bot WHERE id='outcome-bot'")
		lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
			VALUES ('quiet-bot',1,'Invented','','pm','','','','',false,'{}')`)
		lifecycleSQL(t, e, "INSERT INTO problem(id,cause,source,text,data) VALUES ($1,'duty:quiet-bot:down','watchdog','Invented','{}')", newID()) // its health is read
		defer lifecycleSQL(t, e, "UPDATE problem SET state='closed',closed_at=now(),close_reason='fixed' WHERE cause='duty:quiet-bot:down'")
		var fill string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id FROM problem WHERE cause='problem:store:x:fill'").Scan(&fill); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, "UPDATE task SET state='in_progress' WHERE id=(SELECT entity_id FROM entity_code WHERE code='T-INV-1')")
		for _, step := range []struct{ name, change, want string }{
			{"gone", "UPDATE problem SET owner_bot_id='quiet-bot',wake_reason='new',opened_at=now()-interval '1 year',phase_at=now()-interval '1 year' WHERE id=$1", "open=true listed=false woken=false due=[]"},
			{"gone and critical", "UPDATE problem SET severity='critical' WHERE id=$1", "open=true listed=false woken=true due=[]"},
			{"gone, critical and without a bot", "UPDATE problem SET owner_bot_id=NULL WHERE id=$1", "open=true listed=false woken=false due=[]"},
			{"back", "UPDATE problem SET severity='normal',owner_bot_id='quiet-bot' WHERE id=$1", "open=true listed=true woken=true due=[counted]"},
			{"back again", "UPDATE problem SET misses=2,data=jsonb_set(data,'{readerMovedAt}',to_jsonb(now()-interval '1 hour')) WHERE id=$1", "open=true listed=true woken=true due=[silent counted down]"},
			{"back, watched on a finding", "UPDATE problem SET misses=2,phase='watching',wake_reason=NULL WHERE id=$1", "open=true listed=false woken=false due=[counted]"},
			{"back, watched on a repair under way", "UPDATE problem SET misses=2,work='T-INV-1' WHERE id=$1", "open=true listed=false woken=false due=[counted]"},
			{"back, watched on a repair that ended", "UPDATE problem SET misses=2,work='T-INV-2' WHERE id=$1", "open=true listed=true woken=true due=[counted]"},
			{"not acted on", "UPDATE problem SET severity='critical',phase_at=now()-interval '1 year',data=data-'readerMovedAt' WHERE id=$1", "open=true listed=true woken=true due=[silent counted down critical]"},
			{"not acted on and without a bot", "UPDATE problem SET owner_bot_id=NULL WHERE id=$1", "open=true listed=true woken=false due=[critical ownerless]"},
			{"gone for 30 minutes", "UPDATE problem SET severity='normal',opened_at=now(),seen_at=now()-interval '30 minutes' WHERE source='rules' AND $1::text<>''", "open=false listed=false woken=false due=[]"},
		} {
			lifecycleSQL(t, e, step.change, fill)
			for range problemCleanRuns {
				if !strings.HasPrefix(step.name, "gone") {
					break
				}
				if err := rulesPass(e.ctx, e.app); err == nil {
					t.Fatal("the span rules ran")
				}
			}
			var open, listed, woken bool
			due := []string{}
			if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
				now := time.Now()
				limit := tstz(now.Add(-dutyNewMinutes * time.Minute))
				if strings.HasPrefix(step.name, "back") { // every other cause is unknown
					if err := problemsSyncObserved(q, "rules", []Problem{{Cause: "problem:store:x:fill", Text: "Invented"}},
						func(db.ProblemsOpenOfSourceRow) (*Problem, bool, error) { return nil, true, nil }); err != nil {
						return err
					}
				}
				readers, err := q.db().ProblemsBotAddressees(q.ctx())
				if err != nil {
					return err
				}
				if slices.ContainsFunc(readers, func(p db.ProblemsBotAddresseesRow) bool {
					return p.ID == fill && p.Phase == "new" && p.ReaderSince.Time.Before(limit.Time)
				}) {
					due = append(due, "silent")
				}
				bots, err := q.db().ProblemDutyHealth(q.ctx())
				if err != nil {
					return err
				}
				for _, b := range bots {
					if b.ID == "quiet-bot" && b.Waiting > 0 {
						due = append(due, "counted")
					}
					if b.ID == "quiet-bot" && b.OldestNew.Valid && b.OldestNew.Time.Before(limit.Time) {
						due = append(due, "down")
					}
				}
				critical, err := q.db().ProblemsCriticalDue(q.ctx(), limit)
				if err != nil {
					return err
				}
				if slices.ContainsFunc(critical, func(p db.Problem) bool { return p.ID == fill }) {
					due = append(due, "critical")
				}
				ownerless, err := q.db().ProblemsOwnerDue(q.ctx(), db.ProblemsOwnerDueParams{Before: limit, Started: tstz(now.AddDate(-2, 0, 0))}) // the oldest first
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				if ownerless.ID == fill {
					due = append(due, "ownerless")
				}
				woken, err = q.db().ProblemsWakePending(q.ctx(), db.ProblemsWakePendingParams{Bot: "quiet-bot", BatchAt: tstz(now)})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state='open',problem_waiting_since(jsonb_populate_record(p,'{"held_at":"2026-01-01T00:00:00Z","held_by":"fleet"}')) IS NOT NULL
				FROM problem p WHERE id=$1`, fill).Scan(&open, &listed); err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprintf("open=%t listed=%t woken=%t due=%v", open, listed, woken, due); got != step.want {
				t.Errorf("%s: %s, want %s", step.name, got, step.want)
			}
		}
		var open []string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT array_agg(cause ORDER BY cause) FROM problem WHERE state='open' AND source='rules'
			AND (cause LIKE 'problem:host:%:silent' OR cause LIKE 'problem:absence:%' OR cause LIKE '%:orphans' OR cause='problem:store:x:fill')`).Scan(&open); err != nil || !slices.Equal(open, kept) {
			t.Fatalf("open %v, %v; want %v", open, err, kept)
		}
		// The slowness card, and only it, says what the database does, also while its own rule cannot run: during a rise the
		// rise, and after it the present and that rise as a past one, also beside a later smaller one.
		meter, waits := e.app.store.meter, "\n\nWaiting: no wait of 5 minutes or longer is recorded."
		defer func() { meter.rises, meter.risesDays, meter.risesAt = nil, 0, time.Time{} }()
		card := func(name, want string) (slow string) {
			t.Helper()
			var texts string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT max(text) FILTER (WHERE rule='absence-pass'),string_agg(text,'|') FROM problem WHERE state='open' AND source='rules'").Scan(&slow, &texts); err != nil ||
				!strings.HasPrefix(slow, "Invented"+databaseMark+want) || !strings.Contains(slow, waits) || strings.Count(texts, databaseMark) != 1 {
				t.Errorf("slowness card, %s: %q of %q, %v", name, slow, texts, err)
			}
			return slow
		}
		if text := card("nothing read", "Which statements took more time than usual is unknown: "); strings.Contains(text, pastRiseMark) {
			t.Errorf("a rise that nobody saw: %q", text)
		}
		rise := func(name string, total time.Duration) []statementRise {
			return []statementRise{{Statement: name, Operation: "pass.invented", Total: total, Metered: 10 * time.Minute, OverDays: &total, Rose: true}}
		}
		const past = pastRiseMark + databaseHead
		big := databaseRose + "54s of each minute:\nInventedSlow took 54 s of each minute"
		for _, step := range []struct {
			name  string
			rises []statementRise
			past  bool
		}{{"rise", rise("InventedSlow", 9*time.Minute), false}, {"after it", nil, true}, {"a smaller rise", rise("InventedNoise", 14*time.Second), true}} {
			meter.rises, meter.risesDays, meter.risesAt = step.rises, 2, time.Now()
			if err := rulesPass(e.ctx, e.app); err == nil {
				t.Fatal("the span rules ran")
			}
			text := card(step.name, databaseHead)
			if strings.Contains(text, waits+"\n\n"+past) != step.past || strings.Count(text, big) != 1 || strings.Contains(text, "InventedNoise") != (step.name == "a smaller rise") {
				t.Errorf("slowness card, %s: %q", step.name, text)
			}
		}
		// The batch takes the text of the card with the largest rise, not of one that opened later.
		lifecycleSQL(t, e, "INSERT INTO problem(id,cause,source,text,data,phase,phase_at) VALUES ('slow-later','problem:invented:slow-later','rules',$1,'{}','new',now())", "Later"+databaseMark+strings.Repeat("Invented ", 200))
		lifecycleSQL(t, e, "UPDATE problem SET owner_bot_id='outcome-bot',wake_reason='new' WHERE id='slow-later' OR cause='problem:absence:pass.watch'")
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			lines, _, _, err := wakeBatch(q, "outcome-bot", time.Now())
			if text := strings.Join(lines, "\n"); strings.Count(text, past) != 1 || strings.Count(text, big) != 1 {
				t.Errorf("the batch after a smaller rise: %q", text)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, "DELETE FROM problem WHERE id='slow-later'")
		lifecycleSQL(t, e, "UPDATE problem SET owner_bot_id=NULL,wake_reason=NULL WHERE cause='problem:absence:pass.watch'")

		// A stuck pipeline run and its step are one signal. Its Problem tells the present and its opening value, a new number
		// asks for nobody, and "nothing to do" records what the rule still measured.
		const cause = "problem:execution:idle:stuck"
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,started_at,parent_execution_id) VALUES
			('idle','pipeline_run','running','confirmed',now()-interval '69 minutes',NULL),('idle:step:0','pipeline_step','running','confirmed',now()-interval '69 minutes','idle'),
			('reviewer','agent_run','running','confirmed',now()-interval '69 minutes','idle')`)
		pass := func(want string) (id string, change int64) {
			t.Helper()
			if err := rulesPass(e.ctx, e.app); err == nil {
				t.Fatal("the span rules ran")
			}
			var texts string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(string_agg(text,' | '),''),coalesce(max(id),''),(SELECT coalesce(max(seq),0) FROM change WHERE kind='problem')
				FROM problem WHERE state='open' AND cause LIKE 'problem:execution:idle%'`).Scan(&texts, &id, &change); err != nil || texts != want {
				t.Fatalf("stuck Problems %q, %v; want %q", texts, err, want)
			}
			return id, change
		}
		_, before := pass("Execution idle has shown no activity for 69 minutes.")
		var own bool // a run under a stuck run is work of its own
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT EXISTS(SELECT 1 FROM problem WHERE state='open' AND cause='problem:execution:reviewer:stuck')").Scan(&own); err != nil || !own {
			t.Errorf("the stuck reviewer has no Problem: %v", err)
		}
		lifecycleSQL(t, e, "UPDATE execution SET started_at=started_at-interval '1 hour' WHERE id LIKE 'idle%'")
		now := "Execution idle has shown no activity for 129 minutes. At opening: 69 minutes. Now: 129 minutes."
		id, after := pass(now)
		if after != before {
			t.Errorf("a new number was announced: change %d after %d", after, before)
		}
		// While the rule still measures it, "nothing to do" is saved and the Problem stays open, with no new holder and no wake.
		// Not after a watch that ended with new events. Once it is clearing, the same call closes it.
		nothing := func(change string) (int, map[string]any) {
			t.Helper()
			lifecycleSQL(t, e, "UPDATE problem SET "+change+" WHERE id=$1", id)
			return e.callJSON(t, "POST", "/api/ops/problem_update", doc{"id": id, "close": "nothing-to-do", "note": "False"}, e.ownerHeaders())
		}
		if code, reply := nothing("watch_noisy_at=now()"); code != 409 {
			t.Errorf("after a noisy watch: %d %v", code, reply)
		}
		nothing("watch_noisy_at=NULL,wake_reason=NULL")
		code, reply := nothing("misses=0") // a second finding has its own history row
		said, _ := reply["stillOpen"].(string)
		var saved bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.state='open' AND p.phase='watching' AND p.note='False' AND p.held_at IS NULL AND p.wake_reason IS NULL AND 2=(
			SELECT count(*) FROM audit_log a WHERE a.target='problem:P-' || p.seq AND a.field='phase' AND a.value='"watching"' AND a.payload->>'reason'='False') FROM problem p WHERE p.id=$1`, id).Scan(&saved); err != nil || code != 200 || !saved || !strings.HasPrefix(said, "The rule still measures this, last at ") {
			t.Errorf("closed too early: %d %v, saved=%t, %v", code, reply, saved, err)
		}
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error { // it gets worse while it is watched
			return q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{ID: id, Severity: ptr("critical")})
		}); err != nil {
			t.Fatal(err)
		}
		var worse string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT concat_ws(' ',severity,phase,wake_reason) FROM problem WHERE id=$1", id).Scan(&worse); err != nil || worse != "critical new severity-regressed" {
			t.Errorf("a watched Problem that became critical: %q, %v", worse, err)
		}
		if code, reply := nothing("severity='normal',misses=2"); code != 200 || reply["stillOpen"] != nil {
			t.Fatal(code, reply)
		}
		var note, reason string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.note,a.payload->>'reason' FROM problem p JOIN audit_log a ON a.target='problem:P-' || p.seq AND a.field='close'
			WHERE p.cause=$1`, cause).Scan(&note, &reason); err != nil || note != reason || !strings.HasPrefix(note, "False\nSignal at close, read ") || !strings.HasSuffix(note, " UTC: "+now) {
			t.Errorf("closed with %q and %q, %v", note, reason, err)
		}
		pass("Execution idle has shown no activity for 129 minutes.") // it returns with an opening value of its own
		lifecycleSQL(t, e, "DELETE FROM execution WHERE id LIKE 'idle%' OR id='reviewer'")

		// A run with a Problem of its own never becomes usual: the rule names to the span table when each was open, also after
		// it has closed (23 December 2026: a pass hung for 7 minutes, and the next hang would have shown after 7).
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,rule,text,data,phase,phase_at) VALUES ('hung','problem:absence:pass.hung','rules','absence-pass','Invented','{}','new',now())`)
		for field, minutes := range map[string]int{"open": 60, "close": 50} {
			lifecycleSQL(t, e, `INSERT INTO audit_log(id,seq,actor,target,field,at) SELECT $1,(SELECT max(seq) FROM audit_log)+100-$3::int,'fleet','problem:P-' || seq,$2,now()-make_interval(mins=>$3::int) FROM problem WHERE id='hung'`, newID(), field, minutes)
		}
		history := &passHistory{usual: map[string]float64{}}
		if _, _, err := stateRules(e.ctx, e.app, map[string]bool{}, history); err != nil {
			t.Fatal(err)
		}
		if i := slices.Index(history.passes, "pass.hung"); i < 0 || slices.Contains(history.passes[i+1:], "pass.hung") {
			t.Errorf("openings of the hung pass: %v", history.passes)
		} else if from, to := history.opened[i], history.closed[i]; len(from) != 16 || len(to) != 16 || to <= from {
			t.Errorf("the hung pass had a Problem from %s to %s", from, to)
		}
	})

	// A person finished the change of a refused review outside Fleet; it is merged and installed at a head that Fleet neither
	// published nor reviewed. The waiting list must offer what a person can apply to its recovery Problem, and it applies.
	t.Run("finished outside", func(t *testing.T) {
		const project, host, repo, branch = "outside", "gitlab.ufobe.com", "gradus/cyprusbz", "fleet/outside"
		const url = "https://" + host + "/" + repo + "/-/merge_requests/7"
		settings := doc{"id": project, "name": "Invented", "contextFiles": []string{"rules.md"}, "integration": doc{"mode": "pr", "autoAccept": true},
			"repos": []doc{{"id": "main", "remote": "git@" + host + ":" + repo + ".git", "forge": "gitlab", "defaultBranch": "main"}}}
		content := doc{"contextFiles": []doc{{"path": "rules.md", "text": "Invented"}}, "settings": settings}
		if code, reply := e.callJSON(t, "POST", "/api/ops/project_create", doc{"id": project, "requestId": project, "content": content}, e.ownerHeaders()); code != 200 {
			t.Fatal(code, reply)
		}
		duty := recoveryBot(t, project)
		tasks := map[string]string{}
		refused, head, merge := strings.Repeat("d", 40), strings.Repeat("e", 40), strings.Repeat("f", 40)
		const retry, complete = "problem_recover retry", "problem_recover complete_with_gap"
		at := func(minutes int) time.Time {
			return now.Add(time.Duration(minutes-180) * time.Minute).Truncate(time.Second)
		}
		for _, c := range []struct {
			name, change string // SQL before the read; $1 is the task
			later        string // SQL after it
			failed       bool   // the live check failed; otherwise it found no evidence
			options      []string
			answer       string
			state        string
		}{
			{name: "no evidence", options: []string{retry, complete}, answer: complete, state: "completed"},
			{name: "no check, incomplete report, expired recovery lease", options: []string{retry}, change: `WITH plain AS (UPDATE task SET completion_requirements='{"visualImpact":"nonvisual"}',state_at=now()-interval '1 day' WHERE id=$1)
				UPDATE task_delivery_result SET verification_key='' WHERE task_id=$1`},
			{name: "failed check", failed: true, options: []string{retry}, answer: retry},
			{name: "not merged", options: nil, change: `UPDATE task_delivery_result SET proof=proof || '{"stage":"pr_ci","mergedAt":"","deliveredAt":"","delivered":false}' WHERE task_id=$1`},
			{name: "another change is the result", options: []string{retry}, change: `UPDATE task SET result_destination='https://gitlab.ufobe.com/gradus/cyprusbz/-/merge_requests/8' WHERE id=$1`,
				later: `UPDATE task SET result_destination='` + url + `' WHERE id=$1`, answer: complete, state: "completed"},
			{name: "replan question withdrawn, not answered", options: []string{retry}, change: `UPDATE question SET state='withdrawn',answer=NULL,answered_by=NULL,answered_at=NULL WHERE task_id=$1`},
		} {
			task, sid, writer, verifier, problem := newID(), newID(), newID(), newID(), newID()
			pr := deliveryMergedPR{Number: 7, Repo: repo, URL: url, Branch: branch, HeadSHA: head, MergeSHA: merge, Stage: "installed", Delivered: true,
				MergedAt: at(60).Format(time.RFC3339), DeliveredAt: at(70).Format(time.RFC3339), GitLab: &gitLabInstallation{Policy: "p", Pipeline: 7}}
			lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,wait_reason,directed_by,result_destination,completion_requirements)
				VALUES($1,$2,$1,'waiting','awaiting recovery',$3,$4,'{"visualImpact":"nonvisual","liveCheck":"Open the page"}')`, task, project, testOwnerEmail, url)
			lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", sid, task, project, testOwnerEmail)
			key := deliveryCheckKey(task, "Open the page", pr)
			report := doc{"outcome": "failed", "summary": "Invented", "liveCheck": key}
			if !c.failed {
				report["liveCheckGap"] = "missing_fixture"
			}
			for _, run := range []struct {
				id       string
				from, to int
				data     doc
			}{{writer, 0, 20, doc{}}, {verifier, 80, 90, doc{"report": report}}} {
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at,ended_at,data)
					VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6,$7,$8::text::jsonb)`, run.id, task, sid, project, testOwnerEmail, at(run.from), at(run.to), string(jsonBytes(run.data)))
			}
			for _, a := range []struct {
				target, field string
				minute        int
				value         any
			}{
				{"publishing:" + repo, "publish_draft", 10, doc{"provider": "gitlab", "host": host, "repo": repo, "number": 7, "branch": branch, "headSha": refused, "url": url, "state": "OPEN", "sourceExecutionId": writer}},
				{"task:" + task, "review-not-converging", 30, doc{"action": "replan_pending", "requestedHead": refused, "writerExecutionId": writer, "writerSessionId": sid}},
				{"task:" + task, "review-replan-finish-outside", 40, doc{}},
			} {
				lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,project_id,at,value) VALUES($1,'invented',$2,$3,$4,$5,$6::text::jsonb)",
					newID(), a.target, a.field, project, at(a.minute), string(jsonBytes(a.value)))
			}
			lifecycleSQL(t, e, "INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3::text::jsonb,$4)", task, project,
				string(jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: true})), key)
			lifecycleSQL(t, e, "INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline) VALUES($1,$2,$3,$4,$5)", key, task, project, verifier, at(95))
			if c.name == "no evidence" {
				lifecycleSQL(t, e, "UPDATE execution SET state='running',ended_at=NULL,data=data-'report' WHERE id=$1", verifier)
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					q.agent = "execution:" + verifier
					gap := contract.LiveCheckGapMissingFixture
					got, err := workerDone(q, &contract.WorkerDoneRequest{ExecutionId: verifier, Outcome: jsonBytes("failed"),
						Summary: jsonBytes("The event has not occurred."), LiveCheck: &key, LiveCheckGap: &gap})
					if err == nil && got.Action != "accepted" {
						return fmt.Errorf("worker_done refused: %s", deref(got.Reason))
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				lifecycleSQL(t, e, "UPDATE execution SET state='failed',ended_at=$2 WHERE id=$1", verifier, at(90))
			}

			lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,asked_by,asked_at,state,answer,answered_by,answered_at,data)
				VALUES($1,'operator_decision',$2,$3,'Invented','fleet',$5,'answered',$6,$4,$5,'{"reviewConvergence":{}}')`, newID(), project, task, testOwnerEmail, at(40), "Keep the full outcome; finish outside Fleet")
			if c.change != "" {
				lifecycleSQL(t, e, c.change, task)
			}
			lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,phase,phase_at) VALUES ($1,$2,'task-recovery',$3,'Invented',$4,'new',now())`,
				problem, taskRecoveryCause(task, "delivery"), project, jsonBytes(doc{"taskId": task, "executionId": verifier}))
			options := func() []string {
				t.Helper()
				code, reply := e.callJSON(t, "POST", "/api/ops/problems_list", doc{"waiting": true, "projectId": project}, e.ownerHeaders())
				var list contract.ProblemsListReply
				if err := json.Unmarshal(jsonBytes(reply), &list); code != 200 || err != nil {
					t.Fatal(c.name, code, reply, err)
				}
				for _, row := range list.Problems {
					if row.Id == problem {
						return slices.DeleteFunc(row.Waiting.Actions, func(a string) bool { return !strings.HasPrefix(a, "problem_recover ") })
					}
				}
				t.Fatal(c.name, "the Problem is not on the list")
				return nil
			}
			// Neither the ended check window nor the expired recovery lease completes the unproven task: that takes a decision.
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				if _, _, err := decideTaskAction(q, now, db.TaskWake{SourceID: task}); err != nil {
					return err
				}
				left, err := taskLoad(q, task)
				if err == nil && left.State != db.TaskStateWaiting {
					err = fmt.Errorf("a wake moved the task to %s", left.State)
				}
				return err
			}); err != nil {
				t.Errorf("%s: %v", c.name, err)
				continue
			}
			// One problem_get checks four actions against the same task, project, run and delivery: each is read once.
			// It sent about 150 statements when every action read them again (T-FLT-1392).
			if c.name == "no evidence" {
				counted := &countedTx{}
				var got contract.ProblemGetReply
				if err := e.app.store.Read(e.ctx, scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail)), func(q *Request) (err error) {
					st, _ := txLockStates.Load(q.tx)
					counted.Tx = q.tx
					txLockStates.Store(counted, st)
					defer txLockStates.Delete(counted)
					q.tx = counted
					defer func() { q.tx = counted.Tx }()
					got, err = problemGetOp(q, &contract.ProblemGetRequest{Id: &problem})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if got.Recovery == nil || len(got.Recovery.Actions) != 4 || counted.statements > 70 {
					t.Errorf("problem_get sent %d statements, want at most 70 for 4 actions: %s", counted.statements, jsonBytes(got.Recovery))
				}
			}
			if got := options(); !slices.Equal(got, c.options) {
				t.Errorf("%s: actions %q, want %q", c.name, got, c.options)
				continue
			}
			if c.later != "" { // another action becomes possible
				lifecycleSQL(t, e, c.later, task)
				if got := options(); !slices.Equal(got, []string{retry, complete}) {
					t.Errorf("%s: later actions %q", c.name, got)
				}
			}
			if c.answer == "" {
				continue
			}
			body := doc{"id": problem, "action": strings.TrimPrefix(c.answer, "problem_recover "), "reason": "Invented"}
			code, reply := 200, doc{}
			if c.name == "no evidence" {
				lifecycleSQL(t, e, "UPDATE problem SET owner_bot_id=$2 WHERE id=$1", problem, project+"-recovery-duty")
				undo := errors.New("restore waiting fixture")
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					q.agent, q.person = duty.agent, duty.person
					if err := exec(q, `UPDATE task SET state='failed',wait_reason=NULL,
						completion_requirements=completion_requirements || '{"artifacts":["required.md"]}' WHERE id=$1`, task); err != nil {
						return err
					}
					_, err := problemRecoverOp(q, &contract.ProblemRecoverRequest{Id: problem, Action: "complete_with_gap", Reason: "Invented"})
					var refused *HTTPError
					left, readErr := taskLoad(q, task)
					if readErr != nil {
						return readErr
					}
					if !errors.As(err, &refused) || refused.Code != 409 || !strings.Contains(refused.Msg, "required.md") || left.State != db.TaskStateFailed {
						t.Errorf("historical result missing required.md: task %s, recovery %v", left.State, err)
					} else {
						t.Log("Historical event exception refused because required.md is missing")
					}
					run, err := getExecution(q, writer)
					if err != nil {
						return err
					}
					run.Report = &contract.WorkerReport{Outcome: "succeeded", Summary: ptr("Invented implementation")}
					if err := executionPut(q, &run); err != nil {
						return err
					}
					file := newID()
					content := []byte("Invented required original")
					if err := q.db().ArtInsertStored(q.ctx(), db.ArtInsertStoredParams{ID: file, ProjectID: ptr(project),
						Scope: "prod", ContentHash: sha256hex(content), Size: int64(len(content)), MediaType: "text/plain",
						Name: "required.md", ExecutionID: &writer, TaskID: &task}); err != nil {
						return err
					}
					target := "task:" + task
					if err := audit(q, target, "result_reopened", nil, deliveredTaskResult{ExecutionID: writer},
						auditExtra{ProjectID: ptr(project), Transition: "reopened_in_person"}); err != nil {
						return err
					}
					if err := exec(q, "UPDATE audit_log SET at=$2 WHERE target=$1 AND field='result_reopened'", target, at(50)); err != nil {
						return err
					}
					_, err = problemRecoverOp(q, &contract.ProblemRecoverRequest{Id: problem, Action: "complete_with_gap", Reason: "Invented"})
					left, readErr = taskLoad(q, task)
					if readErr != nil {
						return readErr
					}
					if !errors.As(err, &refused) || refused.Code != 409 || !strings.Contains(refused.Msg, "previously rejected") ||
						left.State != db.TaskStateFailed || slices.Contains(left.AcceptedArtifactIds, file) {
						t.Errorf("historical result with a rejected original: task %s, artifact accepted %t, recovery %v",
							left.State, slices.Contains(left.AcceptedArtifactIds, file), err)
					} else {
						t.Log("Historical event exception refused the rejected implementation and original")
					}
					return undo
				}); !errors.Is(err, undo) {
					t.Fatal(err)
				}
				if _, err := e.app.runOp(duty, "problem_recover", jsonBytes(body), nil); err != nil {
					t.Errorf("duty closes an event that has not happened: %v", err)
				}
			} else {
				code, reply = e.callJSON(t, "POST", "/api/ops/problem_recover", body, e.ownerHeaders())
			}
			if c.answer == complete { // the check saw no event: the reason is enough, and the closed task shows it
				var shown bool
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(acceptance_evidence->'checked' ? 'not seen live: Invented',false) FROM task WHERE id=$1", task).Scan(&shown); err != nil || !shown {
					t.Errorf("%s: the closed task does not say what was not seen live: %v", c.name, err)
				} else if c.name == "no evidence" {
					t.Log("Duty closure recorded acceptanceEvidence.checked = not seen live: Invented")
				}
			}
			var state, problemState string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT t.state,p.state FROM task t,problem p WHERE t.id=$1 AND p.id=$2", task, problem).Scan(&state, &problemState); err != nil {
				t.Fatal(c.name, err)
			}
			if code != 200 || problemState != "closed" || c.state != "" && state != c.state || c.state == "" && state == "completed" {
				t.Errorf("%s: answer %d %v, task %s, Problem %s", c.name, code, reply["message"], state, problemState)
			}
			tasks[c.name] = task
		}
		// A deploy setting changed later: the accepted task keeps the installation it closed on, an open one needs new evidence.
		shown := func(name string) string {
			t.Helper()
			_, reply := e.callJSON(t, "POST", "/api/ops/task_get", doc{"taskId": tasks[name]}, e.ownerHeaders())
			outcome, _ := reply["outcome"].(map[string]any)
			return fmt.Sprintf("%v %v %v", outcome["state"], outcome["delivery"], outcome["proof"])
		}
		closed := shown("no evidence")
		if open := shown("failed check"); !strings.HasPrefix(closed, "delivered installed ") || !strings.Contains(open, " installed ") {
			t.Errorf("before the setting: closed %q, open %q", closed, open)
		}
		settings["delivery"] = doc{"gitlab": doc{"deployJobs": []string{"deploy"}, "healthUrl": "https://example.test/health"}}
		e.opInto(t, "project_update", doc{"projectId": project, "requestId": newID(), "baseRevision": 1, "content": doc{"settings": settings}}, e.ownerHeaders(), &doc{})
		var detail doc
		e.opInto(t, "project_context", doc{"projectId": project}, e.ownerHeaders(), &detail)
		if !sameJSON(recOf(detail["content"])["contextFiles"], jsonBytes(content["contextFiles"])) {
			t.Fatal("settings-only update did not preserve the stored context files")
		}
		if after, open := shown("no evidence"), shown("failed check"); after != closed || !strings.Contains(open, " merged ") {
			t.Errorf("after the setting: closed %q, want %q; open %q, want merged", after, closed, open)
		}
	})

	t.Run("daily prices", func(t *testing.T) {
		// The price tables of the providers' pages, read on 24 December 2026 (testdata/prices).
		readAt := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		pages := map[string]string{}
		for _, name := range []string{"openai", "anthropic", "gemini"} {
			raw, err := os.ReadFile("testdata/prices/" + name + ".md")
			if err != nil {
				t.Fatal(err)
			}
			pages[name] = string(raw)
		}
		page := func(input string) string {
			return strings.Replace(pages["openai"], "| gpt-6.1-sol | $2.00 |", "| gpt-6.1-sol | "+input+" |", 1)
		}
		gone := strings.Replace(pages["openai"], "| gpt-6-luna |", "| x-luna |", 1)
		// Fleet does not know that -low is only the effort: gemini-4-neon-low has no price. A dated ID has that of its undated name.
		for _, model := range []string{"gemini-4-neon-low", "gpt-6.1-sol", "gpt-6-luna", "gpt-5.4-nano-2026-03-17", "claude-haiku-4-5-20251001"} {
			lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,model,started_at) VALUES($1,'agent_run','succeeded',$2,now())", newID(), model)
		}
		since := fmt.Sprint(readAt.Add(2 * time.Minute).UnixMilli()) // when the third run first saw the change
		for i, c := range []struct {
			name, page string
			saved      int64    // entries this run adds
			says       []string // in the OpenAI Problem; nil: there is none
			not        string
		}{
			{"new prices", page("$2.00"), 181 + 74 + 49, nil, ""},
			{"rounding noise", page("$2.0000000000001"), 0, nil, ""},
			{"a change, and the row of a priced model is gone", strings.Replace(gone, "| gpt-6.1-sol | $2.00 |", "| gpt-6.1-sol | $2.10 |", 1), 0, []string{"gpt-6.1-sol input_tokens: saved 0.000002 USD, page 0.0000021 USD, effectiveFrom " + since, "price_add"}, "gpt-6-luna"},
			{"the row is back", page("$2.10"), 0, []string{"gpt-6.1-sol input_tokens: saved 0.000002 USD, page 0.0000021 USD, effectiveFrom " + since}, "exact"},
			{"snoozed, the same list", page("$2.10"), 0, []string{"saved 0.000002 USD, page 0.0000021 USD, effectiveFrom " + since}, ""},
			{"zero", page("$0"), 0, []string{"saved 0.000002 USD, page 0 USD"}, "0.0000021"},
			{"the saved price", page("$2.00"), 0, nil, ""},
			{"another format", strings.ReplaceAll(pages["openai"], "$", "USD "), 0, []string{"No rate could be read"}, ""},
		} {
			count := func() (entries int64, quiet bool, problems map[string]string) {
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM price_entry WHERE created_by='fleet'),
					EXISTS (SELECT 1 FROM problem WHERE cause='problem:prices:openai' AND phase='snoozed'),
					(SELECT coalesce(jsonb_object_agg(cause, text),'{}') FROM problem WHERE cause LIKE 'problem:prices:%' AND closed_at IS NULL)`).Scan(&entries, &quiet, &problems); err != nil {
					t.Fatal(err)
				}
				return entries, quiet, problems
			}
			before, _, _ := count()
			if strings.HasPrefix(c.name, "snoozed") {
				lifecycleSQL(t, e, "UPDATE problem SET phase='snoozed',snoozed_until=now()+interval '1 day' WHERE cause='problem:prices:openai'")
			}
			if err := pricePass(e.ctx, e.app, func(_ context.Context, url string) (string, error) {
				if strings.Contains(url, "openai") {
					return c.page, nil
				} else if strings.Contains(url, "aistudio") {
					return pages["gemini"], nil
				} else if i == 0 {
					return pages["anthropic"], nil
				}
				return "", fmt.Errorf("invented")
			}, func() time.Time { return readAt.Add(time.Duration(i) * time.Minute) }); err != nil {
				t.Fatal(c.name, err)
			}
			after, quiet, problems := count()
			if quiet != strings.HasPrefix(c.name, "snoozed") { // a new difference, here the zero, ends it
				t.Errorf("%s: snoozed %v", c.name, quiet)
			}
			if after-before != c.saved {
				t.Errorf("%s: %d entries, want %d", c.name, after-before, c.saved)
			}
			if i > 0 && !strings.Contains(problems["problem:prices:anthropic"], "invented") {
				t.Errorf("%s: an unreadable page: %v", c.name, problems)
			}
			text, open := problems["problem:prices:openai"]
			if open != (c.says != nil) || c.not != "" && strings.Contains(text, c.not) || slices.ContainsFunc(c.says, func(s string) bool { return !strings.Contains(text, s) }) {
				t.Errorf("%s: the OpenAI Problem says %q, want %q", c.name, text, c.says)
			}
		}
		// Dollars per million tokens. Usage does not record the kind of a token: the lowest rate is the price, another one has its prefix.
		for _, c := range []struct {
			rate string
			want float64
		}{
			{"gpt-6.1-sol cache_write_tokens", 2.5}, {"gpt-6.1-sol 12h_cache_write_tokens", 5}, {"gpt-6.1-sol long_output_tokens", 15}, {"gpt-6.1-sol 12h_long_cache_write_tokens", 10}, {"gpt-5.5 input_tokens", 5},
			{"gpt-5.5 long_cache_read_tokens", 1}, {"gpt-5.4-nano input_tokens", 0.2}, {"gpt-image-2 input_tokens", 5}, {"gpt-image-2 image_input_tokens", 8}, {"gpt-image-2 output_tokens", 30},
			{"claude-haiku-4-5-20251001 cache_write_tokens", 2}, {"claude-haiku-5-5 input_tokens", 0.1}, {"claude-haiku-5-5 long_output_tokens", 2.5}, {"claude-opus-5-5 5m_cache_write_tokens", 5}, {"claude-opus-5-5 cache_write_tokens", 8}, {"claude-sonnet-5 output_tokens", 10},
			{"gemini-3.1-flash-lite input_tokens", 0.25}, {"gemini-3.1-flash-lite audio_input_tokens", 0.5}, {"gemini-3.1-pro-preview-customtools long_output_tokens", 18},
			{"gemini-3.1-flash-image output_tokens", 3}, {"gemini-3.1-flash-image image_output_tokens", 60}, {"gemini-robotics-er-2-preview cache_read_tokens", 0.1}, {"gemini-3.8-flash-tts output_tokens", 9},
		} {
			var got float64
			subject, unit, _ := strings.Cut(c.rate, " ")
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(sum(price*1000000),0)::float8 FROM fleet_price($1,$2,'2026-01-01')", subject, unit).Scan(&got); err != nil || got != c.want {
				t.Errorf("%s: %v, want %v (%v)", c.rate, got, c.want, err)
			}
		}
		// The harness keeps a cache write for an hour; a call of the API for 5 minutes, unless it asked for more, which is not recorded.
		for kind, want := range map[string]string{"agent_run": "8 0", "tool_run": "5 1"} {
			var got string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT round(sum(amount))::text || ' ' || sum(unpriced) FROM fleet_spend_items($1, true, false, false, NULL, NULL, NULL, NULL, NULL, false,
				'claude-opus-5-5', now(), NULL, NULL, NULL, 1000000, NULL)`, kind).Scan(&got); err != nil || got != want {
				t.Errorf("a cache write of %s costs %s, want %s (%v)", kind, got, want, err)
			}
		}
		// A call whose reply names the kinds: each has its rate, thinking is text. In millionths of a dollar.
		lifecycleSQL(t, e, `INSERT INTO price_entry(id,subject,unit,price,currency,source,observed_at,effective_from)
			SELECT 'omni-'||u,'gemini-omni-1.2-flash',u,p/1000000,'USD','vendor',now(),now() FROM (VALUES ('input_tokens',1.5),('output_tokens',9),('video_output_tokens',12)) v(u,p)`)
		for _, c := range []struct {
			model         string
			input, output int64
			kinds, want   string
		}{
			{"gemini-omni-1.2-flash", 20, 58220, `{"text_input_tokens":20,"video_output_tokens":57920,"text_output_tokens":300}`, "697770 0"},
			{"gemini-3.1-flash-image", 100, 1320, `{"text_input_tokens":100,"image_output_tokens":1120,"text_output_tokens":200}`, "67850 0"},
			{"gemini-3.1-flash-image", 88, 1511, `{"text_input_tokens":88,"image_output_tokens":1120}`, "68417 0"}, // the rest has no kind and is charged at the rate for text and thinking
			{"gemini-3.1-flash-image", 88, 1511, `{"text_input_tokens":88}`, "4577 1"},
		} {
			var got string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT round(sum(amount)*1000000)::text || ' ' || sum(unpriced) FROM fleet_spend_items('tool_run', true, false, false, NULL, NULL, NULL, NULL, NULL, false,
				$1, now(), $2, $3, NULL, NULL, $4)`, c.model, c.input, c.output, c.kinds).Scan(&got); err != nil || got != c.want {
				t.Errorf("%s with %s costs %s, want %s (%v)", c.model, c.kinds, got, c.want, err)
			}
		}
		// A tool priced in tokens is found by its own subject.
		tool := newID()
		lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,started_at) VALUES($1,'tool_run','succeeded',now())", tool)
		lifecycleSQL(t, e, "INSERT INTO execution_totals(execution_id,connection_cost,connection_cost_basis) VALUES($1,'{\"unit\":\"input_tokens\",\"amount\":2}','measured')", tool)
		lifecycleSQL(t, e, "UPDATE execution_spend SET stale=false, conn_subject='priced/tool' WHERE execution_id=$1", tool)
		lifecycleSQL(t, e, "INSERT INTO price_entry(id,subject,unit,price,currency,source,observed_at,effective_from) VALUES('tool-tokens','priced/tool','input_tokens',0.01,'USD','owner',now(),now())")
		var marked bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT stale FROM execution_spend WHERE execution_id=$1", tool).Scan(&marked); err != nil || !marked {
			t.Errorf("a price in tokens leaves the tool's call as it was (%v)", err)
		}
		// A row with a missing cell leaves its model without rates. A rate without a date stands beside the dated ones of each day.
		cut, _ := openAIPrices(strings.Replace(pages["openai"], "| gpt-image-2 | Text | $5.00 | - | $1.25 |", "| gpt-image-2 | Text | $5.00 |", 1), readAt, nil)
		if len(cut) != 181-5 {
			t.Errorf("a row with a missing cell: %d rates", len(cut))
		}
		for _, day := range []string{"2026-12-24", "2027-01-02"} {
			at, _ := time.Parse(time.DateOnly, day)
			got := []string{}
			for _, r := range geminiTokenRates("m", "input_tokens", "$0.50 (text) through December 31, 2026.\n$1.00 (text) starting January 1, 2027.\n$2.00 (audio)", at) {
				got = append(got, fmt.Sprintf("%s %.1f %v", r.Unit, r.Price*1e6, r.EffectiveFrom != nil))
			}
			want := []string{"input_tokens 1.0 true", "audio_input_tokens 2.0 true"}
			if day < "2027" {
				want = []string{"input_tokens 0.5 false", "input_tokens 1.0 true", "audio_input_tokens 2.0 false", "audio_input_tokens 2.0 true"}
			}
			if !slices.Equal(got, want) {
				t.Errorf("dated rates on %s: %v, want %v", day, got, want)
			}
		}
		// The first price of a unit also covers earlier runs. A request above the long-context limit has the higher rate; where
		// that or the kind of token is not recorded, one part stays unpriced: the cost is a lower bound.
		const project = "specq"
		priced := []struct {
			model        string
			input        int64
			requests     []int64 // input tokens of each retained request
			before, cost float64 // before and after repricePass
			unpriced     int64
		}{
			{"gpt-5.4-nano-2026-03-17", 1e6, nil, 0.2, 0.2, 0},
			{"gpt-6.1-sol", 4e5, []int64{3e5, 1e5}, 0.8, 1.4, 0},
			{"gpt-6.1-sol", 4e5, nil, 0.8, 0.8, 1},
			{"gpt-6.1-sol", 2e5, nil, 0.4, 0.4, 0},
			{"claude-haiku-5-5", 15e4, []int64{15e4}, 0.015, 0.075, 0},
			{"gemini-3.1-flash-lite", 1e6, nil, 0.25, 0.25, 1},
			{"gpt-invented", 1e6, nil, 0, 0, 1},
		}
		ids := make([]string, len(priced))
		for i, r := range priced {
			ids[i] = newID()
			lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,model,project_id,started_at,ended_at) VALUES($1,'agent_run','succeeded',$2,$3,now()-interval '2 days',now()-interval '1 day')", ids[i], r.model, project)
			lifecycleSQL(t, e, "INSERT INTO execution_totals(execution_id,project_id,model,tokens_input) VALUES($1,$2,$3,$4)", ids[i], project, r.model, r.input)
			for n, input := range r.requests {
				lifecycleSQL(t, e, `INSERT INTO event(id,delta,execution_id,event_seq,type,at,payload) VALUES($1,false,$2,$3,'usage.observation',now(),
					jsonb_build_object('data',jsonb_build_object('fleetNormalized',jsonb_build_object('lifecycle','usage.observation','nativeUsage',jsonb_build_object('last',jsonb_build_object('input_tokens',$4::bigint))))))`, newID(), ids[i], n, input)
			}
		}
		costs := func(when string, want func(int) (float64, bool)) {
			for i, r := range priced {
				var cost float64
				var unpriced int64
				var queued bool
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (coalesce(cost_value,0)*1e6)::bigint/1e6::float8, cost_unpriced, (SELECT count(*) FROM resource_work w WHERE w.execution_id=s.execution_id)>0 FROM execution_spend s WHERE execution_id=$1`, ids[i]).Scan(&cost, &unpriced, &queued); err != nil {
					t.Fatal(err)
				}
				if wantCost, final := want(i); cost != wantCost || final && (unpriced != r.unpriced || !queued) {
					t.Errorf("%s: %s with %d tokens: %v, %d unpriced, queued %v, want %v, %+v", when, r.model, r.input, cost, unpriced, queued, wantCost, r)
				}
			}
		}
		costs("at first", func(i int) (float64, bool) { return priced[i].before, false })
		lifecycleSQL(t, e, "UPDATE execution_spend SET priced_at=NULL, cost_value=9 WHERE execution_id=ANY($1)", ids) // as before this release
		lifecycleSQL(t, e, "DELETE FROM resource_work WHERE execution_id=ANY($1)", ids)
		if err := repricePass(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		costs("after the pass", func(i int) (float64, bool) { return priced[i].cost, true })
		// The gap beside a known figure says that it is a lower bound; a run without any price says that.
		for i, want := range map[int]string{2: lowerBoundCostReason, len(priced) - 1: unavailableCostReason} {
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				sums, err := summarizeResourceQuery(q, []string{"x"}, []string{"x"}, ids[i:i+1])
				if s := string(jsonBytes(sums["x\x00x"].Cost)); !strings.Contains(s, want) {
					t.Errorf("the gap of %s: %s, want %q", priced[i].model, s, want)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		// A first price and its correction for the same day reach back, a later one does not; the prepared project totals take the same figures.
		for i, sql := range []string{
			`INSERT INTO price_entry(id,subject,unit,price,currency,source,observed_at,effective_from) VALUES('first','gpt-invented','input_tokens',0.000003,'USD','owner',now(),now())`,
			`INSERT INTO price_entry(id,subject,unit,price,currency,source,observed_at,effective_from) VALUES('second','gpt-invented','input_tokens',0.000009,'USD','owner',now(),now()+interval '1 second')`,
			`INSERT INTO price_entry(id,subject,unit,price,currency,source,observed_at,effective_from) SELECT 'corrected',subject,unit,0.000004,'USD','owner',now(),effective_from FROM price_entry WHERE id='first'`,
		} {
			lifecycleSQL(t, e, sql)
			if err := repricePass(e.ctx, e.app); err != nil {
				t.Fatal(err)
			}
			priced[len(priced)-1].cost, priced[len(priced)-1].unpriced = []float64{3, 3, 4}[i], 0
			costs([]string{"a first price", "a second price", "a correction"}[i], func(i int) (float64, bool) { return priced[i].cost, true })
		}
		projectCost := func(id string) (amount string) {
			if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error { return resourceReplaceStep(q, time.Now().Add(time.Minute), &kitClaim{Key: id}) }); err != nil {
				t.Fatal(err)
			}
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT facts->'costs'->0->>'amount' FROM resource_contribution WHERE execution_id=$1", id).Scan(&amount); err != nil {
				t.Fatal(err)
			}
			return amount
		}
		if got := projectCost(ids[1]) + " " + projectCost(ids[len(ids)-1]); got != "1.4 4" {
			t.Errorf("the project's prepared costs are %s, want 1.4 4", got)
		}
		// Tokens paid per use stand beside a run's, never added to them; alone they are the summary's tokens.
		paid := newID()
		lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,project_id,started_at) VALUES($1,'tool_run','succeeded',$2,now())", paid, project)
		lifecycleSQL(t, e, "INSERT INTO execution_totals(execution_id,project_id,model,tokens_input,tokens_output,billing_basis) VALUES($1,$2,'gpt-5.4-nano',30,12,'metered')", paid, project)
		for want, leaves := range map[string][]string{"200000 42": {ids[3], paid}, "42 0": {paid}} {
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				sums, err := summarizeResourceQuery(q, slices.Repeat([]string{"x"}, len(leaves)), slices.Repeat([]string{"x"}, len(leaves)), leaves)
				s := sums["x\x00x"]
				if got := fmt.Sprintf("%d %d", valueOr(s.Tokens.Total), valueOr(valueOr(s.PaidTokens).Total)); got != want {
					t.Errorf("tokens and paid tokens are %s, want %s", got, want)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		lifecycleSQL(t, e, "DELETE FROM execution_totals WHERE execution_id=$1", paid)
		lifecycleSQL(t, e, "DELETE FROM execution WHERE id=$1", paid)
		// Analytics takes a run's provider from its connection, else from its account's record, whether or not it also prices the runs or counts Fleet's own calls.
		lifecycleSQL(t, e, "INSERT INTO api_connection(id,name,provider,payload) VALUES('connection:invented-api','invented-api','invented-provider','{}')")
		lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"connection":"invented-api"}' WHERE id=$1`, ids[0])
		lifecycleSQL(t, e, "UPDATE execution SET account_id='connection:invented-api' WHERE id=$1", ids[3])
		for i, measures := range [][]string{{"executions", "cost"}, {"executions"}, {"executions", "cost"}} {
			want, system := []string{"2 0.6", "2 0.0", "2 0.6"}[i], []string{"exclude", "exclude", "include"}[i]
			var reply contract.AnalyticsQueryReply
			e.opInto(t, "analytics_query", doc{"window": doc{"from": time.Now().AddDate(0, 0, -3).UnixMilli(), "to": time.Now().UnixMilli()}, "dimensions": []string{"provider", "day"},
				"filters": doc{"provider": []string{"invented-provider"}}, "measures": measures, "system": system}, e.ownerHeaders(), &reply)
			var runs, cost float64
			for _, row := range reply.Rows {
				runs += valueOr(row.Measures["executions"].Value)
				for _, c := range row.Cost {
					cost += valueOr(c.Value)
				}
			}
			if got := fmt.Sprintf("%.0f %.1f", runs, cost); got != want {
				t.Errorf("runs and cost of the invented provider with %v, system %s: %s, want %s", measures, system, got, want)
			}
		}
		lifecycleSQL(t, e, "DELETE FROM api_connection WHERE id='connection:invented-api'")
		// The daily vulnerability check of main has one Problem, on the coordinator's list.
		at := now.UTC()
		run := func(id int64, ago time.Duration, branch, status, conclusion string) dhRun {
			return dhRun{ID: id, Branch: branch, Event: "schedule", Status: status, Conclusion: optStr(conclusion), CreatedAt: at.Add(-ago).Format(time.RFC3339), URL: fmt.Sprintf("https://invented/runs/%d", id)}
		}
		failed, passed := run(1, 30*time.Hour, "main", "completed", "failure"), run(2, 20*time.Hour, "main", "completed", "success")
		for _, c := range []struct {
			name string
			runs []dhRun
			says string // "": no Problem
		}{
			{"a failed run", []dhRun{failed}, "vulnerability check of main (vuln.yml) failed (failure): https://invented/runs/1"},
			{"a success on another branch, a cancelled and a running one", []dhRun{failed, run(3, 3*time.Hour, "fleet/invented", "completed", "success"), run(4, 2*time.Hour, "main", "completed", "cancelled"), run(5, time.Hour, "main", "in_progress", "")}, "runs/1"},
			{"another failed run", []dhRun{failed, run(6, time.Hour, "main", "completed", "timed_out")}, "failed (timed out): https://invented/runs/6"},
			{"the forge does not answer", nil, "runs/6"},
			{"the next successful run", []dhRun{failed, passed}, ""},
			{"no run for two days", []dhRun{run(7, 49*time.Hour, "main", "completed", "success")}, "has not finished a run for two days"},
			{"it runs again", []dhRun{passed}, ""},
		} {
			err := watchVulnCheck(e.ctx, e.app, at, func(into any, tool string, kv ...string) error {
				args := map[string]string{}
				for i := 0; i < len(kv); i += 2 {
					args[kv[i]] = kv[i+1]
				}
				if c.runs == nil || args["workflow"] != "vuln.yml" {
					return fmt.Errorf("invented")
				}
				runs := slices.DeleteFunc(slices.Clone(c.runs), func(r dhRun) bool { return r.Event != args["event"] || !strings.HasPrefix(r.CreatedAt, args["date"]) })
				return json.Unmarshal(jsonBytes(doc{"workflow_runs": runs}), into)
			})
			var open, listed int
			var text string
			if serr := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*),count(*) FILTER (WHERE project_id='fleet' AND problem_waiting_since(p) IS NOT NULL),coalesce(max(text),'')
				FROM problem p WHERE cause='problem:vulnerability-check' AND closed_at IS NULL`).Scan(&open, &listed, &text); serr != nil {
				t.Fatal(serr)
			}
			if want := min(len(c.says), 1); (err != nil) != (c.runs == nil) || open != want || listed != want || !strings.Contains(text, c.says) {
				t.Errorf("%s: %d Problems, %d on the coordinator's list, %q, %v; want %q", c.name, open, listed, text, err, c.says)
			}
		}
		// Release runs that fail one after another have one Problem too, from the first failure to the next release: 23
		// December 2026, with the reads GitHub answered.
		at = time.Date(2026, 12, 23, 16, 25, 0, 0, time.UTC)
		release := func(id int64, created, updated, conclusion string) dhRun {
			return dhRun{ID: id, Branch: "main", Event: "workflow_dispatch", HeadSHA: strings.Repeat(fmt.Sprint(id), 40), Status: "completed", Conclusion: &conclusion,
				CreatedAt: "2026-12-23T" + created + "Z", UpdatedAt: "2026-12-23T" + updated + "Z", URL: fmt.Sprintf("https://invented/runs/%d", id)}
		}
		runs := []dhRun{release(1, "13:01:22", "13:05:36", "failure"), release(2, "15:41:31", "15:41:51", "success"), release(3, "15:44:43", "15:46:04", "failure"),
			release(4, "15:53:41", "15:59:57", "failure"), release(5, "15:58:50", "16:01:20", "failure"), release(6, "16:11:00", "16:11:07", "cancelled"), release(7, "16:16:07", "16:20:13", "failure")}
		merges := []contract.DeliveryPr{{Number: 2652, Title: "Send a cut read again", MergeSha: runs[2].HeadSHA}, {Number: 2660, Title: "Keep the list in Git", MergeSha: runs[6].HeadSHA}, {Number: 2649, Release: ptr("v66")}}
		for _, c := range []struct {
			name      string
			runs      int // of the list above
			published string
			down      bool
			says      []string // nil: no Problem
		}{
			{"a failure before the release", 2, "15:38:33", false, nil},
			{"the first", 3, "15:38:33", false, []string{"since 15:44 UTC: 1 release run failed.", "Latest failure: #2652"}},
			{"the second", 4, "15:38:33", false, []string{"since 15:44 UTC: 2 release runs in a row failed. Merges that wait: 2. Last release: v66.", `First failure: #2652 (Send a cut read again), step "Build": app/src/api.ts:7:34: ERROR: Could not resolve "ops.ts". https://invented/runs/3`}},
			{"GitHub does not answer", 4, "15:38:33", true, []string{"2 release runs"}},
			{"a cancelled run and a failed candidate check", 7, "15:38:33", false, []string{"since 15:44 UTC: 4 release runs", "#2652", `Latest failure: #2660 (Keep the list in Git), step "Wait for exact-candidate qualification": go of ci run 8: failure. https://invented/runs/7`}},
			{"the next release", 7, "16:24:00", false, nil},
		} {
			err := watchReleaseRuns(e.ctx, e.app, at, func(into any, tool string, kv ...string) error {
				args := map[string]string{}
				for i := 0; i < len(kv); i += 2 {
					args[kv[i]] = kv[i+1]
				}
				var reply any
				switch build := args["run_id"] != "7" && args["id"] != "7"; {
				case c.down:
					return fmt.Errorf("invented")
				case tool == "workflow_runs_day" && args["event"] == "workflow_dispatch" && args["date"] == "2026-12-23":
					reply = doc{"workflow_runs": runs[:c.runs]}
				case tool == "workflow_runs_day":
					reply = doc{}
				case tool == "run_jobs" && build:
					reply = doc{"jobs": []doc{{"id": 3, "name": "gate", "conclusion": "success"}, {"id": 4, "name": "build", "conclusion": "failure", "steps": []doc{{"name": "Build", "conclusion": "failure"}}}}}
				case tool == "run_jobs":
					reply = doc{"jobs": []doc{{"id": 7, "name": "qualify", "conclusion": "failure", "steps": []doc{{"name": "Wait for exact-candidate qualification", "conclusion": "failure"}}}}}
				case tool == "delivery_check_annotations" && build:
					reply = []doc{{"annotation_level": "failure", "message": "Process completed with exit code 1."}}
				case tool == "delivery_check_annotations":
					reply = []doc{{"annotation_level": "warning", "message": "invented"}, {"annotation_level": "failure", "message": "go of ci run 8: failure"}}
				case tool == "delivery_job_excerpt":
					reply = doc{"excerpt": "2026-12-23T15:46:01.1Z Error: Build failed with 1 error:\n2026-12-23T15:46:01.2Z app/src/api.ts:7:34: ERROR: Could not resolve \"ops.ts\"\n"}
				}
				return json.Unmarshal(jsonBytes(reply), into)
			}, map[string][]dhRun{}, []ghRelease{{Tag: "v66", Published: "2026-12-23T" + c.published + "Z"}, {Tag: "v67", Draft: true, Published: "2026-12-23T16:24:30Z"}}, merges)
			var listed int
			var text string
			if serr := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FILTER (WHERE problem_waiting_since(p) IS NOT NULL),coalesce(max(text),'')
				FROM problem p WHERE cause='problem:release-runs' AND closed_at IS NULL`).Scan(&listed, &text); serr != nil {
				t.Fatal(serr)
			}
			if (err != nil) != c.down || listed != min(len(c.says), 1) || slices.ContainsFunc(c.says, func(s string) bool { return !strings.Contains(text, s) }) {
				t.Errorf("%s: %d Problems, %q, %v; want %q", c.name, listed, text, err, c.says)
			}
		}
		// When the entry "Fleet release" starts one: an hour after the oldest merge that somebody waits for; at once for a
		// label and after a bad installation; never beside another run, soon after a failed one, or for what a run already
		// found to hold nothing. Two hours without a release open a Problem, a pause on purpose aside.
		at = time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
		ago := func(d time.Duration) string { return at.Add(-d).Format(time.RFC3339) }
		task, source := newID(), newID()
		lifecycleTask(t, e, task, newID(), source, "succeeded")
		lifecycleSQL(t, e, "UPDATE task SET result_destination='PR' WHERE id=$1", task)
		stateFile := pds18StateFile
		t.Cleanup(func() { pds18StateFile = stateFile })
		pds18StateFile = filepath.Join(t.TempDir(), "state.json")
		if err := os.WriteFile(pds18StateFile, []byte(`{"hostId":"invented-server"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		type merged struct {
			age            time.Duration
			waited, atOnce bool
		}
		merge := func(age time.Duration, by string, atOnce bool) merged { return merged{age, by == "a task", atOnce} }
		const waited, own = "a task", "nobody"
		var crowd []merged // more closed requests than one page of GitHub's list, all after the last release
		for i := range 60 {
			crowd = append(crowd, merge(time.Duration(i)*time.Minute, own, false))
		}
		ended := func(event, title, conclusion string, age time.Duration) dhRun {
			run := dhRun{ID: 5, Branch: "main", Event: event, Title: title, Status: "completed", Conclusion: &conclusion, CreatedAt: ago(age), UpdatedAt: ago(age - time.Minute)}
			run.Actor.Login = projectpublisher.Actor
			return run
		}
		byHand := func(r dhRun) dhRun { r.Actor.Login = "invented"; return r }
		dispatch := "workflow_dispatch"
		for _, c := range []struct {
			name    string
			merges  []merged
			run     *dhRun
			older   *dhRun
			qualify string // the conclusion of the run's job
			bad     string // the open Problem of an installation
			down    bool   // GitHub does not answer
			starts  bool
			overdue bool
			says    string // the entry's line
		}{
			{name: "nobody waits", merges: []merged{merge(5*time.Hour, own, false)}, says: "Nobody waits for a merged change. 1 other goes along with the next release, the oldest merged 28 Dec 07:00 UTC."},
			{name: "the hour runs", merges: []merged{merge(50*time.Minute, waited, false), merge(5*time.Hour, own, false)}, says: "gathering into one version until 12:10 UTC"},
			{name: "the hour is over", merges: []merged{merge(time.Minute, waited, false), merge(61*time.Minute, waited, false)}, starts: true, says: "2 merged changes that somebody waits for: due"},
			{name: "a label", merges: []merged{merge(time.Minute, own, true)}, starts: true},
			{name: "after a bad installation", merges: []merged{merge(time.Minute, waited, false)}, bad: "refused (unhealthy)", starts: true, says: "until an installation is clean"},
			{name: "a tool that did not update", merges: []merged{merge(time.Minute, waited, false)}, bad: "failed (managed CLI invented)"},
			{name: "another run is on its way", merges: []merged{merge(3*time.Hour, waited, false)}, run: &dhRun{Branch: "main", Event: dispatch, Status: "queued", CreatedAt: ago(time.Minute)}, overdue: true},
			{name: "a run has just failed", merges: []merged{merge(time.Minute, own, true)}, run: ptr(ended(dispatch, "", "failure", 15*time.Minute))},
			{name: "a run for the web alone after one that failed", merges: []merged{merge(time.Minute, own, true)}, run: ptr(ended(dispatch, "", "success", 5*time.Minute)), older: ptr(ended(dispatch, "", "failure", 15*time.Minute))},
			{name: "a run failed a while ago", merges: []merged{merge(time.Minute, own, true)}, run: ptr(ended(dispatch, "", "failure", 25*time.Minute)), starts: true},
			{name: "a run has just ended and its release is not read yet", merges: []merged{merge(3*time.Hour, waited, false)}, run: ptr(ended(dispatch, "", "success", 0)), overdue: true},
			{name: "a run found nothing to release", merges: []merged{merge(4*time.Hour, waited, false)}, run: ptr(ended(dispatch, "", "success", 3*time.Hour)), qualify: "skipped"},
			{name: "a merge after that run", merges: []merged{merge(4*time.Hour, waited, false), merge(50*time.Minute, waited, false)}, run: ptr(ended(dispatch, "", "success", 3*time.Hour)), qualify: "skipped"},
			{name: "a run gave way to a workflow change", merges: []merged{merge(4*time.Hour, waited, false)}, run: ptr(ended(dispatch, "", "success", 3*time.Hour)), qualify: "success", starts: true, overdue: true},
			{name: "paused on purpose", merges: []merged{merge(4*time.Hour, waited, false)}, run: ptr(ended(dispatch, projectpublisher.ReleasePausedTitle, "success", 30*time.Minute))},
			{name: "the pause is tried again", merges: []merged{merge(4*time.Hour, waited, false)}, run: ptr(ended(dispatch, projectpublisher.ReleasePausedTitle, "success", 90*time.Minute)), starts: true},
			{name: "sixty merges after the one that is waited for", merges: append(crowd, merge(3*time.Hour, waited, false)), starts: true, overdue: true, says: "1 merged change that somebody waits for: due for a release. 60 others go along"},
			{name: "a start by hand of an older commit", merges: []merged{merge(4*time.Hour, waited, false)}, run: ptr(byHand(ended(dispatch, "", "success", 3*time.Hour))), qualify: "skipped", starts: true, overdue: true},
			{name: "GitHub does not answer", merges: []merged{merge(4*time.Hour, waited, false)}, down: true},
		} {
			lifecycleSQL(t, e, "DELETE FROM delivery_pr WHERE project_id='fleet'")
			for i, m := range c.merges {
				number := int64(990001 + i)
				lifecycleSQL(t, e, "INSERT INTO delivery_pr(id,number,payload,project_id) VALUES('delivery-pr:'||$1::bigint,$1::bigint,$2::text::jsonb,'fleet')", number,
					string(jsonBytes(contract.DeliveryPr{Number: number, Merged: ago(m.age), AtOnce: ptr(m.atOnce)})))
				if m.waited {
					lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,project_id,value) VALUES($1,'invented',$2,'publish_draft','fleet',$3::text::jsonb)", newID(), "publishing:"+githubPublicRepo,
						string(jsonBytes(doc{"number": number, "sourceExecutionId": source})))
				}
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				st, err := dhStateOf(q)
				st.RefreshedAt = ago(30 * time.Second)
				return cmp.Or(err, dhSave(q, st))
			}); err != nil {
				t.Fatal(err)
			}
			if c.bad != "" {
				lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,text,data,state,phase,phase_at) VALUES('invented-install','update:invented-server:1.2.3','direct',$1,'{}','open','new',now())`, c.bad)
			}
			read := func(into any, tool string, kv ...string) error {
				reply := doc{}
				switch {
				case c.down:
					return errors.New("invented silence")
				case tool == "run_jobs":
					reply = doc{"jobs": []doc{{"name": "gate", "conclusion": "success"}, {"name": "qualify", "conclusion": c.qualify}}}
				case c.run != nil && slices.Contains(kv, c.run.Event) && slices.Contains(kv, c.run.CreatedAt[:10]):
					runs := []dhRun{*c.run}
					if c.older != nil {
						runs = append(runs, *c.older)
					}
					reply = doc{"workflow_runs": runs}
				}
				return json.Unmarshal(jsonBytes(reply), into)
			}
			asked := 0
			note, err := releaseLook(scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail)), at, read, func(*Request) (contract.PublishingReleaseStartReply, error) {
				asked++
				return contract.PublishingReleaseStartReply{State: contract.PublishingReleaseStartStateStarted, Url: ptr("https://invented/9")}, nil
			})
			var wait *opWait
			if (asked == 1) != c.starts || (note != "") != c.starts || errors.As(err, &wait) != c.down || !c.down && err != nil {
				t.Errorf("%s: %d starts, note %q, %v; want a start %t", c.name, asked, note, err, c.starts)
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				queue, err := readReleaseQueue(q)
				if err != nil || !strings.Contains(queue.evidence(at), c.says) {
					t.Errorf("%s: the entry says %q, %v; want %q", c.name, queue.evidence(at), err, c.says)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !c.down {
				err := watchWaitingRelease(e.ctx, e.app, at, read, map[string][]dhRun{})
				var open int
				if serr := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM problem p WHERE cause='problem:release-waits' AND state='open' AND problem_waiting_since(p) IS NOT NULL").Scan(&open); err != nil || serr != nil || (open == 1) != c.overdue {
					t.Errorf("%s: %d Problems of a waiting release, %v, %v; want one %t", c.name, open, err, serr, c.overdue)
				}
			}
			lifecycleSQL(t, e, "DELETE FROM problem WHERE id='invented-install' OR cause='problem:release-waits'")
			lifecycleSQL(t, e, "DELETE FROM audit_log WHERE project_id='fleet' AND target=$1 AND actor='invented'", "publishing:"+githubPublicRepo)
		}
	})

	// A run that ends with edits, no report and no change of its own (T-FLT-1267): the task goes on by itself with one
	// recovery turn, whose text names the result destination, and does not wait for a delivery that nobody made. How that
	// turn ends decides the rest, and no end starts a third run by itself. Risk: finished edits lie in a worktree for good,
	// or a worker that never publishes is started again and again.
	t.Run("edits left without a change", func(t *testing.T) {
		const project, repo = "leftedits", "gradus/leftedits"
		if code, reply := e.callJSON(t, "POST", "/api/ops/project_create", doc{"id": project, "requestId": project, "content": doc{"contextFiles": []doc{{"path": "rules.md", "text": "Invented"}}, "settings": doc{
			"id": project, "name": "Invented", "contextFiles": []string{"rules.md"}, "integration": doc{"mode": "pr", "autoAccept": true},
			"repos": []doc{{"id": "main", "remote": "git@gitlab.ufobe.com:" + repo + ".git", "forge": "gitlab", "defaultBranch": "main"}}}}}, e.ownerHeaders()); code != 200 {
			t.Fatal(code, reply)
		}
		health := func(start, last string) doc {
			sample := func(phase, digest string) doc {
				return doc{"phase": phase, "state": "observed", "head": "618421ea", "worktreeDigest": digest, "changedFiles": 3}
			}
			return doc{"work": doc{"state": "observed"}, "start": sample("start", start), "last": sample("exit", last)}
		}
		for _, c := range []struct {
			name      string
			reported  bool   // the first run reported success
			waits     bool   // the task already waits for its delivery, as Fleet left it before
			published bool   // the recovery turn published its change
			report    bool   // the recovery turn reported success
			edits     bool   // the recovery turn edited files
			wait      string // what the task waits for after the recovery turn; after the first run when it reported
			problem   string // the kind of the open recovery Problem
		}{
			{name: "a report of success waits as before", reported: true, wait: awaitingDeliveryProof},
			{name: "the turn publishes and stays silent", waits: true, published: true, wait: awaitingDeliveryProof},
			{name: "the turn publishes and reports", published: true, report: true, wait: awaitingDeliveryProof},
			{name: "the turn only edits again", edits: true, wait: awaitingDeliveryProof, problem: "missing_result"},
			{name: "the turn does nothing", wait: awaitingRecovery, problem: "run_failed"},
			{name: "the turn reports success without a change", report: true, wait: deliveredResult},
			{name: "the turn edits and reports success", report: true, edits: true, wait: awaitingDeliveryProof},
		} {
			task, sid, run := newID(), newID(), newID()
			lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,directed_by,expected_outcome,result_destination,completion_requirements)
				VALUES($1,$2,$3,'in_progress',$4,'The tail is fixed.','PR','{"visualImpact":"nonvisual"}')`, task, project, c.name, testOwnerEmail)
			lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", sid, task, project, testOwnerEmail)
			first := doc{"runHealth": health("clean", "edited")}
			if c.reported {
				first["report"] = doc{"outcome": "succeeded", "summary": "Done."}
			}
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at,ended_at,data)
				VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,now()-interval '5 minutes',now(),$6::text::jsonb)`, run, task, sid, project, testOwnerEmail, string(jsonBytes(first)))
			if c.waits {
				lifecycleSQL(t, e, "UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1", task, awaitingDeliveryProof)
			}
			// Fleet's wake of the task, then the pass that retries a stall.
			settle := func() (current db.Task, runs []string) {
				t.Helper()
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					if _, _, err := decideTaskAction(q, time.Now(), db.TaskWake{SourceID: task}); err != nil {
						return err
					}
					if err := recordTaskStallSignal(q, task, time.Now(), true); err != nil {
						return err
					}
					if err := q.tx.QueryRow(q.ctx(), "SELECT array_agg(id ORDER BY seq) FROM execution WHERE task_id=$1", task).Scan(&runs); err != nil {
						return err
					}
					var err error
					current, err = taskLoad(q, task)
					return err
				}); err != nil {
					t.Fatal(c.name, err)
				}
				return current, runs
			}
			current, runs := settle()
			if c.reported {
				if len(runs) != 1 || deref(current.WaitReason) != c.wait {
					t.Errorf("%s: %d runs, task waits for %q", c.name, len(runs), deref(current.WaitReason))
				}
				continue
			}
			if len(runs) != 2 {
				t.Errorf("%s: %d runs after the first one ended, task waits for %q", c.name, len(runs), deref(current.WaitReason))
				continue
			}
			turn, last := runs[1], "edited"
			if c.edits {
				last = "edited again"
			}
			record := doc{"runHealth": health("edited", last)}
			if c.report {
				record["report"] = doc{"outcome": "succeeded", "summary": "Done."}
			}
			if c.published {
				lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,project_id,at,value) VALUES($1,'invented',$2,'publish_draft',$3,now(),$4::text::jsonb)", newID(), "publishing:"+repo, project,
					string(jsonBytes(contract.PublishingHostRecord{ProjectId: ptr(project), Provider: "gitlab", Host: "gitlab.ufobe.com", Repo: repo, Kind: "mr", Number: 9,
						Url: "https://gitlab.ufobe.com/" + repo + "/-/merge_requests/9", Branch: "fleet/" + sid, HeadSha: strings.Repeat("a", 40), State: "OPEN", SourceExecutionId: &turn})))
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if text, err := taskStartText(q, task, project); err != nil || !strings.Contains(text, "Result destination of the task: PR\n") {
					t.Errorf("%s: the start text of the turn is %q, %v", c.name, text, err)
				}
				raw, err := executionRawMaybe(q, turn)
				if err != nil {
					return err
				}
				raw["state"] = jsonBytes("succeeded")
				for k, v := range record {
					raw[k] = jsonBytes(v)
				}
				if err := exec(q, "UPDATE execution SET state='succeeded',observation='confirmed',wait_reason=NULL,started_at=now(),ended_at=now(),data=data||$2::text::jsonb WHERE id=$1", turn, string(jsonBytes(record))); err != nil {
					return err
				}
				if err := qualifyRunWork(q, raw, task); err != nil || raw.text("state") == "succeeded" {
					return err
				}
				return exec(q, "UPDATE execution SET state='failed',data=data||jsonb_build_object('runHealth',$2::text::jsonb) WHERE id=$1", turn, string(raw["runHealth"]))
			}); err != nil {
				t.Fatal(c.name, err)
			}
			settle()
			current, runs = settle()
			var problems []string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(array_agg(split_part(cause,':',4)),'{}') FROM problem WHERE state='open' AND source='task-recovery' AND data->>'taskId'=$1", task).Scan(&problems); err != nil {
				t.Fatal(c.name, err)
			}
			if len(runs) != 2 || deref(current.WaitReason) != c.wait || c.problem == "" && len(problems) > 0 || c.problem != "" && !slices.Contains(problems, c.problem) {
				t.Errorf("%s: %d runs, task waits for %q, Problems %v; want 2, %q, %q", c.name, len(runs), deref(current.WaitReason), problems, c.wait, c.problem)
			}
			// A list row says what the latest run landed while the task is unfinished, not after it.
			lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_set(data,'{runHealth,work,since}',CASE WHEN id=$2 THEN '2' ELSE '1' END::jsonb) WHERE task_id=$1`, task, turn)
			for _, want := range []int64{2, 0} {
				if want == 0 {
					lifecycleSQL(t, e, "UPDATE task SET state='completed',wait_reason=NULL WHERE id=$1", task)
				}
				if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
					sql, args, err := sqlTaskRows(rowFilter{}, taskGroups["none"], taskSorts["changed"], []string{task})
					rows, err := taskListRows(q, sql, args, err)
					if err == nil && (len(rows) != 1 || (rows[0].RunWork != nil) != (want > 0) || want > 0 && rows[0].RunWork.Since != want) {
						t.Errorf("%s: list rows %+v, want the work of run %d", c.name, rows, want)
					}
					return err
				}); err != nil {
					t.Fatal(c.name, err)
				}
			}
		}
	})

	// A run that reported success and changed nothing, from its end to the decision. Only a task without a change of its own
	// waits for the judgement; every other one goes the way of its delivery.
	t.Run("no change", func(t *testing.T) {
		const project, repo = "nochange", "gradus/cyprusbz"
		const link = "https://gitlab.ufobe.com/" + repo + "/-/merge_requests/9"
		if code, reply := e.callJSON(t, "POST", "/api/ops/project_create", doc{"id": project, "requestId": project, "content": doc{"contextFiles": []doc{{"path": "rules.md", "text": "Invented"}}, "settings": doc{
			"id": project, "name": "Invented", "contextFiles": []string{"rules.md"}, "integration": doc{"mode": "pr", "autoAccept": true},
			"repos": []doc{{"id": "main", "remote": "git@gitlab.ufobe.com:" + repo + ".git", "forge": "gitlab", "defaultBranch": "main"}}}}}, e.ownerHeaders()); code != 200 {
			t.Fatal(code, reply)
		}
		duty := recoveryBot(t, project)
		const said, noCheck = "This run changed nothing. The worker reported: No change is needed.", "This run changed nothing. The live check did not run. The worker reported: No change is needed."
		repos, cached := deliveryLast.repos, pubRecords
		t.Cleanup(func() { deliveryLast.repos, pubRecords = repos, cached })
		machine := &Person{Email: "site-agents", AccessCommonName: "site-agents", Roles: []string{"operator"}, Grants: []personGrant{{Kind: "project", ID: project}}}
		for _, c := range []struct {
			name, requirements string
			outcome            string // expected outcome; "": it asks for a change
			destination, file  string
			change             string // stage of the task's own change
			known              string // instead of change, what is known of it without a proof
			sample             string // state of the worktree samples; "": observed
			failed             bool   // the run ends as failed
			wait, summary      string // "": completed without a judgement
			person             bool   // only a person may decide
			asked              bool   // the worker asks for the acceptance
			bot                bool   // a bot manages the task
			reopen             bool
			later              string // a later cancelled run of the same conversation: "unstarted" or "started"
		}{
			{name: "accepted", wait: deliveredResult, summary: said},
			{name: "reopened", wait: deliveredResult, summary: said, reopen: true},
			{name: "asked for by the worker", asked: true, wait: deliveredResult, summary: said},
			{name: "destination without a file", destination: "Report to the coordinator", wait: deliveredResult, summary: said},
			{name: "review file only, task of a bot", file: "code-review-1.md", bot: true, wait: deliveredResult, summary: said},
			{name: "acceptance by a person", requirements: `"acceptance":"human"`, wait: deliveredResult, summary: said, person: true},
			{name: "result only", requirements: `"resultOnly":true`},
			{name: "live check", requirements: `"liveCheck":"Open the page"`, wait: deliveredResult, summary: noCheck},
			{name: "visual live check", requirements: `"liveCheck":"Open the page"`, wait: deliveredResult, summary: noCheck, person: true},
			{name: "own change closed", change: "closed", wait: deliveredResult, summary: said},
			{name: "own change open", change: "pr_open", wait: awaitingDeliveryProof},
			{name: "own change open, the text names report-only", outcome: "The report-only pattern is not widened.", change: "pr_open", wait: awaitingDeliveryProof},
			{name: "report-only", outcome: "A report-only answer."},
			{name: "report-only, a failed check", outcome: "A report-only answer."},
			{name: "report-only with a live check", outcome: "A report-only answer.", requirements: `"liveCheck":"Open the page"`, wait: deliveredResult, summary: noCheck},
			{name: "result only with a live check", requirements: `"resultOnly":true,"liveCheck":"Open the page"`, wait: deliveredResult, summary: noCheck},
			{name: "closed on the forge after the record", known: "record open, then closed", wait: deliveredResult, summary: said},
			{name: "the record says closed", known: "record closed", wait: deliveredResult, summary: said},
			{name: "the record says merged", known: "record merged", wait: awaitingDeliveryProof},
			{name: "published after the closure was read", known: "closed, then record open", wait: awaitingDeliveryProof},
			{name: "reopened, then a failed read", known: "reopened", wait: awaitingDeliveryProof},
			{name: "reopened, read for another project", known: "reopened, other project", wait: awaitingDeliveryProof},
			{name: "reopened beside a newer closed one", change: "closed", known: "reopened, older", wait: awaitingDeliveryProof},
			{name: "report-only, open change known from its receipt", outcome: "A report-only answer.", known: "receipt", wait: awaitingDeliveryProof},
			{name: "own change installed", change: "installed", asked: true},
			{name: "a later run never started", change: "installed", asked: true, later: "unstarted"},
			{name: "a later run started and was cancelled", change: "installed", later: "started"},
			{name: "stored file and a destination", destination: "Report to the coordinator", file: "answer.md"},
			{name: "no worktree", sample: "no_worktree", failed: true},
		} {
			task, sid, run := newID(), newID(), newID()
			requirements := `{"visualImpact":"nonvisual"`
			if c.requirements != "" {
				requirements += "," + c.requirements
			}
			visual := c.name == "visual live check"
			if visual {
				requirements = strings.Replace(requirements, "nonvisual", "visual", 1)
			}
			lifecycleSQL(t, e, "INSERT INTO task(id,project_id,title,state,directed_by,expected_outcome,result_destination,completion_requirements) VALUES($1,$2,$3,'in_progress',$4,coalesce(nullif($7,''),'Fix the guard.'),nullif($5,''),$6::text::jsonb)",
				task, project, c.name, testOwnerEmail, c.destination, requirements+"}", c.outcome)
			lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", sid, task, project, testOwnerEmail)
			sample := func(phase string) doc {
				if c.sample != "" {
					return doc{"phase": phase, "state": c.sample}
				}
				return doc{"phase": phase, "state": "observed", "head": "618421ea", "worktreeDigest": "e3b0", "changedFiles": 0}
			}
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at,ended_at,data)
				VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,now()-interval '5 minutes',now(),$6::text::jsonb)`, run, task, sid, project, testOwnerEmail,
				string(jsonBytes(doc{"report": doc{"outcome": "succeeded", "summary": "No change is needed."},
					"runHealth": doc{"work": doc{"state": "observed"}, "start": sample("start"), "last": sample("exit")}})))
			if c.later != "" { // as stored when no host takes it: never placed, no start time
				later := newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at,ended_at)
					VALUES($1,'agent_run','cancelled','confirmed',$2,$3,$4,$5,CASE WHEN $6 THEN now() END,now())`, later, task, sid, project, testOwnerEmail, c.later == "started")
			}
			if c.file != "" {
				lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,task_id,state)
					VALUES($1,$2,'prod','h',1,'text/plain',$3,$4,$5,'stored')`, newID(), project, c.file, run, task)
			}
			if c.bot {
				lifecycleSQL(t, e, "INSERT INTO bot(id,project_id,director,revision) VALUES($1,$2,$3,1) ON CONFLICT DO NOTHING", "nochange-pm", project, testOwnerEmail)
				lifecycleSQL(t, e, "INSERT INTO bot_task(bot_id,task_id,project_id,link_kind,created_by) VALUES('nochange-pm',$1,$2,'managed',$3)", task, project, testOwnerEmail)
			}
			if c.change != "" {
				head := strings.Repeat("a", 40)
				pr := deliveryMergedPR{Number: 9, Repo: repo, URL: link, Branch: "fleet/" + sid, HeadSHA: head, Stage: c.change}
				if c.known != "" {
					pr.Number, pr.URL = 10, strings.TrimSuffix(link, "9")+"10"
				}
				if c.change == "installed" {
					at := now.Add(-time.Hour).Format(time.RFC3339)
					pr.MergeSHA, pr.MergedAt, pr.DeliveredAt, pr.Delivered = strings.Repeat("b", 40), at, at, true
					pr.GitLab = &gitLabInstallation{Policy: "p", Pipeline: 7}
				}
				lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,project_id,at,value) VALUES($1,'invented',$2,'code-review',$3,now(),$4::text::jsonb)", newID(), "forge:"+repo, project,
					string(jsonBytes(doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": repo, "number": 9, "branch": pr.Branch, "headSha": head, "taskId": task})))
				lifecycleSQL(t, e, "INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3::text::jsonb,$4)", task, project,
					string(jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: pr.Delivered})), deliveryCheckKey(task, "", pr))
			}
			forge, records := map[string]*deliveryRepo{}, map[string]cachedPublishingRecord{}
			if c.known != "" {
				body := contract.PublishingHostRecord{ProjectId: ptr(project), Provider: "gitlab", Host: "gitlab.ufobe.com", Repo: repo, Kind: "mr", Number: 9, Url: link,
					Branch: "fleet/" + sid, HeadSha: strings.Repeat("a", 40), State: "OPEN", SourceExecutionId: &run}
				if state, ok := strings.CutPrefix(c.known, "record "); ok && !strings.Contains(state, ",") {
					body.State = strings.ToUpper(state)
				}
				read := 10 * time.Minute // the forge read, before now; the record is 30 minutes old
				if c.known == "closed, then record open" {
					read = time.Hour
				}
				if strings.HasPrefix(c.known, "reopened") { // closed by close_pr, then listed as open
					body.State = "CLOSED"
					lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,project_id,at,value) VALUES($1,'invented',$2,'close_pr',$3,now()-interval '30 minutes',$4::text::jsonb)",
						newID(), "publishing:"+repo, project, string(jsonBytes(body)))
					at := time.Now().Add(-read)
					last := &deliveryRepo{projects: []string{project}, problem: "timeout", ci: deliveryEvidence{ReadAt: at, ReadProject: project, OpenListStartedAt: at, OpenListReadAt: at},
						items: []contract.DeliveryItem{{Provider: ptr("gitlab"), Host: ptr(body.Host), Repo: repo, Number: 9, Url: link, Branch: &body.Branch, HeadSha: &body.HeadSha, Stage: "pr_open"}}}
					if c.known == "reopened, other project" {
						last.problem, last.ci.ReadProject = "", "other"
					}
					forge["gitlab:gitlab.ufobe.com/"+repo] = last
				} else if c.known == "receipt" { // published after the last forge read, then a restart
					lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,project_id,at,value) VALUES($1,'invented',$2,'publish_draft',$3,now()-interval '1 minute',$4::text::jsonb)",
						newID(), "publishing:"+repo, project, string(jsonBytes(body)))
				} else {
					rec := publishingRecordToContract(&body, now.Format(time.RFC3339))
					records[publishingRecordKey(project, rec)] = cachedPublishingRecord{PublishingRecord: rec, observedAt: time.Now().Add(-30 * time.Minute)}
				}
				if body.State == "OPEN" && c.known != "receipt" {
					at := time.Now().Add(-read)
					forge["gitlab:gitlab.ufobe.com/"+repo] = &deliveryRepo{ci: deliveryEvidence{ReadAt: at, LinkedClosed: map[string]linkedClosure{project + "|9": {StartedAt: at, ReadAt: at, Project: project}}}}
				}
			}
			deliveryMu.Lock()
			deliveryLast.repos = forge
			deliveryMu.Unlock()
			pubMu.Lock()
			pubRecords = records
			pubMu.Unlock()
			write := func(person *Person, f func(q *Request) error) error {
				return e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					q.person = person
					return f(q)
				})
			}
			if c.name == "accepted" {
				undo := errors.New("undo")
				if err := write(&Person{Email: testOwnerEmail, Owner: true}, func(q *Request) error {
					if err := sessionPut(q, &agentSession{ID: sid, ProjectID: project, TaskID: task, Role: "worker", Access: "read",
						Branch: ptr(false), DirectedBy: testOwnerEmail}); err != nil {
						return err
					}
					reviewer := newID()
					if err := sessionPut(q, &agentSession{ID: reviewer, ProjectID: project, TaskID: task, Role: "reviewer", Access: "read",
						Branch: ptr(false), DirectedBy: testOwnerEmail}); err != nil {
						return err
					}
					if err := exec(q, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,started_at,ended_at)
						VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now(),now())`, newID(), task, reviewer, project); err != nil {
						return err
					}
					if err := wakeTask(q, task); err != nil {
						return err
					}
					d, err := taskDetail(q, task)
					if err != nil || d.NextAction == nil || d.NextAction.Kind != contract.TaskNextActionKindReconcile || d.NextAction.Owner != "session:"+sid {
						t.Errorf("unpublished task awaiting reconciliation: %+v (%v)", d.NextAction, err)
					}
					return undo
				}); !errors.Is(err, undo) {
					t.Fatal(err)
				}
			}
			// The run of T-FLT-1772 (29 December 2026) said FAIL in its summary alone, and its task closed over the finding.
			failedCheck := c.name == "report-only, a failed check"
			if failedCheck {
				lifecycleSQL(t, e, "UPDATE execution SET state='running',ended_at=NULL,data=data-'report' WHERE id=$1", run)
				undo := errors.New("rollback")
				if err := write(nil, func(q *Request) error {
					refused := func(verdict *string, want string, parts ...contract.WorkerRequirement) error {
						if got, err := verdictRefusal(q, task, &contract.WorkerDoneRequest{Verdict: verdict, Requirements: parts}); err != nil || (got == "") != (want == "") || !strings.HasPrefix(got, want) {
							return fmt.Errorf("verdict %q: %q, want %q (%v)", deref(verdict), got, want, err)
						}
						return nil
					}
					return errors.Join(
						exec(q, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,started_at,ended_at,data) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now(),now(),
							'{"report":{"outcome":"succeeded","summary":"Invented.","requirements":[{"id":"case 0","missing":"Invented"}]}}')`, newID(), task, sid, project),
						refused(ptr("pass"), "An earlier report names these parts as missing: case 0."),
						refused(ptr("pass"), "", contract.WorkerRequirement{Id: "case 0", Evidence: ptr("shown")}),
						exec(q, "UPDATE task SET expected_outcome='Fix the guard.' WHERE id=$1", task),
						refused(nil, ""),
						exec(q, "INSERT INTO bot_task(bot_id,task_id,project_id,link_kind,created_by) VALUES('nochange-pm',$1,$2,'managed',$3)", task, project, testOwnerEmail),
						refused(nil, "Send verdict"), // a bot's task can close on its report and a file
						undo)
				}); !errors.Is(err, undo) || err.Error() != undo.Error() {
					t.Error(c.name, err)
				}
				part := []contract.WorkerRequirement{{Id: "case 1", Missing: ptr("Invented: the second start fails")}}
				for _, r := range []struct {
					verdict *string
					parts   []contract.WorkerRequirement
					want    string
				}{
					{nil, nil, "Send verdict"},
					{ptr("FAIL"), part, "Send verdict"},
					{ptr("fail"), nil, "Name each part"},
					{ptr("partial"), []contract.WorkerRequirement{{Id: "case 1", Evidence: ptr("FAIL")}}, "Name each part"},
					{ptr("fail"), part, ""},
				} {
					if err := write(nil, func(q *Request) error {
						q.agent = "execution:" + run
						got, err := workerDone(q, &contract.WorkerDoneRequest{ExecutionId: run, Outcome: jsonBytes("succeeded"),
							Summary: jsonBytes("Verdict FAIL, case 1."), Verdict: r.verdict, Requirements: r.parts})
						if err == nil && ((got.Action == "accepted") != (r.want == "") || !strings.HasPrefix(deref(got.Reason), r.want)) {
							t.Errorf("%s: verdict %q with %d parts: %s %q", c.name, deref(r.verdict), len(r.parts), got.Action, deref(got.Reason))
						}
						return err
					}); err != nil {
						t.Fatal(c.name, err)
					}
				}
				lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',ended_at=now() WHERE id=$1", run)
			}
			ended := ""
			if err := write(nil, func(q *Request) error {
				record, err := executionRawMaybe(q, run)
				if err == nil {
					err = qualifyRunWork(q, record, task)
				}
				ended = record.text("state")
				return err
			}); err != nil {
				t.Fatal(c.name, err)
			}
			if (ended == "failed") != c.failed {
				t.Errorf("%s: the run ended as %s", c.name, ended)
			}
			if c.failed {
				continue
			}
			settle := func() (current db.Task) {
				if err := write(nil, func(q *Request) error {
					_, _, err := decideTaskAction(q, time.Now(), db.TaskWake{SourceID: task})
					if err == nil {
						current, err = taskLoad(q, task)
					}
					return err
				}); err != nil {
					t.Fatal(c.name, err)
				}
				return current
			}
			if c.asked {
				if code, reply := e.callJSON(t, "POST", "/api/ops/task_request_acceptance", doc{"taskId": task}, e.ownerHeaders()); code != 200 {
					t.Errorf("%s: %d %v", c.name, code, reply["message"])
				}
			}
			personGap := c.name == "result only with a live check"
			if c.name == "live check" || c.name == "result only" || personGap {
				const missing = "The page check did not run because the browser was unavailable."
				wantProof := c.name == "result only"
				if !wantProof {
					lifecycleSQL(t, e, "UPDATE execution SET state='running',ended_at=NULL,data=data-'report' WHERE id=$1", run)
					if err := write(nil, func(q *Request) error {
						q.agent = "execution:" + run
						reply, err := workerDone(q, &contract.WorkerDoneRequest{ExecutionId: run, Outcome: jsonBytes("failed"), Summary: jsonBytes(missing)})
						if err == nil && reply.Action != "accepted" {
							err = fmt.Errorf("worker_done refused: %s", deref(reply.Reason))
						}
						if err != nil {
							return err
						}
						report := []byte("Invented implementation report")
						return q.db().ArtInsertStored(q.ctx(), db.ArtInsertStoredParams{ID: newID(), ProjectID: ptr(project),
							Scope: "prod", ContentHash: sha256hex(report), Size: int64(len(report)), MediaType: "text/plain",
							Name: "answer.md", ExecutionID: &run, TaskID: &task})
					}); err != nil {
						t.Fatal(err)
					}
					lifecycleSQL(t, e, "UPDATE execution SET state='failed',ended_at=now() WHERE id=$1", run)
				}
				cause := taskRecoveryCause(task, "delivery")
				if err := write(nil, func(q *Request) error {
					if _, err := taskTransition(q, task, "blocked", awaitingRecovery); err != nil {
						return err
					}
					current, err := taskLoad(q, task)
					if err != nil {
						return err
					}
					return taskRecoveryProblem(q, current, run, sid, "Review the required outcome", "delivery")
				}); err != nil {
					t.Fatal(err)
				}
				problem, err := db.New(e.ownerStore.pool).ProblemOpenGet(e.ctx, cause)
				if err != nil || deref(problem.OwnerBotID) != project+"-recovery-duty" {
					t.Fatalf("recovery Problem owner %q: %v", deref(problem.OwnerBotID), err)
				}
				action := "complete_with_gap"
				if wantProof {
					action = "offer"
				}
				body := doc{"id": problem.ID, "action": action, "reason": "Invented"}
				if personGap {
					if code, reply := e.callJSON(t, "POST", "/api/ops/problem_recover", body, e.ownerHeaders()); code != 200 {
						t.Fatalf("person closes with the recorded gap: %d %v", code, reply)
					}
				} else if _, err = e.app.runOp(duty, "problem_recover", jsonBytes(body), nil); !wantProof {
					var refusal *HTTPError
					if !errors.As(err, &refusal) || refusal.Code != 409 || !strings.Contains(refusal.Msg, missing) ||
						!strings.Contains(refusal.Msg, "problem_escalate") {
						var state, problemState string
						if readErr := e.ownerStore.pool.QueryRow(e.ctx, "SELECT t.state,p.state FROM task t,problem p WHERE t.id=$1 AND p.id=$2", task, problem.ID).Scan(&state, &problemState); readErr != nil {
							t.Fatal(readErr)
						}
						t.Errorf("missing required check: want duty refusal and open task and Problem, got error %v, task %s, Problem %s", err, state, problemState)
						continue
					}
					handoff := doc{"id": problem.ID, "kind": "coordinator", "text": missing + " Arrange a browser check on an eligible host."}
					if _, err := e.app.runOp(duty, "problem_escalate", jsonBytes(handoff), nil); err != nil {
						t.Fatal(err)
					}
					if _, err := e.app.runOp(duty, "problem_escalate", jsonBytes(handoff), nil); !errors.As(err, &refusal) || refusal.Code != 409 {
						t.Errorf("duplicate hand-up: %v", err)
					}
					lifecycleSQL(t, e, "UPDATE problem SET held_at=now()-interval '31 minutes' WHERE id=$1", problem.ID)
					if err := write(nil, func(q *Request) error {
						_, err := wakeUntakenHandUps(q)
						if err != nil {
							return err
						}
						got, err := q.db().ProblemGet(q.ctx(), problem.ID)
						if err != nil {
							return err
						}
						current, err := taskLoad(q, task)
						if err != nil {
							return err
						}
						if got.State != "open" || deref(got.HeldBy) != "fleet" || got.WakeReason != nil ||
							!strings.Contains(deref(got.HeldNeed), missing) || current.State != db.TaskStateWaiting {
							return fmt.Errorf("hand-up changed the task or woke duty: task %s, Problem %s, holder %q, wake %q", current.State, got.State, deref(got.HeldBy), deref(got.WakeReason))
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					t.Log("Required browser check: duty refused with 409, task and Problem open, one coordinator hand-up, no watchdog wake")
					if code, reply := e.callJSON(t, "POST", "/api/ops/problem_recover", body, e.ownerHeaders()); code != 200 {
						t.Fatalf("person closes a handed-up Problem with the recorded gap: %d %v", code, reply)
					}
				} else if err != nil {
					t.Fatalf("duty offers a proven result: %v", err)
				}
				var state, problemState string
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT t.state,p.state FROM task t,problem p WHERE t.id=$1 AND p.id=$2", task, problem.ID).Scan(&state, &problemState); err != nil ||
					state != "completed" || problemState != "closed" {
					t.Errorf("%s: task %s, Problem %s: %v", c.name, state, problemState, err)
				} else if wantProof {
					t.Log("Duty offered a proven result: task completed, Problem closed")
				} else {
					t.Log("Person accepted with a gap: task completed, Problem closed")
				}
				continue
			}
			current := settle()
			offer, _ := deliveredTaskResultOf(current)
			if c.name == "report-only with a live check" {
				undo := errors.New("restore open offer")
				for _, legacy := range []bool{false, true} {
					if err := write(duty.person, func(q *Request) error {
						q.agent = duty.agent
						var err error
						if legacy {
							id, askErr := askQuestionAs(q, questionAsk{Kind: "acceptance", TaskID: task, ProjectID: project,
								ExecutionID: &run, AskedBy: &offer.OfferedBy, Text: offer.Summary, Data: jsonBytes(offer.questionData)})
							if askErr != nil {
								return askErr
							}
							_, err = submitQuestionAnswer(q, id, "accepted", questionSubmission{})
						} else {
							_, err = settleDeliveredResult(q, &contract.TaskSettleResultRequest{TaskId: task, ResultId: offer.ResultID}, false)
						}
						var refused *HTTPError
						if !errors.As(err, &refused) || refused.Code != 409 || !strings.Contains(refused.Msg, "Open the page") {
							t.Errorf("duty accepted a report with an unproven live check (legacy question %v): %v", legacy, err)
						} else {
							t.Logf("Duty acceptance refused for unproven live check (legacy question %v)", legacy)
						}
						return undo
					}); !errors.Is(err, undo) {
						t.Fatal(err)
					}
				}
			}
			if c.later == "started" {
				code, reply := e.callJSON(t, "POST", "/api/ops/task_request_acceptance", doc{"taskId": task}, e.ownerHeaders())
				if code != 409 || current.State == db.TaskStateCompleted {
					t.Errorf("%s: task %s, asked: %d %v", c.name, current.State, code, reply["message"])
				}
				continue
			}
			if c.wait == "" {
				if current.State != db.TaskStateCompleted {
					t.Errorf("%s: task %s, %s, %q", c.name, current.State, deref(current.WaitReason), offer.Summary)
				}
				var carried int
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM task WHERE project_id=$1 AND title LIKE 'Remainder of %' AND title LIKE '%: '||$2 AND expected_outcome LIKE '%the second start fails%'",
					project, c.name).Scan(&carried); err != nil || (carried == 1) != failedCheck {
					t.Errorf("%s: %d follow-ups carry the failed part, %v", c.name, carried, err)
				}
				continue
			}
			if current.State != db.TaskStateWaiting || deref(current.WaitReason) != c.wait || offer.Summary != c.summary {
				t.Errorf("%s: task %s, %s, %q", c.name, current.State, deref(current.WaitReason), offer.Summary)
				continue
			}
			// A stored original completes the task with a gap, but not beside its open change, which is read on the forge first.
			var asked *forgeReadNeeded
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error { _, err := confirmNoOpenChange(q, current); return err }); errors.As(err, &asked) != (c.wait == awaitingDeliveryProof && c.known != "record merged") ||
				asked != nil && asked.change != (forgeChange{project, contract.RepoRef{Provider: "gitlab", Host: "gitlab.ufobe.com", Slug: repo}, 9}) {
				t.Errorf("%s: completion with a gap: %v, asks for %+v", c.name, err, asked)
			}
			if c.known == "receipt" {
				problem := newID()
				lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,task_id,state)
					VALUES($1,$2,'prod','h',1,'text/plain','answer.md',$3,$4,'stored')`, newID(), project, run, task)
				lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,phase,phase_at) VALUES ($1,$2,'task-recovery',$3,'Invented',$4,'new',now())`,
					problem, taskRecoveryCause(task, "delivery"), project, jsonBytes(doc{"taskId": task, "executionId": run}))
				if code, reply := e.callJSON(t, "POST", "/api/ops/problem_recover", doc{"id": problem, "action": "complete_with_gap", "reason": "Invented"}, e.ownerHeaders()); code != 409 || !strings.Contains(fmt.Sprint(reply["message"]), "could not read it") {
					t.Errorf("%s: without a key: %d %v", c.name, code, reply["message"])
				}
				// Each step starts from the same task, whose receipt says that GitLab's change 9 is open; proof: a stored delivery
				// proof that says open too, of that change or of a GitHub one, which is closed; field and
				// patch: what Fleet records while the forge is read, a publishing receipt or a review of a branch without a change.
				undo := errors.New("undo")
				hash, hub := strings.Repeat("a", 40), "https://github.com/"+repo+"/pull/9"
				if err := write(&Person{Email: testOwnerEmail, Owner: true}, func(q *Request) error {
					oldSession, oldRun, question := newID(), newID(), newID()
					old := deliveryMergedPR{Number: 8, Repo: repo, URL: strings.TrimSuffix(link, "9") + "8", Branch: "fleet/" + oldSession, HeadSHA: strings.Repeat("b", 40), Stage: "pr_ci"}
					oldReceipt := doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": repo, "number": old.Number, "branch": old.Branch,
						"headSha": old.HeadSHA, "url": old.URL, "state": "CLOSED", "sourceExecutionId": oldRun}
					decision := deliveryAuthorityQuestion{ProblemID: problem, Policy: "invented",
						Decision: contract.DeliveryAuthorityDecision{Authority: "external_authority", Choices: []contract.DeliveryAuthorityChoice{{Label: "Approved"}}},
						Target:   deliveryBlocker{Provider: "gitlab", Host: "gitlab.ufobe.com", Repo: repo, Number: 9, Branch: "fleet/" + sid, Head: hash, Task: task}}
					if err := exec(q, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", oldSession, task, project, testOwnerEmail); err != nil {
						return err
					}
					if err := exec(q, "INSERT INTO execution(id,kind,state,task_id,session_id,project_id) VALUES($1,'agent_run','succeeded',$2,$3,$4)", oldRun, task, oldSession, project); err != nil {
						return err
					}
					if err := exec(q, "INSERT INTO audit_log(id,actor,target,field,project_id,at,value) VALUES($1,'invented',$2,'publish_draft',$3,now()-interval '1 hour',$4)",
						newID(), "publishing:"+repo, project, jsonBytes(oldReceipt)); err != nil {
						return err
					}
					if err := exec(q, "INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)", task, project,
						jsonBytes(deliverySnapPR{deliveryMergedPR: old}), deliveryCheckKey(task, "", old)); err != nil {
						return err
					}
					if err := exec(q, `INSERT INTO question(id,kind,project_id,task_id,text,asked_by,state,answer,answered_by,answered_at,data)
						VALUES($1,'operator_decision',$2,$3,'Invented','fleet','answered','Approved',$4,now(),$5)`, question, project, task, testOwnerEmail, jsonBytes(decision)); err != nil {
						return err
					}
					detail, err := taskDetail(q, task)
					if err != nil || detail.NextAction == nil || detail.NextAction.Reference != question || detail.NextAction.Owner != "session:"+sid {
						return fmt.Errorf("replacement awaiting provider readback: %+v (%v)", detail.NextAction, err)
					}
					return undo
				}); !errors.Is(err, undo) {
					t.Fatal(err)
				}
				for _, step := range []struct {
					proof, state, field, patch, want string
				}{
					{"", "opened", "", "", "waiting , shows change 9 of " + repo + " open"},
					{"", "merged", "", "", "waiting , ordinary delivery records the merge"},
					{"", "closed", "", "", "completed closed, "},
					{"", "merged", "publish_draft", `{"state":"MERGED"}`, "completed , "},
					{"", "unknown", "", "", "waiting , could not read it on the forge now"},
					{"", "unknown", "publish_draft", `{"state":"CLOSED"}`, "completed , "},
					{"", "closed", "code-review", `{"branch":"fleet/other"}`, "waiting , only from a review"},
					{link, "closed", "code-review", `{"branch":"fleet/other"}`, "completed closed, "},
					{link, "opened", "", "", "waiting pr_ci, shows change 9 of " + repo + " open"},
					{link, "merged", "", "", "waiting pr_ci, ordinary delivery records the merge"},
					{link, "closed", "publish_draft", `{"number":10}`, "waiting pr_ci, now publishes change 10"},
					{link, "closed", "", "", "completed closed, "},
					{hub, "opened", "", "", "waiting pr_ci, shows change 9 of " + repo + " open"},
					{hub, "closed", "", "", "completed closed, "},
				} {
					if err := write(&Person{Email: testOwnerEmail, Owner: true}, func(q *Request) error {
						q.forgeReads = map[forgeChange]forgeChangeRead{}
						if step.proof != "" {
							pr := deliveryMergedPR{Number: 9, Repo: repo, URL: step.proof, Branch: "fleet/" + sid, HeadSHA: hash, Stage: "pr_ci"}
							if err := exec(q, "INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3::text::jsonb,$4)", task, project,
								string(jsonBytes(deliverySnapPR{deliveryMergedPR: pr})), deliveryCheckKey(task, "", pr)); err != nil {
								return err
							}
						}
						var err error
						for {
							var asks *forgeReadNeeded
							if _, err = problemRecoverOp(q, &contract.ProblemRecoverRequest{Id: problem, Action: "complete_with_gap", Reason: "Invented"}); !errors.As(err, &asks) {
								break
							}
							answer := doc{"iid": 9, "state": step.state, "web_url": fmt.Sprint(strings.TrimSuffix(link, "9"), asks.change.number), "source_branch": "fleet/" + sid, "sha": hash}
							if asks.change.ref.Provider == "github" {
								answer = doc{"number": 9, "state": "closed", "html_url": hub, "head": doc{"ref": "fleet/" + sid, "sha": hash}}
							}
							give := func(context.Context, string, map[string]string) ([]byte, error) { return jsonBytes(answer), nil }
							other := asks.change
							other.ref.Slug += "-other"
							if _, err := forgeChangeState(e.ctx, other, give); err == nil {
								t.Errorf("%s: an answer about another repository counts", c.name)
							}
							pr, err := forgeChangeState(e.ctx, asks.change, give)
							if step.field != "" && len(q.forgeReads) == 0 {
								if err := exec(q, `INSERT INTO audit_log(id,actor,target,field,project_id,at,value) SELECT $1,actor,CASE $3 WHEN 'code-review' THEN 'forge:'||$5 ELSE target END,$3,project_id,now(),
									value||$4::text::jsonb||jsonb_build_object('taskId',$6::text) FROM audit_log WHERE field='publish_draft' AND value->>'sourceExecutionId'=$2`, newID(), run, step.field, step.patch, repo, task); err != nil {
									return err
								}
							}
							q.forgeReads[asks.change] = forgeChangeRead{pr: pr, at: time.Now(), err: err}
						}
						var got string
						if err := q.tx.QueryRow(q.ctx(), "SELECT t.state||' '||CASE WHEN d.task_id IS NULL THEN '' ELSE coalesce(nullif(d.proof->>'stage',''),'empty proof') END FROM task t LEFT JOIN task_delivery_result d ON d.task_id=t.id WHERE t.id=$1", task).Scan(&got); err != nil {
							return err
						}
						state, text, _ := strings.Cut(step.want, ", ")
						if got != state || (err == nil) != (text == "") || err != nil && !strings.Contains(err.Error(), text) {
							t.Errorf("%s: proof %q, the forge shows it %s: %v, task %s", c.name, step.proof, step.state, err, got)
						}
						return undo
					}); !errors.Is(err, undo) {
						t.Fatal(c.name, err)
					}
				}
			}
			if c.wait != deliveredResult {
				continue
			}
			if c.name == "accepted" || c.person && !visual {
				code, reply := e.callJSON(t, "POST", "/api/ops/task_get", doc{"taskId": task}, e.ownerHeaders())
				action, _ := reply["nextAction"].(map[string]any)
				want := "session:" + sid
				if c.person {
					want = testOwnerEmail
				}
				release, _ := action["releaseCondition"].(string)
				if code != 200 || action["owner"] != want || !strings.Contains(release, "An independent authorized") {
					t.Errorf("%s: offered result next action: %d, %+v", c.name, code, action)
				}
			}
			// What the card says and what the operation does are one answer, here for the coordinator's machine login.
			may := false
			err := write(machine, func(q *Request) error {
				if visual {
					id, err := askQuestionAs(q, questionAsk{Kind: "acceptance", TaskID: task, ProjectID: project,
						ExecutionID: &run, AskedBy: &offer.OfferedBy, Text: offer.Summary, Data: jsonBytes(offer.questionData)})
					if err != nil {
						t.Fatal(err)
					}
					eligibility, err := exactQuestionEligibility(q, id, nil)
					if err != nil || eligibility != "read-only" {
						t.Errorf("legacy visual no-change offer eligibility: %q, %v", eligibility, err)
					}
					_, err = answerQuestion(q, id, "accepted", machine.Email, nil)
					var denied *HTTPError
					if !errors.As(err, &denied) || denied.Code != 403 {
						t.Errorf("legacy visual no-change offer acceptance: %v", err)
					}
				}
				may = deliveredTaskResultFor(q, current).CanSettle
				_, err := settleDeliveredResult(q, &contract.TaskSettleResultRequest{TaskId: task, ResultId: offer.ResultID}, c.reopen)
				return err
			})
			if may == c.person || (err == nil) != may {
				t.Errorf("%s: may settle %v, settled with %v", c.name, may, err)
			}
			want := db.TaskStateCompleted
			if c.person || c.reopen {
				want = db.TaskStateWaiting
			}
			if current = settle(); c.reopen {
				if again, ok := deliveredTaskResultOf(current); ok {
					t.Errorf("%s: the same report is offered again: %q", c.name, again.Summary)
				}
			} else if current.State != want {
				t.Errorf("%s: task %s after the decision", c.name, current.State)
			}
		}
	})

	// An automatic recovery turn without a host is withdrawn when its task finishes outside Fleet, a person's retry is not.
	// The installed result stays actionable after a contradicting turn. A
	// confirmed readback restores normal acceptance. A complete backend-only
	// file list exempts minor UI, while a renamed UI file keeps its evidence gate.
	t.Run("installed acceptance for visual and minor UI", func(t *testing.T) {
		const project, repo = "fleet", "taskqorg/fleet"
		call := func(t *testing.T, op string, body doc, want int) map[string]any {
			t.Helper()
			code, reply := e.callJSON(t, "POST", "/api/ops/"+op, body, e.ownerHeaders())
			if code != want {
				t.Fatalf("%s: HTTP %d, want %d: %v", op, code, want, reply)
			}
			return reply
		}
		call(t, "project_create", doc{"id": project, "requestId": "silent-publisher", "content": doc{"contextFiles": []doc{{"path": "rules.md", "text": "Invented"}}, "settings": doc{
			"id": project, "name": "Invented", "contextFiles": []string{"rules.md"}, "roles": doc{"worker": "coding-worker"}, "integration": doc{"mode": "pr", "autoMerge": true, "autoAccept": true},
			"agentSiteAccess": doc{"mode": "web", "targets": []doc{{"id": "visual-site", "origin": "https://visual.example.invalid",
				"scope": "verify_read_only", "roles": []string{"worker"}, "authKind": "none",
				"probe": doc{"path": "/health", "method": "GET", "expectedStatus": 200}}}},
			"repos": []doc{{"id": "main", "remote": "git@github.com:" + repo + ".git", "defaultBranch": "main"}}}}}, 200)
		for i, c := range []struct {
			name, impact, destination string
			files                     []installedChangedFile
			reported, contradicted    bool
		}{
			{"machine-directed unconfirmed work restarts on fresh branch", "nonvisual", "PR and a separate implementation report", nil, false, false},
			{"unconfirmed nonvisual work with replacement PR", "nonvisual", "PR and a separate implementation report", nil, false, false},
			{"previously supported later report", "visual", "Owner's design choice recorded on this task", nil, true, false},
			{"missing site proof", "visual", "Owner's design choice recorded on this task", nil, true, false},
			{"explicit human acceptance", "visual", "Owner's design choice recorded on this task", nil, true, false},
			{"report missing for extra evidence", "visual", "Owner's design choice recorded on this task", nil, false, false},
			{"live check not run", "visual", "Owner's design choice recorded on this task", nil, false, false},
			{"contradiction followed by readback", "visual", "merged pull request in taskqorg/fleet", nil, false, true},
			{"backend-only minor UI", minorUIImpact, "merged pull request in taskqorg/fleet", []installedChangedFile{{Path: "go/coordinator/tasks.go", Status: "modified"}}, false, false},
			{"UI-touching minor UI", minorUIImpact, "merged pull request in taskqorg/fleet", []installedChangedFile{{Path: "go/coordinator/tasks.go", Previous: "app/pill.tsx", Status: "renamed"}}, false, false},
			{"owner waiver with project auto-accept disabled", minorUIImpact, "merged pull request in taskqorg/fleet", []installedChangedFile{{Path: "go/coordinator/tasks.go", Status: "modified"}}, false, false},
		} {
			t.Run(c.name, func(t *testing.T) {
				sid, publisher, later := newID(), newID(), newID()
				head, number := fmt.Sprintf("%040x", i+1), 2726+i
				link := fmt.Sprintf("https://github.com/%s/pull/%d", repo, number)
				check := ""
				director := testOwnerEmail
				if strings.HasPrefix(c.name, "machine-directed") {
					director = "invented-reopen-director"
					lifecycleSQL(t, e, `INSERT INTO person(email,name,roles) VALUES ($1,$1,'{operator}')`, director)
					lifecycleSQL(t, e, `INSERT INTO person_grant(email,object_kind,object_id) VALUES ($1,'project',$2)`, director, project)
				}
				waiver := strings.HasPrefix(c.name, "owner waiver")
				if c.contradicted || waiver || c.name == "live check not run" {
					check = "Read back the installed change"
				}
				if waiver {
					var revision int64
					var raw []byte
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT r.revision, r.content FROM definition_revision r
						JOIN definition d ON d.kind=r.kind AND d.id=r.id AND d.head=r.revision
						WHERE d.kind='project' AND d.id=$1`, project).Scan(&revision, &raw); err != nil {
						t.Fatal(err)
					}
					var content doc
					if err := json.Unmarshal(raw, &content); err != nil {
						t.Fatal(err)
					}
					content["settings"].(map[string]any)["integration"].(map[string]any)["autoAccept"] = false
					call(t, "project_update", doc{"projectId": project, "requestId": "disable-install-auto-accept", "baseRevision": revision, "content": content}, 200)
				}
				requirements := doc{"visualImpact": c.impact, "liveCheck": check}
				human := c.name == "explicit human acceptance"
				if human {
					requirements["acceptance"] = "human"
				}
				body := doc{"title": c.name, "projectId": project, "completionRequirements": requirements, "resultDestination": c.destination}
				missingSite := c.name == "missing site proof"
				if missingSite {
					body["expectedOutcome"] = "Verify https://visual.example.invalid/orders in the browser."
				}
				created := call(t, "task_create", body, 200)
				task, _ := created["id"].(string)
				if task == "" {
					t.Fatalf("task_create did not return an ID: %v", created)
				}
				lifecycleSQL(t, e, "UPDATE task SET state='waiting',wait_reason=$2,directed_by=$3 WHERE id=$1", task, awaitingResult, director)
				lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", sid, task, project, director)
				pr := deliveryMergedPR{Number: int64(number), Repo: repo, URL: link, Branch: "fleet/" + sid, HeadSHA: head,
					MergeSHA: strings.Repeat("b", 40), ReleaseTarget: strings.Repeat("c", 40), Release: "v1.2.3",
					MergedAt: now.Add(-24 * time.Minute).Format(time.RFC3339), DeliveredAt: now.Add(-22 * time.Minute).Format(time.RFC3339),
					Delivered: true, Stage: "installed", ReleaseCovered: true, InstalledOn: []taskDeliveryHostProof{{Target: "coordinator", SHA: strings.Repeat("c", 40)}}}
				if c.files != nil {
					files, err := installedGitHubFiles(e.ctx, func(_ context.Context, tool string, _ map[string]string) ([]byte, error) {
						switch tool {
						case "pull_get":
							return jsonBytes(doc{"html_url": link, "head": doc{"sha": head}, "merge_commit_sha": pr.MergeSHA,
								"merged_at": pr.MergedAt, "changed_files": len(c.files)}), nil
						case "pull_files":
							return jsonBytes(c.files), nil
						default:
							return nil, fmt.Errorf("unexpected forge read %s", tool)
						}
					}, pr)
					if err != nil || len(files) != len(c.files) {
						t.Fatalf("verified forge file scope: %v, %v", files, err)
					}
					pr.ChangedFiles = files
				}
				key := deliveryCheckKey(task, check, pr)
				addTurn := func(run, outcome string, report doc, minutes int) {
					t.Helper()
					lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at,ended_at,data)
						VALUES($1,'agent_run',$2,'confirmed',$3,$4,$5,$6,$7,$8,$9::text::jsonb)`,
						run, outcome, task, sid, project, director, now.Add(-time.Duration(minutes)*time.Minute),
						now.Add(-time.Duration(minutes-1)*time.Minute), string(jsonBytes(report)))
				}
				addTurn(publisher, "succeeded", doc{}, 30)
				addTurn(later, "succeeded", doc{}, 20)
				if c.reported {
					lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded","summary":"Ready."}}' WHERE id=$1`, later)
				}
				current := later
				if c.impact == "nonvisual" {
					lifecycleSQL(t, e, `UPDATE execution SET state='failed',observation='unconfirmed',problem='unknown:abandoned' WHERE id=$1`, later)
					lifecycleSQL(t, e, "UPDATE task SET wait_reason=$2 WHERE id=$1", task, awaitingRecovery)
				}
				if c.contradicted {
					current = newID()
					addTurn(current, "failed", doc{"report": doc{"outcome": "failed", "summary": "Readback contradicted the previous turn."}}, 10)
				}
				choice := newID()
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,state,answer,answered_by,answered_at,data)
					VALUES($1,'operator_decision',$2,$3,'Invented','answered','Use this unsealed draft',$4,$5,$6::text::jsonb)`, choice, project, task, testOwnerEmail, now,
					string(jsonBytes(doc{"designUnsealedSelection": doc{"revision": 1, "unsealed": true}, "designBuildExecution": later, "priorDesignBuildExecutions": []string{publisher}})))
				lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,project_id,at,value) VALUES($1,'invented',$2,'publish_draft',$3,$4,$5::text::jsonb)",
					newID(), "publishing:"+repo, project, now.Add(-29*time.Minute), string(jsonBytes(doc{"sourceExecutionId": publisher, "commandId": "c", "provider": "github", "host": "github.com", "repo": repo,
						"kind": "pull_request", "baseBranch": "main", "state": "OPEN", "number": number, "branch": "fleet/" + sid, "headSha": head})))
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					row, err := taskLoad(q, task)
					if err != nil {
						return err
					}
					if err := retainTaskDelivery(q, row, pr, now); err != nil {
						return err
					}
					return taskRecoveryProblem(q, row, current, sid, "Check the installed result.", "delivery")
				}); err != nil {
					t.Fatal(err)
				}
				request := func() deliveredTaskResult {
					t.Helper()
					call(t, "task_request_acceptance", doc{"taskId": task}, 200)
					var raw []byte
					if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT delivered_result FROM task WHERE id=$1", task).Scan(&raw); err != nil {
						t.Fatal(err)
					}
					var offer deliveredTaskResult
					if err := json.Unmarshal(raw, &offer); err != nil || offer.ResultID == "" {
						t.Fatalf("no forward acceptance action: %s (%v)", raw, err)
					}
					return offer
				}
				if waiver {
					read := pr
					read.Stage = "merged"
					person := e.app.peopleSnapshot().person(testOwnerEmail)
					if err := e.app.store.Write(e.ctx, scopedRequest(e.ctx, e.app, person), []string{GLOBAL}, func(q *Request) error {
						row, err := taskLoad(q, task)
						if err != nil {
							return err
						}
						if err := deliveryReconcileReady(q, row, "accepted_with_gap"); err != nil {
							return err
						}
						return applyDeliveryProofVerdict(q, row, pr, forgeChangeRead{pr: read, at: now}, "accepted_with_gap", "The owner reviewed the installed change.")
					}); err != nil {
						t.Fatal(err)
					}
					var accepted, gap string
					if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT accepted_by, acceptance_evidence->>'gap' FROM task WHERE id=$1", task).Scan(&accepted, &gap); err != nil ||
						accepted != testOwnerEmail || !strings.Contains(gap, check) {
						t.Fatalf("owner waiver not retained: %q, %q, %v", accepted, gap, err)
					}
					return
				}
				if strings.Contains(c.name, "fresh branch") {
					for _, stage := range []struct{ wait, reason string }{
						{awaitingDeliveryProof, "Waiting for merge or installation confirmation"},
						{awaitingLiveCheckProof, "Waiting for a passing live check"},
					} {
						lifecycleSQL(t, e, "UPDATE task SET wait_reason=$2,state_at=$3 WHERE id=$1", task, stage.wait, now.Add(-time.Hour))
						if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
							stalls, err := q.db().TaskStallSignals(q.ctx(), taskStallSignalParams(now, &task))
							if err != nil {
								return err
							}
							if len(stalls) != 1 || !strings.HasPrefix(stalls[0].Reason, stage.reason) {
								return fmt.Errorf("expanded Live reason: %+v, want %q", stalls, stage.reason)
							}
							return nil
						}); err != nil {
							t.Fatal(err)
						}
					}
					lifecycleSQL(t, e, "UPDATE task SET wait_reason=$2 WHERE id=$1", task, awaitingRecovery)
				}
				problem := call(t, "problem_get", doc{"cause": taskRecoveryCause(task, "delivery")}, 200)
				var recovery contract.ProblemGetReply
				if err := json.Unmarshal(jsonBytes(problem), &recovery); err != nil || recovery.Recovery == nil {
					t.Fatalf("installed recovery unavailable: %v, %v", problem, err)
				}
				controls := recoveryActionsEligible(recovery.Recovery.Actions)
				if !slices.Contains(controls, "offer") || slices.Contains(controls, "fail") {
					t.Fatalf("installed recovery must offer a safe action: %s", jsonBytes(recovery.Recovery))
				}
				if c.contradicted || c.impact == "nonvisual" {
					call(t, "problem_recover", doc{"id": recovery.Problem.Id, "action": "offer", "reason": "Show the missing installed check."}, 200)
				}
				offer := request()
				if c.impact == "visual" || offer.HumanOnly {
					owner := e.app.peopleSnapshot().person(testOwnerEmail)
					machine := &Person{Email: "site-agents", AccessCommonName: "site-agents", Roles: []string{"operator"},
						Grants: []personGrant{{Kind: "project", ID: project}}}
					viewer := &Person{Email: "invented-viewer@example.invalid", Roles: []string{"viewer"}, Grants: machine.Grants}
					for _, actorCase := range []struct {
						name   string
						person *Person
						agent  string
						hub    bool
						allow  bool
					}{
						// A named gap: an agent of the owner accepts it, another operator's agent only without UI; a visual one takes a review.
						{"site-agents", machine, "", false, !human && !missingSite && (!offer.HumanOnly || c.impact == "nonvisual")},
						{"authorized Hub", owner, "", true, !human && !missingSite && (!offer.HumanOnly || c.impact != "visual")},
						{"task publisher", owner, "execution:" + publisher, false, false},
						{"project viewer", viewer, "", false, false},
					} {
						for _, legacy := range []bool{false, true} {
							undo := errors.New("rollback acceptance probe")
							q := scopedRequest(e.ctx, e.app, actorCase.person)
							q.agent = actorCase.agent
							if actorCase.hub {
								q.hubFleet, q.hubProject = &hubFleetCall{auth: &hubAuthContext{}}, project
							}
							err := e.app.store.Write(e.ctx, q, nil, func(q *Request) error {
								row, err := taskLoad(q, task)
								if err != nil {
									return err
								}
								var actionErr error
								var eligible bool
								if legacy {
									id, err := askQuestionAs(q, questionAsk{Kind: "acceptance", TaskID: task, ProjectID: project,
										ExecutionID: strPtr(offer.ExecutionID), AskedBy: &offer.OfferedBy, Text: offer.Summary,
										Options: jsonBytes([]string{"accepted", "rejected"}), Data: jsonBytes(offer.questionData)})
									if err != nil {
										return err
									}
									status, err := exactQuestionEligibility(q, id, nil)
									if err != nil {
										return err
									}
									eligible = status == "eligible"
									_, actionErr = answerQuestion(q, id, "accepted", actor(q, "operator"), nil)
									if actionErr == nil {
										answered, err := q.db().TaskQuestion(q.ctx(), id)
										if err != nil {
											return err
										}
										if deref(answered.AnsweredBy) != actorCase.person.Email {
											return fmt.Errorf("question recorded actor %q", deref(answered.AnsweredBy))
										}
									}
								} else {
									eligible = deliveredTaskResultFor(q, row).CanSettle
									_, actionErr = settleDeliveredResult(q, &contract.TaskSettleResultRequest{TaskId: task, ResultId: offer.ResultID}, false)
								}
								var denied *HTTPError
								if eligible != actorCase.allow || actorCase.allow && actionErr != nil ||
									!actorCase.allow && (!errors.As(actionErr, &denied) || denied.Code != 403 && denied.Code != 409) { // 409: an agent reviews it first
									return fmt.Errorf("eligible=%t, want %t, acceptance error=%v", eligible, actorCase.allow, actionErr)
								}
								row, err = taskLoad(q, task)
								if err != nil {
									return err
								}
								if actorCase.allow {
									evidence := taskAcceptanceEvidenceFor(row)
									if row.State != db.TaskStateCompleted || deref(row.AcceptedBy) != actorCase.person.Email ||
										evidence == nil || evidence.Actor != map[bool]string{true: "Session for unnamed", false: "unnamed"}[actorCase.hub] || evidence.AutomaticBy != nil {
										return fmt.Errorf("acceptance actor or evidence lost: %v", evidence)
									}
									// An old record keeps checked as one string (FLT-133): the task and its Problem still read it.
									row.AcceptanceEvidence = jsonBytes(doc{"actor": "x@invented", "checked": "Invented triage", "manual": true, "gap": "Not seen live."})
									work, err := problemWorkResult(q, row)
									evidence = taskAcceptanceEvidenceFor(row)
									if kind, _ := youtrackOutcome(row); err != nil || work.Result != "accepted_with_gap" || kind != "gap" || !slices.Equal(evidence.Checked, []string{"Invented triage"}) {
										return fmt.Errorf("the old acceptance record reads %v, %v, %q (%v)", evidence, work, kind, err)
									}
								} else if row.State != db.TaskStateWaiting || row.AcceptedAt != nil {
									return fmt.Errorf("refused acceptance changed the task: %s", row.State)
								}
								return undo
							})
							if !errors.Is(err, undo) {
								t.Errorf("%s (legacy question=%t): %v", actorCase.name, legacy, err)
							}
						}
					}
				}
				// An independent agent accepts a visual result against its approved design, under the project's conditions, and
				// says what was not checked. A departure, a failed check and a missing design stay with a person.
				if c.impact == "visual" {
					owner := e.app.peopleSnapshot().person(testOwnerEmail)
					machine := &Person{Email: "site-agents", AccessCommonName: "site-agents", Roles: []string{"operator"},
						Grants: []personGrant{{Kind: "project", ID: project}}}
					ok := 200
					if human {
						ok = 403
					}
					setting := func(key, value string) string {
						return `UPDATE definition_revision SET content=jsonb_set(content::jsonb,'{settings,integration,` + key + `}','"` + value + `"')::text WHERE kind='project' AND id='` + project + `' AND $1<>''`
					}
					passedBy := func(by, later string) string { // reported work and a check that failed, then passed, then passed again, all attached
						return `WITH reported AS (UPDATE execution SET state='succeeded',data='{"report":{"outcome":"succeeded","summary":"Ready."}}' WHERE task_id=$1)
							INSERT INTO task_live_check_attestation(id,task_id,project_id,outcome,complete,observed,installed_version,checked_at,recorded_by,delivery_key,capture_key,version_target)
							SELECT o||m||id,id,project_id,o,true,'Seen.','v1.2.3',now()-m*interval '1 minute',by,'` + externalCheckBinding(key, pr) + `','capture','` + pr.ReleaseTarget + `'
							FROM task, (VALUES ('failed',9,'` + by + `'),('affirmative',5,'` + by + `'),('affirmative',2,'` + later + `')) c(o,m,by) WHERE id=$1`
					}
					cleanVisual := c.name == "previously supported later report"
					var botAgent string
					if cleanVisual {
						botAgent = recoveryBot(t, project).agent
					}
					for _, r := range []struct {
						name, agent, departure, unsaid, prepare, conditions, passed string
						person                                                      *Person
						want                                                        int
						cleanOffer, complete                                        bool
					}{
						{name: "outside agent", person: owner, want: ok},
						{name: "machine login", person: machine, want: ok},
						{name: "the author", person: owner, agent: "execution:" + publisher, want: 403},
						{name: "nothing said to be unchecked", person: owner, unsaid: "yes", want: map[bool]int{true: 403, false: 409}[human]},
						{name: "the project's own conditions", person: owner, prepare: setting("visualConditions", "Compare the phone layout."), conditions: "Compare the phone layout.", want: ok},
						{name: "a project that wants a person", person: owner, prepare: setting("visualAcceptance", "person"), want: 403},
						{name: "no approved design", person: owner, prepare: "UPDATE question SET state='withdrawn' WHERE task_id=$1 AND data ? 'designUnsealedSelection'", want: 403},
						{name: "design chosen by an execution", person: owner, prepare: `UPDATE question SET answered_by='execution:'||(data->>'designBuildExecution')
							WHERE task_id=$1 AND data ? 'designUnsealedSelection'`, want: 403},
						{name: "failed attached check", person: owner, prepare: `INSERT INTO task_live_check_attestation(id,task_id,project_id,outcome,complete,observed,installed_version,recorded_by)
							SELECT 'failed-'||id,id,project_id,'failed',true,'The page is empty.','v1.2.3','site-agents' FROM task WHERE id=$1`, want: 403},
						{name: "failed check, then its text edited", person: owner, prepare: `WITH run AS (
							INSERT INTO execution(id,kind,state,observation,task_id,project_id,started_at,ended_at,data)
							SELECT 'failed-check-'||id,'agent_run','failed','confirmed',id,project_id,now(),now(),'{"report":{"outcome":"failed"}}' FROM task WHERE id=$1 RETURNING *)
							INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline)
							SELECT 'the key of the text before the edit',task_id,project_id,id,now() FROM run`, want: 403},
						{name: "failure lifted by a pass of the accepting login", person: machine, passed: machine.Email, prepare: passedBy(machine.Email, machine.Email), want: 403},
						{name: "failure lifted by a pass of the task's own run", person: owner, passed: "its run", prepare: passedBy("execution:"+publisher, "execution:"+publisher), want: 403},
						{name: "failure lifted by a pass of another login", person: owner, passed: machine.Email, prepare: passedBy(machine.Email, machine.Email), want: ok},
						{name: "the same, then a pass of the accepting login", person: owner, passed: machine.Email, prepare: passedBy(machine.Email, testOwnerEmail), want: ok},
						{name: "departure", person: owner, departure: "The total row is missing.", want: ok},
						{name: "bot with unchecked items", person: owner, agent: botAgent, want: 409, cleanOffer: true},
						{name: "bot with complete comparison", person: owner, agent: botAgent, want: 200, cleanOffer: true, complete: true},
						{name: "person's agent with unchecked items", person: owner, want: 200, cleanOffer: true},
						{name: "bot reports a departure", person: owner, agent: botAgent, departure: "The total row is missing.", want: 200, cleanOffer: true},
					} {
						const byPerson = "a project that wants a person"
						if r.cleanOffer && !cleanVisual || !r.cleanOffer && !offer.HumanOnly && !human && r.name != byPerson ||
							r.passed != "" && check == "" {
							continue
						}
						undo, ctx, call := errors.New("rollback visual review"), e.ctx, &hubFleetCall{auth: &hubAuthContext{connID: "invented"}}
						hub := r.agent == "" && r.person == owner
						if hub {
							ctx = context.WithValue(ctx, actorKey{}, call.session())
						}
						q := scopedRequest(ctx, e.app, r.person)
						if q.agent = r.agent; hub {
							q.hubFleet, q.hubProject = call, project
						}
						err := e.app.store.Write(ctx, q, nil, func(q *Request) error {
							if r.prepare != "" {
								if err := unscopedNoVal(q, func() error { return exec(q, r.prepare, task) }); err != nil {
									return err
								}
							}
							offer := offer
							if r.passed != "" { // the attached pass completes the evidence: Fleet offers the result again
								if _, err := requestAcceptanceWithDelivery(q, acceptTask{ID: task, Title: c.name, ProjectID: strPtr(project)}, nil, nil, testOwnerEmail, nil); err != nil {
									return err
								}
								row, err := taskLoad(q, task)
								if err != nil {
									return err
								}
								if offer, _ = deliveredTaskResultOf(row); offer.HumanOnly {
									return fmt.Errorf("the attached pass did not complete the evidence: %+v", offer)
								}
							}
							var accepted contract.TaskDetail
							accept := func(departure string) (err error) {
								review := &contract.TaskVisualReview{Checked: "The card matches.", NotChecked: "The phone layout.", Departure: strPtr(departure)}
								if r.complete {
									review.NotChecked = ""
								} else if r.unsaid != "" {
									review.NotChecked = " "
								} else if r.passed != "" && r.want != 200 {
									review = nil // complete evidence needs none
								}
								accepted, err = settleDeliveredResult(q, &contract.TaskSettleResultRequest{TaskId: task, ResultId: offer.ResultID, VisualReview: review, NotOccurred: ptr("A host runs low on disk.")}, false)
								return err
							}
							before, err := taskLoad(q, task)
							if err != nil {
								return err
							}
							next := deliveredDecision(q, before, nil)
							if r.cleanOffer {
								gap, err := visualResultGap(q, before, offer.ExecutionID, offer.questionData)
								if err != nil || gap || next == nil {
									return fmt.Errorf("expected an offer with no verification gap, got gap=%t, next=%+v: %v", gap, next, err)
								}
							}
							if view := deliveredTaskResultFor(q, before); r.name == byPerson && (view.CanSettle || next.Owner == "coordinator") {
								return fmt.Errorf("an agent may decide: %+v, %+v", view, next)
							}
							var denied *HTTPError
							code, err := 200, accept(r.departure)
							if errors.As(err, &denied) {
								code = denied.Code
							} else if err != nil {
								return err
							}
							row, loadErr := taskLoad(q, task)
							if loadErr != nil {
								return loadErr
							}
							if code != r.want || (row.State == db.TaskStateCompleted) != (code == 200 && r.departure == "") {
								return fmt.Errorf("HTTP %d, want %d, task %s: %v", code, r.want, row.State, err)
							}
							if code != 200 {
								if r.cleanOffer {
									again, offered := deliveredTaskResultOf(row)
									after := deliveredDecision(q, row, nil)
									if denied.deliveryReason != requiredCheckUnproven || row.State != db.TaskStateWaiting ||
										row.AcceptedAt != nil || !offered || again.ResultID != offer.ResultID || after == nil || *after != *next {
										return fmt.Errorf("the bot refusal changed the offer or next action: %v, %s, %+v", err, row.State, after)
									}
									t.Logf("%s: HTTP %d, task %s, same offer and next action for %s", r.name, code, row.State, after.Owner)
								}
								return undo
							}
							conditions := firstString(r.conditions, "Matches the approved design. Deviations go to the owner.")
							if view := deliveredTaskResultFor(q, before); !strings.Contains(view.Summary, ", chosen by Owner.") || !strings.Contains(next.ReleaseCondition, ", chosen by Owner, ") {
								return fmt.Errorf("who chose the design: %q, %q", view.Summary, next.ReleaseCondition)
							}
							if !strings.HasSuffix(next.ReleaseCondition, conditions) || next.Owner != "coordinator" {
								return fmt.Errorf("the agent does not read the conditions before it accepts: %+v", next)
							}
							if r.departure != "" {
								if view := deliveredTaskResultFor(q, row); !strings.Contains(view.Summary, r.departure) || strings.Contains(view.Summary, "reported by execution:") || view.CanSettle || deliveredDecision(q, row, nil).Owner == "coordinator" {
									return fmt.Errorf("the departure is not with the owner: %+v", view)
								}
								if r.cleanOffer {
									t.Logf("%s: task %s, decision with %s", r.name, row.State, deliveredDecision(q, row, nil).Owner)
								}
								if err := accept(""); !errors.As(err, &denied) || denied.Code != 403 {
									return fmt.Errorf("an agent overrode a departure: %v", err)
								}
								if err := retainDeliveredResult(q, task, "", "Offered again.", deliveryActor, jsonBytes(questionData{HumanOnly: true, Delivery: &pr}), nil); err != nil {
									return err
								}
								if row, err = taskLoad(q, task); err != nil {
									return err
								}
								if again, _ := deliveredTaskResultOf(row); again.ResultID == offer.ResultID || again.Departure == "" {
									return fmt.Errorf("a new offer of the same installation lost the departure: %+v", again)
								}
								return undo
							}
							var stored storedTaskAcceptance
							if err := json.Unmarshal(row.AcceptanceEvidence, &stored); err != nil {
								return err
							}
							checked, live := strings.Join(stored.Checked, "\n"), "live check: not checked"
							if r.passed != "" {
								by := r.passed
								if err := signText(q, &by); err != nil {
									return err
								}
								live = "live check: passed, attached by " + by + " (record "
							}
							statements := []string{"approved design ", ", chosen by Owner", "conditions: " + conditions, "checked: The card matches.", live, "not seen live: A host runs low on disk."}
							if !r.complete {
								statements = append(statements, "not checked: The phone layout.")
							}
							for _, said := range statements {
								if !strings.Contains(checked, said) {
									return fmt.Errorf("the acceptance does not say %q: %+v", said, stored)
								}
							}
							if stored.AutomaticBy != nil || r.complete && stored.Gap != "" || !r.complete && !strings.Contains(stored.Gap, "The phone layout.") {
								return fmt.Errorf("the acceptance lost its evidence: %+v", stored)
							}
							if r.cleanOffer {
								t.Logf("%s: task %s, recorded gap %q", r.name, row.State, stored.Gap)
								if !hub {
									return undo
								}
							}
							if shown := accepted.AcceptanceEvidence.Actor; hub != (shown == "Session for unnamed") || shown == testOwnerEmail || deref(accepted.AcceptedBy) != shown || stored.Actor != shown {
								return fmt.Errorf("an outside agent's acceptance is shown as %q by %q", shown, deref(accepted.AcceptedBy))
							}
							if r.passed != "" || r.cleanOffer {
								return undo
							}
							var gap string
							if err := q.tx.QueryRow(q.ctx(), "SELECT text FROM problem WHERE cause=$1 ORDER BY opened_at DESC LIMIT 1", deliveryGapCause(task)).Scan(&gap); err != nil ||
								!strings.Contains(gap, "an independent agent accepted with unverified items") {
								return fmt.Errorf("the gap names the wrong decider: %q, %v", gap, err)
							}
							// The outcome finds a closed gap too, by the cause that Go writes (deliveryGapCause).
							var gapID, key string
							if err := q.tx.QueryRow(q.ctx(), `UPDATE problem SET state='closed',closed_at=now(),close_reason='fixed',data=(data-'executionId')||'{"reason":"Invented"}'
								WHERE id=(SELECT id FROM problem WHERE cause=$1 ORDER BY opened_at DESC LIMIT 1) RETURNING id,data->>'liveCheck'`, deliveryGapCause(task)).Scan(&gapID, &key); err != nil {
								return err
							}
							gaps, err := q.db().TaskOutcomeGaps(q.ctx(), db.TaskOutcomeGapsParams{TaskID: task, ProjectID: ptr(project), VerificationKey: key, InstalledAt: tstz(time.Unix(0, 0))})
							if err != nil || !slices.ContainsFunc(gaps, func(g db.TaskOutcomeGapsRow) bool { return g.ID == gapID }) {
								return fmt.Errorf("the outcome does not find the closed gap %s: %v, %v", gapID, gaps, err)
							}
							facts, err := taskOutcomes(q, []string{task})
							if err == nil && check == "" && deref(facts[task].Proof) != "not_checked" {
								err = fmt.Errorf("a task without a live check reads %q", deref(facts[task].Proof))
							}
							if err != nil {
								return err
							}
							return undo
						})
						if !errors.Is(err, undo) {
							t.Errorf("visual review by %s: %v", r.name, err)
						}
					}
				}
				if c.impact == "visual" && !c.reported && !c.contradicted {
					lifecycleSQL(t, e, "UPDATE question SET state='withdrawn' WHERE id=$1", choice)
					call(t, "task_accept", doc{"taskId": task, "resultId": offer.ResultID}, 409)
					lifecycleSQL(t, e, "UPDATE question SET state='answered' WHERE id=$1", choice)
					lifecycleSQL(t, e, "UPDATE audit_log SET field='invented' WHERE field='publish_draft' AND value->>'sourceExecutionId'=$1", publisher)
					call(t, "task_accept", doc{"taskId": task, "resultId": offer.ResultID}, 409)
					lifecycleSQL(t, e, "UPDATE audit_log SET field='publish_draft' WHERE field='invented' AND value->>'sourceExecutionId'=$1", publisher)
					original := newID()
					lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,task_id,required,state)
						VALUES($1,$2,'prod',$3,1,'text/plain','required-original.md',$4,$5,true,'deleted')`,
						original, project, strings.Repeat("b", 64), publisher, task)
					call(t, "task_accept", doc{"taskId": task, "resultId": offer.ResultID}, 409)
					lifecycleSQL(t, e, "DELETE FROM artifact WHERE id=$1", original)
				}
				if c.reported && (offer.HumanOnly || offer.ExecutionID != later) {
					t.Fatalf("the later report must remain eligible: %+v", offer)
				}
				if backendOnlyInstalledChange(pr) {
					if offer.HumanOnly || offer.ExecutionID != publisher {
						t.Fatalf("a backend-only PR needs no screenshots: %+v", offer)
					}
					if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
						row, err := taskLoad(q, task)
						if err != nil {
							return err
						}
						auto, delivery, err := requestedAutoAcceptance(q, row)
						if err == nil && (!auto || delivery == nil || !sameDeliveryRef(delivery, &pr)) {
							return errors.New("explicit and automatic delivery acceptance disagree for the exact backend PR")
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				var audited bool
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT EXISTS(SELECT 1 FROM audit_log WHERE target=$1 AND field='installed_backend_file_scope')", "task:"+task).Scan(&audited); err != nil || audited != backendOnlyInstalledChange(pr) {
					t.Fatalf("backend scope audit = %v, error %v", audited, err)
				}
				if wantGap := !c.reported && !backendOnlyInstalledChange(pr); offer.HumanOnly != wantGap || wantGap &&
					(!strings.Contains(offer.Summary, head) || !strings.Contains(offer.Summary, pr.ReleaseTarget) || offer.InstalledGap == "") {
					t.Fatalf("gap offer for %v: %+v", wantGap, offer)
				}
				if offer.HumanOnly {
					// Each release of Fleet changes the version the hosts run: the same result keeps its id and time. Another
					// installation of the change is a new result, and the acceptance of the old one is refused.
					undo := errors.New("undo")
					person := e.app.peopleSnapshot().person(testOwnerEmail)
					err := e.app.store.Write(e.ctx, scopedRequest(e.ctx, e.app, person), []string{GLOBAL}, func(q *Request) error {
						next := *offer.Delivery
						offered := func() (deliveredTaskResult, error) {
							row, err := taskLoad(q, task)
							if err == nil {
								err = retainInstalledHumanOffer(q, row, next, offer.InstalledGap, deliveryActor)
							}
							if err == nil {
								row, err = taskLoad(q, task)
							}
							result, _ := deliveredTaskResultOf(row)
							return result, err
						}
						next.InstalledOn = []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261229.43"}, {Target: "pds18-native", Version: "1.261229.37"}}
						if same, err := offered(); err != nil || same.ResultID != offer.ResultID || !same.At.Equal(offer.At) {
							return fmt.Errorf("after a release: result %s at %s, want %s at %s (%v)", same.ResultID, same.At, offer.ResultID, offer.At, err)
						}
						next.ReleaseTarget = strings.Repeat("d", 40)
						if other, err := offered(); err != nil || other.ResultID == offer.ResultID {
							return fmt.Errorf("another installed revision kept the result %s (%v)", other.ResultID, err)
						}
						var stale *HTTPError
						if _, err := settleDeliveredResult(q, &contract.TaskSettleResultRequest{TaskId: task, ResultId: offer.ResultID}, false); !errors.As(err, &stale) || stale.Code != 409 {
							return fmt.Errorf("the old result was accepted: %v", err)
						}
						return undo
					})
					if !errors.Is(err, undo) {
						t.Fatalf("%s: %v", c.name, err)
					}
				}
				if c.contradicted {
					stale := offer.ResultID
					readback := newID()
					addTurn(readback, "succeeded", doc{"report": doc{"outcome": "succeeded", "summary": "Verified the installed revision.", "liveCheck": key}}, 4)
					call(t, "task_accept", doc{"taskId": task, "resultId": stale}, 409)
					offer = request()
					if offer.HumanOnly || offer.ExecutionID != publisher {
						t.Fatalf("readback should restore ordinary acceptance of the reportless publisher: %+v", offer)
					}
					if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
						row, err := taskLoad(q, task)
						if err != nil {
							return err
						}
						if review, err := visualReviewOf(q, row, offer); err != nil || review.design.ID != choice || !review.checked {
							return fmt.Errorf("a passing check did not lift the earlier failure: %+v, %v", review, err)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				if c.impact == "nonvisual" {
					reopened := offer.ResultID
					call(t, "task_reopen", doc{"taskId": task, "resultId": reopened}, 200)
					call(t, "task_request_acceptance", doc{"taskId": task}, 409)
					pending := call(t, "problem_get", doc{"cause": taskRecoveryCause(task, "delivery")}, 200)
					var reopenedProblem contract.ProblemGetReply
					if err := json.Unmarshal(jsonBytes(pending), &reopenedProblem); err != nil || reopenedProblem.Recovery == nil ||
						!slices.Contains(recoveryActionsEligible(reopenedProblem.Recovery.Actions), "retry") ||
						slices.Contains(recoveryActionsEligible(reopenedProblem.Recovery.Actions), "fail") {
						t.Fatalf("reopened installation has no safe recovery action: %v, %v", pending, err)
					}
					if strings.Contains(c.name, "fresh branch") {
						fenced := false
						before := e.app.fenceTaskPublishing
						e.app.fenceTaskPublishing = func(_ context.Context, id string) error {
							fenced = id == task
							return nil
						}
						t.Cleanup(func() { e.app.fenceTaskPublishing = before })
						retry := call(t, "problem_recover", doc{"id": reopenedProblem.Problem.Id, "action": "retry", "reason": "Continue the reopened work."}, 200)
						var base, sessionDirector, taskDirector, auditActor string
						if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT s.payload->>'startBaseBranch', s.directed_by, t.directed_by,
							(SELECT actor FROM audit_log WHERE target='task:'||t.id AND field='reopen_work' ORDER BY seq DESC LIMIT 1)
							FROM session s JOIN execution x ON x.session_id=s.id JOIN task t ON t.id=x.task_id WHERE x.id=$1`,
							retry["executionId"]).Scan(&base, &sessionDirector, &taskDirector, &auditActor); err != nil ||
							base != "main" || !fenced || sessionDirector != director || taskDirector != director || auditActor != testOwnerEmail {
							t.Fatalf("fresh worker branch, publishing fence or authority: %q, %t, director %q/%q actor %q, %v",
								base, fenced, sessionDirector, taskDirector, auditActor, err)
						}
						return
					}
					pr.Number += 100
					pr.HeadSHA = strings.Repeat("d", 40)
					pr.URL = fmt.Sprintf("https://github.com/%s/pull/%d", repo, pr.Number)
					if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
						row, err := taskLoad(q, task)
						if err != nil {
							return err
						}
						return retainTaskDelivery(q, row, pr, now)
					}); err != nil {
						t.Fatal(err)
					}
					offer = request()
					if !offer.HumanOnly || offer.ResultID == reopened || offer.Delivery.URL != pr.URL {
						t.Fatalf("a reopened PR blocked the replacement: %+v", offer)
					}
				}
				if c.name == "live check not run" {
					// The result needs a report and its publisher wrote none. The first check lacked a picture; the second passed in a
					// conversation of its own (T-FLT-1726). It is the report then, and the publisher stays the result. Looks that somebody
					// starts by hand, here between the two checks, change neither the result nor where the work goes on (T-FLT-1672).
					own, gap, seen, wrote, looker, look, again := newID(), newID(), newID(), newID(), newID(), newID(), newID()
					report := func(outcome, extra string) string {
						return `{"report":{"outcome":"` + outcome + `","summary":"Read back.","liveCheck":"` + key + `"` + extra + `}}`
					}
					const lacks = `,"liveCheckGap":"unavailable_evidence"`
					lifecycleSQL(t, e, `UPDATE task SET result_destination='Merged pull request in taskqorg/fleet and verification report',
						completion_requirements=completion_requirements||'{"requiredCapabilities":["browser"]}' WHERE id=$1`, task)
					lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by,payload) VALUES($1,$2,$3,$4,$5::text::jsonb)", own, task, project, director,
						string(jsonBytes(doc{"access": "read", "branch": false, "deliveryCheck": doc{"key": key, "source": sid, "reads": []string{}}})))
					lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by,payload) VALUES($1,$2,$3,$4,$5::text::jsonb)", looker, task, project, director,
						string(jsonBytes(doc{"access": "read", "branch": false})))
					looked := func(outcome string) string {
						return `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at,ended_at,data)
							SELECT $2,'agent_run','succeeded','confirmed',id,'` + looker + `',project_id,directed_by,now()-interval '2 minutes',now()-interval '1 minute',
								'{"report":{"outcome":"` + outcome + `","summary":"Looked."}}' FROM task WHERE id=$1`
					}
					addTurn(gap, "succeeded", doc{}, 12)
					addTurn(look, "succeeded", doc{}, 11)
					lifecycleSQL(t, e, "UPDATE execution SET session_id=$2 WHERE id=$1", look, looker)
					addTurn(seen, "succeeded", doc{}, 9)
					lifecycleSQL(t, e, "UPDATE execution SET data=$2::text::jsonb WHERE id=$1", gap, report("failed", lacks))
					lifecycleSQL(t, e, "UPDATE execution SET session_id=$2,data=$3::text::jsonb WHERE id=$1", seen, own, report("succeeded", ""))
					lifecycleSQL(t, e, `INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt)
						VALUES($1,$2,$3,$4,now()+interval '1 hour',1),($1,$2,$3,$5,now()+interval '1 hour',2)`, key, task, project, gap, seen)
					for _, r := range []struct{ name, change, id, value, want string }{
						{"passed", "UPDATE execution SET data=$2::text::jsonb WHERE id=$1", seen, report("succeeded", ""), publisher},
						{"passed before another look", looked("succeeded"), task, again, publisher},
						{"passed before a look that failed", looked("failed"), task, again, ""},
						{"passed after an earlier report of the builder", "UPDATE execution SET data=$2::text::jsonb WHERE id=$1", later, `{"report":{"outcome":"succeeded","summary":"Ready."}}`, publisher},
						{"passed before a later report of the builder", `WITH claimed AS (UPDATE question SET data=jsonb_set(data,'{designBuildExecution}',to_jsonb($2::text)) WHERE task_id=$1 AND data ? 'designBuildExecution')
							INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at,ended_at,data)
							SELECT $2,'agent_run','succeeded','confirmed',id,'` + sid + `',project_id,directed_by,now()-interval '2 minutes',now()-interval '1 minute',
								'{"report":{"outcome":"succeeded","summary":"Ready."}}' FROM task WHERE id=$1`, task, wrote, wrote},
						{"did not pass", "UPDATE execution SET data=$2::text::jsonb WHERE id=$1", seen, report("failed", lacks), ""},
						{"passed for another delivery", "UPDATE session SET payload=jsonb_set(payload,'{deliveryCheck,key}',to_jsonb($2::text)) WHERE id=$1", own, "another key", ""},
						{"was not admitted", "DELETE FROM task_delivery_verification WHERE execution_id=$1 AND verification_key=$2", seen, key, ""},
					} {
						undo := errors.New("undo")
						if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
							if err := exec(q, r.change, r.id, r.value); err != nil {
								return err
							}
							got, err := eligibleTaskResult(q, task, false, false, true, &pr)
							var refused *HTTPError
							if got.id != r.want || r.want != "" && err != nil || r.want == "" && (!errors.As(err, &refused) || refused.Code != 409) {
								return fmt.Errorf("the result is %q, want %q (%w)", got.id, r.want, err)
							}
							return undo
						}); !errors.Is(err, undo) {
							t.Errorf("the second check %s: %v", r.name, err)
						}
					}
					// Without a passed check, a look is the latest run. The check and the wake after a closed Problem go to the builder,
					// also from the second check's own conversation, whichever of the two conversations sorts first.
					for _, wake := range []bool{false, true} {
						undo := errors.New("undo")
						if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
							for _, change := range []string{"DELETE FROM task_delivery_verification WHERE task_id=$1",
								`INSERT INTO problem(id,cause,source,project_id,text,data,state) SELECT 'invented-'||id,'problem:invented:'||id,'direct',project_id,'Invented','{}','closed' FROM task WHERE id=$1`} {
								if err := exec(q, change, task); err != nil {
									return err
								}
							}
							if err := exec(q, "UPDATE execution SET data='{}' WHERE id IN ($1,$2)", gap, seen); err != nil {
								return err
							}
							if err := exec(q, looked("succeeded"), task, again); err != nil {
								return err
							}
							row, err := taskLoad(q, task)
							if err != nil {
								return err
							}
							latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &task})
							if err != nil || latest.ID != again {
								return fmt.Errorf("the latest run is %q, want the look (%w)", latest.ID, err)
							}
							var said string
							if wake {
								said, _, err = deliverProblemWake(q, now, db.TaskWake{ID: "problem-task:invented-" + task + ":0:" + task,
									SourceID: "invented-" + task, TaskID: &task, CreatedAt: now.Add(-5 * time.Minute)})
							} else {
								var run *agentExecution
								var proof db.TaskDeliveryResult
								if run, err = executionMaybe(q, again); err == nil {
									proof, err = q.db().TaskDeliveryProof(q.ctx(), task)
								}
								if err == nil {
									said, _, err = decideDeliveredTask(q, now, row, run, proof, pr, latest, false)
								}
							}
							if err != nil {
								return err
							}
							next, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &task})
							if err != nil || next.ID == again || next.ID == seen || deref(next.SessionID) != sid {
								return fmt.Errorf("the work went on in %q as %q, want the builder's %q: %s (%w)", deref(next.SessionID), next.ID, sid, said, err)
							}
							return undo
						}); !errors.Is(err, undo) {
							t.Errorf("work after a look, wake %t: %v", wake, err)
						}
					}
					if offer = request(); offer.HumanOnly || offer.ExecutionID != publisher {
						t.Fatalf("the passed check left the task without its result: %+v", offer)
					}
				}
				call(t, "task_accept", doc{"taskId": task, "resultId": offer.ResultID}, 200)
			})
		}
	})

	t.Run("turn of a task finished outside", func(t *testing.T) {
		for _, person := range []bool{false, true} {
			task, sid, run, turn := newID(), newID(), newID(), newID()
			lifecycleTask(t, e, task, sid, run, "succeeded")
			reason := finishingOutsideFleet + " (owner invented)"
			lifecycleSQL(t, e, "UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1", task, reason)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,wait_reason) VALUES($1,'agent_run','preparing','confirmed',$2,$3,$4,'placement')`, turn, task, sid, testOwnerEmail)
			lifecycleSQL(t, e, "INSERT INTO task_recovery(task_id,deadline,execution_id,turns,explicit_retry) VALUES($1,now()+interval '1 hour',$2,1,$3)", task, turn, person)
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				_, _, err := decideTaskAction(q, time.Now(), db.TaskWake{SourceID: task})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			var state, wait string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT e.state,t.wait_reason FROM execution e JOIN task t ON t.id=e.task_id WHERE e.id=$1", turn).Scan(&state, &wait); err != nil ||
				(state == "preparing") != person || wait != reason {
				t.Errorf("person %v: turn %s, task waits for %q, %v", person, state, wait, err)
			}
		}
	})

	// The clock of a recovery stands still while the task waits; it has no fixed number of turns.
	t.Run("recovery clock", func(t *testing.T) {
		// The rows of the earlier checks have no statistics yet (autovacuum comes after a minute), and without them the list
		// of stalls reads every run once for each task: 0.7 s instead of a few milliseconds for each read below.
		lifecycleSQL(t, e, "ANALYZE task, session, execution, problem")
		for _, c := range []struct {
			name              string
			deadline, clock   int  // minutes ago
			proofWait         int  // the task has waited for its delivery proof for these minutes; 0: it waits for a result
			delivered, queued bool // the proof is in; the recovery turn has no host yet
			started           int  // the recovery turn started these minutes ago
			withdrawn         int  // the recovery turn was withdrawn before its start these minutes ago
			left              int  // minutes left now
		}{
			{name: "no wait", deadline: 30, clock: 120, left: -30},
			{name: "turn waits for a host or quota", deadline: 30, clock: 60, queued: true, left: 30},
			{name: "turn started after its wait", deadline: 30, clock: 60, started: 20, left: 10},
			{name: "turn started and used its time", deadline: 30, clock: 60, started: 50, left: -20},
			{name: "turn withdrawn before its start", deadline: 30, clock: 60, withdrawn: 50, left: -20},
			{name: "turn withdrawn during the wait for proof", deadline: 30, clock: 60, withdrawn: 20, proofWait: 50, left: 30},
			{name: "waits for delivery proof", deadline: 30, clock: 120, proofWait: 50, left: 20},
			{name: "expired before the wait", deadline: 30, clock: 120, proofWait: 20, left: -30},
			{name: "delivery proof is in", deadline: 30, clock: 120, proofWait: 50, delivered: true, left: 20},
		} {
			now := time.Now()
			ago := func(minutes int) time.Time { return now.Add(-time.Duration(minutes) * time.Minute) }
			task, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, sid, run, "succeeded")
			reason := awaitingResult
			if c.proofWait > 0 {
				reason = awaitingDeliveryProof
			}
			lifecycleSQL(t, e, "UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1", task, reason)
			lifecycleSQL(t, e, "UPDATE task SET state_at=$2 WHERE id=$1", task, ago(c.proofWait))
			var turn *string
			if c.queued || c.started > 0 || c.withdrawn > 0 {
				turn = ptr(newID())
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,wait_reason) VALUES($1,'agent_run','preparing','confirmed',$2,$3,$4,'placement')`, *turn, task, sid, testOwnerEmail)
				lifecycleSQL(t, e, `UPDATE execution SET data=data||jsonb_build_object('createdAt',$2::bigint,'waitReason','placement','waitDetail','no host has room') WHERE id=$1`, *turn, ago(c.clock).UnixMilli())
			}
			if c.started > 0 {
				lifecycleSQL(t, e, "UPDATE execution SET state='running',wait_reason=NULL,started_at=$2 WHERE id=$1", *turn, ago(c.started))
			}
			if c.withdrawn > 0 { // an older row: no start and no end
				lifecycleSQL(t, e, "ALTER TABLE execution DISABLE TRIGGER USER")
				lifecycleSQL(t, e, "UPDATE execution SET state='cancelled',wait_reason=NULL,updated_at=$2 WHERE id=$1", *turn, ago(c.withdrawn))
				lifecycleSQL(t, e, "ALTER TABLE execution ENABLE TRIGGER USER")
			}
			err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if err := q.db().TaskRecoveryStart(q.ctx(), db.TaskRecoveryStartParams{TaskID: task, Deadline: ago(c.deadline)}); err != nil {
					return err
				}
				// The third turn of one episode.
				return q.db().TaskRecoveryAdmit(q.ctx(), db.TaskRecoveryAdmitParams{TaskID: task, ExecutionID: turn, Turns: 2})
			})
			if err != nil {
				t.Fatal(c.name, err)
			}
			lifecycleSQL(t, e, "UPDATE task_recovery SET deadline=$2,clock_at=$3 WHERE task_id=$1", task, ago(c.deadline), ago(c.clock))
			if c.delivered {
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					_, err := q.db().TaskDeliveryProofPut(q.ctx(), db.TaskDeliveryProofPutParams{TaskID: task, Proof: []byte(`{"stage":"installed","delivered":true}`), VerificationKey: task})
					return err
				}); err != nil {
					t.Fatal(c.name, err)
				}
			}
			// The minutes left now; the time the case itself has run may be missing from them.
			left := func() (left int, turns int32) {
				err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
					r, err := taskRecovery(q, task)
					rest := time.Until(r.Deadline)
					if want := time.Duration(c.left) * time.Minute; rest < want && rest > want-time.Since(now)-time.Second {
						rest = want
					}
					left, turns = int(rest.Round(time.Minute)/time.Minute), r.Turns
					return err
				})
				if err != nil {
					t.Fatal(c.name, err)
				}
				return left, turns
			}
			if got, turns := left(); got != c.left || turns != 3 {
				t.Errorf("%s: %d minutes left after turn %d, want %d after turn 3", c.name, got, turns, c.left)
			}
			if turn != nil && c.withdrawn == 0 {
				overdue, err := db.New(e.ownerStore.pool).TaskAutomaticOverdue(e.ctx, 100)
				if err != nil || slices.Contains(overdue, *turn) != (c.left < 0) {
					t.Errorf("%s: overdue turns %v, %v", c.name, overdue, err)
				}
			}
			// A turn that no host takes stands in the coordinator's list of stalls with its reason, and asks nobody.
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				view, err := workStallsView(q, &contract.WorkStallsViewRequest{})
				reason := ""
				for _, stall := range view.Stalls {
					if stall.TaskId == task {
						reason = stall.Kind + ": " + stall.Reason
					}
				}
				want := ""
				if c.queued {
					want = "preparing: No host assigned · no host has room"
				}
				if reason != want {
					t.Errorf("%s: stall %q, want %q", c.name, reason, want)
				}
				return err
			}); err != nil {
				t.Fatal(c.name, err)
			}
			// The task itself says the same, not Moving, on task_get and in the lists; a wait shorter than the stall
			// limit, a run on a host and another open run of the task are work. Risk: a task that no host takes looks busy.
			reads := func(step, state, reason string) {
				t.Helper()
				if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
					d, err := taskDetail(q, task)
					if err != nil {
						return err
					}
					sql, args, err := sqlTaskRows(rowFilter{}, taskGroups["none"], taskSorts["changed"], []string{task})
					rows, err := taskListRows(q, sql, args, err)
					if err != nil {
						return err
					}
					if len(rows) != 1 || d.Outcome == nil || rows[0].Outcome == nil {
						return fmt.Errorf("outcome %v, rows %+v", d.Outcome, rows)
					}
					for place, got := range map[string][3]string{"task_get": {d.Outcome.State, deref(d.Outcome.Reason), deref(d.WaitReason)},
						"list": {rows[0].Outcome.State, deref(rows[0].Outcome.Reason), deref(rows[0].WaitReason)}} {
						if got != [3]string{state, reason, reason} {
							t.Errorf("%s, %s: %s reads %q, want %s with %q twice", c.name, step, place, got, state, reason)
						}
					}
					return nil
				}); err != nil {
					t.Fatal(c.name, step, err)
				}
			}
			if c.queued {
				const none = "No host assigned · no host has room"
				reads("waits", "waiting", none)
				// Live heads a wait for a grant with permission, not capacity, and a defect on every route with a refusal.
				for _, w := range []struct{ code, defect, cause string }{
					{string(RefusalHostConcurrency), "false", "start_capacity"},
					{string(RefusalHostBrowserGrant), "false", "start_permission"},
					{string(RefusalHostBrowserGrant), "true", "start_refused"},
				} {
					lifecycleSQL(t, e, `UPDATE execution SET data=data||jsonb_build_object('placementDefect',$3::boolean,
						'dispatchPlacementWait',jsonb_build_object('code',$2::text,'detail','no host has room')) WHERE id=$1`, *turn, w.code, w.defect)
					if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
						view, err := readWorkStallsView(q, &contract.WorkStallsViewRequest{})
						i := slices.IndexFunc(view.Stalls, func(s contract.WorkStallRow) bool { return s.TaskId == task })
						if i < 0 || view.Stalls[i].Cause != w.cause {
							t.Errorf("%s: %+v is headed %+v, want %s", c.name, w, view.Stalls, w.cause)
						}
						return err
					}); err != nil {
						t.Fatal(c.name, err)
					}
				}
				lifecycleSQL(t, e, "UPDATE execution SET data=data-'placementDefect'-'dispatchPlacementWait' WHERE id=$1", *turn)
				other := newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,review_task_id,directed_by,started_at) VALUES($1,'agent_run','running','confirmed',$2,$3,now())`, other, task, testOwnerEmail)
				reads("a reviewer works", "moving", awaitingResult)
				lifecycleSQL(t, e, "DELETE FROM execution WHERE id=$1", other)
				lifecycleSQL(t, e, "UPDATE execution SET data=data||jsonb_build_object('createdAt',$2::bigint) WHERE id=$1", *turn, ago(9).UnixMilli())
				reads("waits for nine minutes", "moving", awaitingResult)
				lifecycleSQL(t, e, "UPDATE execution SET data=data||jsonb_build_object('createdAt',$2::bigint) WHERE id=$1", *turn, ago(c.clock).UnixMilli())
				lifecycleSQL(t, e, "UPDATE execution SET host_id='live-host' WHERE id=$1", *turn)
				reads("has a host", "moving", awaitingResult)
				lifecycleSQL(t, e, "UPDATE execution SET host_id=NULL WHERE id=$1", *turn)
			} else {
				reads("no run waits for a host", "moving", reason)
			}
			// The end of the wait keeps the time that was left, and so does a person's pause of ten minutes.
			for _, trigger := range []string{"pause", "resume"} {
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					_, err := taskTransition(q, task, trigger, "")
					return err
				}); err != nil {
					t.Fatal(c.name, err)
				}
				if got, _ := left(); got != c.left {
					t.Errorf("%s: %d minutes left after %s, want %d", c.name, got, trigger, c.left)
				}
				if trigger == "pause" && turn == nil && c.left > 0 {
					lifecycleSQL(t, e, "UPDATE task SET state_at=state_at-interval '10 minutes' WHERE id=$1", task)
					lifecycleSQL(t, e, "UPDATE task_recovery SET deadline=deadline-interval '10 minutes',clock_at=clock_at-interval '10 minutes' WHERE task_id=$1", task)
				}
			}
			if c.queued {
				// The end of a takeover gives the waiting turn one new window, without the time it has waited so far.
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					return q.db().TaskRecoveryExtend(q.ctx(), db.TaskRecoveryExtendParams{TaskID: task, Deadline: tstz(time.Now().Add(recoveryWindow))})
				}); err != nil {
					t.Fatal(c.name, err)
				}
				if got, _ := left(); got > int(recoveryWindow/time.Minute) {
					t.Errorf("%s: %d minutes left after a takeover, want one window", c.name, got)
				}
				// The withdrawn turn records its end, and a second stop does not move the deadline.
				var ends, deadlines [2]time.Time
				for i := range ends {
					if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
						_, err := requestExecutionStopWithPolicy(q, *turn, false, "superseded")
						return err
					}); err != nil {
						t.Fatal(c.name, err)
					}
					if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT x.ended_at,task_recovery_deadline(r) FROM task_recovery r JOIN execution x ON x.id=r.execution_id WHERE r.task_id=$1", task).Scan(&ends[i], &deadlines[i]); err != nil {
						t.Fatal(c.name, err)
					}
				}
				if !ends[0].Equal(ends[1]) || !deadlines[0].Equal(deadlines[1]) {
					t.Errorf("%s: a second stop moves the end %v and the deadline %v", c.name, ends, deadlines)
				}
				// No host takes the stop of a run that ended without one: the request settles it, and the pass settles one left pending.
				lifecycleSQL(t, e, "UPDATE execution SET state='failed' WHERE id=$1 AND host_id IS NULL", *turn)
				for _, settle := range []func() error{
					func() error {
						return e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
							rep, err := requestExecutionStopWithPolicy(q, *turn, false, "")
							if err == nil && rep.Stop.Detail != "already_finished" {
								t.Errorf("%s: the stop of a failed run answers %q", c.name, rep.Stop.Detail)
							}
							return err
						})
					},
					func() error { return reconcileStrandedCommands(e.ctx, e.app) },
				} {
					lifecycleSQL(t, e, "UPDATE command SET status='pending' WHERE execution_id=$1 AND kind='stop'", *turn)
					var status string
					if err := settle(); err != nil {
						t.Fatal(c.name, err)
					}
					if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT status FROM command WHERE execution_id=$1 AND kind='stop'", *turn).Scan(&status); err != nil || status != "stopped" {
						t.Errorf("%s: the stop of a run without a host is %s, %v", c.name, status, err)
					}
				}
				// The pass finds the open start commands by their own index, also under row security.
				if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
					if _, err := q.tx.Exec(q.ctx(), "SET LOCAL enable_seqscan=off"); err != nil {
						return err
					}
					rec := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
					sub := *q
					sub.tx = rec
					if _, err := sub.db().CommandsStranded(q.ctx(), nil); err != nil {
						return err
					}
					read := rec.by[rec.order[0]]
					plan, err := explainOne(q, read.sql, read.args)
					if err == nil && !strings.Contains(plan, "command_open_start") {
						t.Errorf("%s: the stranded commands are read without their index:\n%s", c.name, plan)
					}
					return err
				}); err != nil {
					t.Fatal(c.name, err)
				}
				lifecycleSQL(t, e, "UPDATE execution SET state='cancelled' WHERE id=$1", *turn)
				// The cancelled replacement is not billable work of the task.
				lifecycleSQL(t, e, "UPDATE execution SET project_id='specq' WHERE task_id=$1", task)
				reads := db.New(e.ownerStore.pool)
				runs, runsErr := reads.SpendConfigurationRuns(e.ctx, db.SpendConfigurationRunsParams{ProjectID: ptr("specq"), TaskIds: []string{task}, WinTo: time.Now().Add(time.Hour)})
				if runsErr != nil || len(runs) != 1 || runs[0].ID != run {
					t.Errorf("%s: runs of the task %v, %v; want only %s", c.name, runs, runsErr, run)
				}
			}
		}
		// A recovery turn admitted beside a recorded change starts on it, and a newer state of the change withdraws it. An open
		// draft is the task's own change, whatever its text says: the task waits for it and starts no turn.
		for _, c := range []struct{ name, outcome, stage string }{
			{"draft of a task whose text names the report-only rule", "The report-only pattern is not widened.", "pr_open"},
			{"failed checks", "Change the rule.", "pr_failed"},
		} {
			task, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, sid, run, "succeeded")
			lifecycleSQL(t, e, "UPDATE session SET project_id='specq' WHERE id=$1", sid)
			lifecycleSQL(t, e, "UPDATE execution SET project_id='specq' WHERE id=$1", run)
			lifecycleSQL(t, e, "UPDATE task SET project_id='specq',expected_outcome=$2 WHERE id=$1", task, c.outcome)
			put := func(q *Request, head string) error {
				_, err := q.db().TaskDeliveryProofPut(q.ctx(), db.TaskDeliveryProofPutParams{TaskID: task, ProjectID: ptr("specq"), VerificationKey: head, Proof: jsonBytes(deliverySnapPR{
					deliveryMergedPR: deliveryMergedPR{Repo: "taskqorg/specq", Number: 60, URL: "https://github.com/taskqorg/specq/pull/60", Branch: "fleet/" + sid, HeadSHA: head, Stage: c.stage}})})
				return err
			}
			step := func(head string) (disposition, turn, state string, allowed bool) {
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					if err := put(q, head); err != nil {
						return err
					}
					var err error
					if disposition, _, err = decideTaskAction(q, time.Now(), db.TaskWake{SourceID: task}); err != nil {
						return err
					}
					r, err := taskRecovery(q, task)
					if errors.Is(err, pgx.ErrNoRows) {
						return nil
					}
					if err != nil || r.ExecutionID == nil {
						return err
					}
					turn = *r.ExecutionID
					if allowed, _, err = taskAutomaticStartAllowed(q, turn); err != nil {
						return err
					}
					x, err := executionMaybe(q, turn)
					state = x.State
					return err
				}); err != nil {
					t.Fatal(c.name, err)
				}
				return disposition, turn, state, allowed
			}
			head := strings.Repeat("a", 40)
			disposition, turn, state, allowed := step(head)
			if c.stage == "pr_open" {
				if turn != "" {
					t.Errorf("%s: %s, turn %s", c.name, disposition, state)
				}
				continue
			}
			if state != "preparing" || !allowed {
				t.Errorf("%s: %s, turn %s, may start %v", c.name, disposition, state, allowed)
			}
			if _, again, state, allowed := step(head); again != turn || state != "preparing" || !allowed {
				t.Errorf("%s: after the next pass turn %s, may start %v", c.name, state, allowed)
			}
			if _, _, state, allowed := step(strings.Repeat("b", 40)); state == "preparing" && !allowed {
				t.Errorf("%s: a turn that can never start stays after a newer head", c.name)
			}
		}
		spent := db.TaskRecovery{Turns: 5, Progress: []string{"review:a"}}
		if got := recoveryBudgetStopReason(spent, []string{"review:a", "review:b"}); got != "" {
			t.Errorf("a turn with new progress ended the recovery: %s", got)
		}
		if recoveryBudgetStopReason(spent, []string{"review:a"}) == "" {
			t.Error("a turn without new progress goes on")
		}
	})

	// The nightly backup's own receipt sets the free disk space that the database host keeps.
	t.Run("nightly disk", func(t *testing.T) {
		dir := t.TempDir()
		for name, line := range map[string]string{
			"1797229133680179-55185ae7.receipt": "fleet-backup\tok\tday=2026-12-14 free_before_bytes=196436930560 free_lowest_sample_bytes=138995798016 free_after_bytes=152431411200 garage_additional_bytes=35721924608",
			"1798006428042418-677c7296.receipt": "fleet-backup\tok\tday=2026-12-23 free_before_bytes=107998275584 free_lowest_sample_bytes=100000000000 free_after_bytes=101000000000",
			"1797910428042418-0a7c7296.receipt": "fleet-backup\tok\tday=2026-12-22 free_before_bytes=195200000000 free_lowest_sample_bytes=160000000000 free_after_bytes=161000000000",
			"1797495689178212-1fb610ba.receipt": "fleet-backup\tfailed\tstage=garage_restore",
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(line+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// The odd night of 14 December has no kept backup any more.
		root := t.TempDir()
		for _, day := range []string{"2026-12-22", "2026-12-23"} {
			if err := os.MkdirAll(filepath.Join(root, day, "garage", "fleet"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() { databaseHostDisk.Store(nil) })
		if err := errors.Join(e.app.importBackupReceipts(e.ctx, dir), e.app.readNightlyDisk(e.ctx, "db", root)); err != nil {
			t.Fatal(err)
		}
		if floor, ok := placementDiskFloor("db", ptr(937e9)); !ok || floor != 35.2e9 {
			t.Errorf("floor %v, %v, want the largest dip of the nights that are kept", floor, ok)
		}
		if got := placementDiskRefusal("db", ptr(34e9), ptr(937e9)); got != "free disk 34.0 GB, below the 35.2 GB floor for new work, which the backup of 2026-12-22 took" {
			t.Error(got)
		}
		// At the floor nothing is refused, and another host does not keep the database host's floor.
		if got := placementDiskRefusal("db", ptr(35.2e9), ptr(937e9)) + placementDiskRefusal("other", ptr(34e9), ptr(937e9)); got != "" {
			t.Error(got)
		}
	})

	// A replan's text has no length limit: it can state the cut work and keep the owner's lines.
	// The methods of a purpose on one task set (catalogue_compare.go). A run has a sign per task: 2 scored 1 under the new
	// rubric version, 1 scored 0 under the old one, l the same but scored last, x failed, u unscored by its evaluator, - without a score.
	t.Run("comparable trials", func(t *testing.T) {
		for _, c := range []struct {
			name    string
			methods [][]string // runs, newest first
			want    string     // per method: comparable trials @ quality, failed trials, ! when a newer run gave no score, ? when scored but not compared
		}{
			{"same tasks", [][]string{{"2222"}, {"2222"}}, "4@1 4@1 of 4 tasks"},
			{"an old rubric version", [][]string{{"2222"}, {"1222"}}, "3@1 3@1 of 3 tasks"},
			{"failed, empty and missing scores", [][]string{{"2222"}, {"x2u-"}}, "1@1 1@1x1 of 1 tasks"},
			{"a method without shared tasks", [][]string{{"22222222---"}, {"22222222---"}, {"--------lll"}}, "8@1 8@1 0? of 8 tasks"},
			{"one task less for all, or one method less", [][]string{{"222222"}, {"222222"}, {"2-----"}}, "6@1 6@1 0? of 6 tasks"},
			{"both versions shared", [][]string{{"1122"}, {"1122"}}, "4@0.5 4@0.5 of 4 tasks"},
			{"nothing shared", [][]string{{"22--"}, {"---1"}}, "2@1 0? of 2 tasks"},
			{"an old pair first", [][]string{{"11--"}, {"11--"}, {"--22"}, {"--22"}}, "0? 0? 2@1 2@1 of 2 tasks"},
			{"an old pair scored again", [][]string{{"11--"}, {"ll--"}, {"--22"}, {"--22"}}, "0? 0? 2@1 2@1 of 2 tasks"},
			{"a newer run that failed", [][]string{{"xxxx", "2222"}, {"2222"}}, "4@1! 4@1 of 4 tasks"},
			{"every run failed", [][]string{{"xxxx", "x---"}, {"2222"}}, "0x4 4@1 of 4 tasks"},
			{"no score at all", [][]string{{"xx"}, {"--"}}, "0x2 0 of 0 tasks"},
		} {
			ev := &catalogueEvidence{reads: map[string]*experimentRead{}}
			group := map[int][]methodRun{}
			for m, runs := range c.methods {
				for i, signs := range runs {
					id := fmt.Sprintf("%d-%d", m, i)
					lab, read := &labExperiment{PrimaryEvaluator: ptr("human:quality:metric")}, &experimentRead{}
					for n, sign := range signs {
						task := fmt.Sprint("task", n)
						trial := &labRun{ID: id + task, State: "succeeded", Cell: &labCell{Example: task, Variant: "v"}}
						score := labScore{TrialIDs: []string{trial.ID}, Evaluator: "human:quality:metric", Form: "metric", EvaluatorVersion: "new", Value: json.RawMessage("1"), CreatedAt: now}
						switch sign {
						case 'x':
							trial.State = "failed"
						case '1', 'l':
							score.EvaluatorVersion, score.Value, score.CreatedAt = "old", json.RawMessage("0"), now.Add(-time.Hour)
							if sign == 'l' {
								score.CreatedAt = now.Add(time.Hour)
							}
						case 'u':
							score.Form, score.Value = "typed", json.RawMessage(`{"answer":"unscored","reason":"no answer"}`)
						}
						lab.Examples, read.trials = append(lab.Examples, labPin{ID: task}), append(read.trials, trial)
						if sign != '-' && sign != 'x' {
							read.scores = append(read.scores, score)
						}
					}
					ev.reads[id] = read
					group[m] = append(group[m], methodRun{exp: evidenceExperiment{db.CatalogueExperimentsRow{ID: id, Code: ptr(id)}, lab}, variant: "v"})
				}
			}
			ran, trials, tasks, err := compareRuns(nil, ev, group)
			got := ""
			for m := range c.methods {
				got += fmt.Sprint(len(trials[m]))
				if len(trials[m]) > 0 {
					got += fmt.Sprint("@", taskMean(trials[m]))
				}
				if ran[m].failed > 0 {
					got += fmt.Sprint("x", ran[m].failed)
				}
				if ran[m].newer != nil {
					got += "!"
				}
				if ran[m].apart {
					got += "?"
				}
				got += " "
			}
			if got += fmt.Sprintf("of %d tasks", tasks); err != nil || got != c.want {
				t.Errorf("%s: %s, want %s (%v)", c.name, got, c.want, err)
			}
		}
		// Both costs of a method are per trial and name their basis; a trial without a price makes the compared one a lower bound.
		method := labMethod{Pipeline: "invented.json"}
		lab := &labExperiment{PrimaryEvaluator: ptr("human:quality:metric"), Examples: []labPin{{ID: "a"}, {ID: "b"}}, Variants: []labVariant{{Label: "v", ConfigRef: methodDigest(method)}}}
		usd := func(basis contract.ResourceBasis, value float64) []contract.CostFigure {
			return []contract.CostFigure{{Basis: basis, Currency: ptr("USD"), Value: &value}}
		}
		for _, c := range []struct {
			second []contract.CostFigure
			want   string
		}{
			{usd(contract.ResourceBasisSubscription, 0.5), "{0 0.5} subscription, compared {0 0.5}"},
			{usd(contract.ResourceBasisMeasured, 0.5), "{0.25 0.25} measured, compared {0.25 0.25}"},
			{usd(contract.ResourceBasisEstimated, 0.5), "{0.25 0.25} estimated, compared {0.25 0.25}"},
			{nil, "unavailable, compared {0 0.25} at least"},
		} {
			read := &experimentRead{costs: map[string][]contract.CostFigure{"a": usd(contract.ResourceBasisSubscription, 0.5), "b": c.second}}
			scored := []scoredTrial{}
			for _, id := range []string{"a", "b"} {
				read.trials = append(read.trials, &labRun{ID: id, State: "succeeded", Cell: &labCell{Example: id, Variant: "v"}})
				scored = append(scored, scoredTrial{trial: read.trials[len(read.trials)-1], example: id, score: labScore{Value: json.RawMessage("1")}})
			}
			ev := &catalogueEvidence{exps: []evidenceExperiment{{db.CatalogueExperimentsRow{ID: "x", State: "done", Repeats: 1}, lab}}, reads: map[string]*experimentRead{"x": read}}
			a, err := methodAssessment(nil, ev, method)
			got := a.CostBasis
			if a.Cost != nil {
				got = fmt.Sprint(*a.Cost, " ", got)
			}
			var compared contract.MethodEvidence
			evidenceFigures(&compared, scored, read.costs)
			got += fmt.Sprint(", compared ", *compared.Cost)
			if compared.CostAtLeast != nil {
				got += " at least"
			}
			if err != nil || got != c.want {
				t.Errorf("cost %q, want %q (%v)", got, c.want, err)
			}
		}
	})

	t.Run("youtrack cards", func(t *testing.T) {
		const project, issues = "cards", 18
		if code, reply := e.callJSON(t, "POST", "/api/ops/project_create", doc{"id": project, "requestId": project, "content": doc{"contextFiles": []doc{{"path": "rules.md", "text": "Invented"}}, "settings": doc{
			"id": project, "name": "Invented", "contextFiles": []string{"rules.md"}}}}, e.ownerHeaders()); code != 200 {
			t.Fatal(code, reply)
		}
		lifecycleSQL(t, e, "INSERT INTO bot(id,project_id,director,revision) VALUES ('cards-pm',$1,$2,1)", project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
			VALUES ('cards-pm',1,'Invented','','pm','','','','',false,'{}')`)
		lifecycleSQL(t, e, `INSERT INTO trigger(id,bot_id,project_id,revision,name,preset_id,text,when_kind,enabled) VALUES ('cards-pm','cards-pm',$1,1,'Invented',$2,'','manual',true)`, project, youtrackPreset)
		lifecycleSQL(t, e, `INSERT INTO api_connection(id,name,provider,holder,payload) VALUES ('connection:youtrack','youtrack','youtrack',$1,$2)`, testOwnerEmail,
			jsonBytes(doc{"access": doc{"projects": []string{project}}, "intake": "all", "tools": []string{"projects", "issue_get", "issue_comments", "comment_add", "issues_search", "command"}}))
		lifecycleSQL(t, e, `INSERT INTO youtrack_binding(id,project_id,bot_id,instance,remote_project_id,remote_project_key,issue_ids,bot_user_id,reviewer_user_id,reviewer_person,token_sha256,started_ms,cursor_ms,notices_from)
			VALUES ('cards-pm',$1,'cards-pm','youtrack.invented','0-1','CRD','{}','1-1','1-2',$2,'',1,1,now()-interval '1 hour')`, project, testOwnerEmail)

		// The provider: issues 2-1.. of one project, their comments, and State Done.
		type card struct {
			resolved, updated int64
			comments          []string
		}
		cards := map[string]*card{}
		for i := 1; i <= issues; i++ {
			cards[fmt.Sprint("2-", i)] = &card{updated: 1}
		}
		beforeDone := func(string) {}
		open := youtrackOpen
		defer func() { youtrackOpen = open }()
		youtrackOpen = func(context.Context, *App, string) (youtrackCall, func(), error) {
			return func(_ context.Context, tool string, args any) contract.CallLine {
				in, _ := args.(map[string]string)
				id := "2-" + strings.TrimPrefix(strings.TrimPrefix(in["issue"], "CRD-"), "2-")
				var out any
				switch tool {
				case "handoff_identity":
					out = doc{"id": "1-1"}
				case "handoff_issue":
					c := cards[id]
					out = doc{"id": id, "idReadable": "CRD-" + strings.TrimPrefix(id, "2-"), "project": doc{"id": "0-1"}, "updated": c.updated, "resolved": nil}
					if c.resolved > 0 {
						out.(doc)["resolved"] = c.resolved
						out.(doc)["customFields"] = []doc{{"name": "State", "value": doc{"name": "Done"}}}
					}
				case "handoff_project_events":
					out = doc{"activities": []doc{}, "hasAfter": false}
				case "handoff_post_comment":
					cards[id].comments = append(cards[id].comments, in["text"])
					out = doc{"id": "4-1", "created": nowMs()}
				case "handoff_resolve":
					cards[id].resolved, cards[id].updated = nowMs(), nowMs()
					out = doc{}
				default:
					t.Errorf("unexpected YouTrack call %s", tool)
				}
				if tool == "handoff_issue" {
					beforeDone(id)
				}
				return contract.CallLine{Outcome: contract.CallOutcomeOk, Output: jsonBytes(out)}
			}, func() {}, nil
		}
		k := newWorkKit(e.app, func() time.Time { return time.Now().Add(time.Second) }, 1)
		settle := func() {
			t.Helper()
			for range 4 {
				if err := k.passQueue(e.ctx, kitQueueNamed(youtrackComments)); err != nil {
					t.Fatal(err)
				}
			}
		}
		reconcile := func() {
			t.Helper()
			if err := youtrackReconcile(e.ctx, e.app, time.Now()); err != nil {
				t.Fatal(err)
			}
			settle()
		}
		call := func(op string, body doc, want int) map[string]any {
			t.Helper()
			code, reply := e.callJSON(t, "POST", "/api/ops/"+op, body, e.ownerHeaders())
			if code != want {
				t.Fatalf("%s %v: %d %v, want %d", op, body, code, reply, want)
			}
			return reply
		}
		link := func(issue int, more doc) string {
			t.Helper()
			body := doc{"title": "Invented", "projectId": project, "youtrackIssue": fmt.Sprint("CRD-", issue)}
			maps.Copy(body, more)
			return call("task_create", body, 200)["id"].(string)
		}
		write := func(fn func(q *Request) error) {
			t.Helper()
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
				t.Fatal(err)
			}
		}
		accept := func(task, by string, basis acceptanceBasis) {
			t.Helper()
			write(func(q *Request) error { return acceptTaskResult(q, task, by, nil, basis) })
		}
		closing := func(issue int) (n int, last string) {
			for _, c := range cards[fmt.Sprint("2-", issue)].comments {
				if !strings.HasPrefix(c, "Fleet is tracking") {
					n, last = n+1, c
				}
			}
			return n, last
		}
		check := func(name string, issue int, closed bool, notices int, text string) {
			t.Helper()
			n, last := closing(issue)
			if got := cards[fmt.Sprint("2-", issue)].resolved > 0; got != closed || n != notices || !strings.Contains(last, text) {
				t.Errorf("%s: closed %v with %d closing notices, last %q; want closed %v, %d, %q", name, got, n, last, closed, notices, text)
			}
		}
		person := testOwnerEmail
		const clean, gap = "was accepted.", "ended with a gap"

		first := link(1, nil)
		if again := link(1, nil); again != first {
			t.Error("an open link did not return its task without the flag")
		}
		second := link(1, doc{"youtrackFollowUp": true})
		other := call("task_create", doc{"title": "Invented", "projectId": project}, 200)["id"].(string)
		call("task_update", doc{"taskId": other, "youtrackIssue": "CRD-1"}, 200)
		call("task_update", doc{"taskId": other, "youtrackIssue": "CRD-1"}, 200) // the same link again changes nothing
		call("task_update", doc{"taskId": other, "youtrackIssue": "CRD-2"}, 409)
		accept(first, person, acceptanceBasis{})

		// Check before the work kit closes the clean card. Unfinished work and recorded gaps stay off the list.
		long := "The page was not seen by owner@example.com. " + strings.Repeat("More words. ", 60)
		accept(link(3, nil), deliveryActor, acceptanceBasis{gap: true, gapDetail: long, policy: "Invented"})
		failed := link(4, nil)
		lifecycleSQL(t, e, "UPDATE task SET state='failed' WHERE id=$1", failed)
		unmerged := deliveryMergedPR{Number: 1, Repo: "gradus/invented", Branch: "fleet/invented", HeadSHA: strings.Repeat("a", 40), Stage: "closed"}
		lifecycleSQL(t, e, "INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3::text::jsonb,'')", failed, project,
			string(jsonBytes(deliverySnapPR{deliveryMergedPR: unmerged})))
		write(func(q *Request) error {
			task, err := taskLoad(q, failed)
			if err != nil {
				return err
			}
			return completeDeliveredWithGap(q, task, deliveredGap{kind: gapChangeClosed, detail: "The check never ran.", delivery: unmerged})
		})
		openPrimary := link(18, nil)
		accept(link(18, doc{"youtrackFollowUp": true}), person, acceptanceBasis{})
		forgotten := link(17, nil)
		accept(forgotten, person, acceptanceBasis{})
		write(func(q *Request) error {
			at := time.Now().Add(25 * time.Hour)
			s, err := readOperationsSignals(q, at, strPtr(project))
			if err != nil {
				return err
			}
			task, err := taskLoad(q, forgotten)
			if err != nil {
				return err
			}
			var stale []contract.Finding
			for _, f := range s.findings() {
				if f.Rule == "youtrack-stale-open" {
					stale = append(stale, f)
				}
			}
			if deref(task.Code) == "" || len(stale) != 1 || stale[0].Value != 1 || deref(stale[0].ProjectId) != project ||
				!strings.Contains(deref(stale[0].Text), deref(task.Code)) {
				t.Errorf("stale issues = %s, want only %s in %s", jsonBytes(stale), deref(task.Code), project)
			}
			return nil
		})

		accept(openPrimary, person, acceptanceBasis{})
		settle()
		check("two tasks still open", 1, false, 1, clean)
		accept(second, person, acceptanceBasis{})
		settle()
		check("one task still open", 1, false, 2, clean)
		accept(other, person, acceptanceBasis{})
		settle()
		check("the last task accepted", 1, true, 3, clean)
		call("task_create", doc{"title": "Invented", "projectId": project, "youtrackIssue": "CRD-1"}, 409)
		call("task_create", doc{"title": "Invented", "projectId": project, "youtrackFollowUp": true}, 400)

		// A failed task can still be retried or delivered, so it holds the issue; the notice names it.
		broken := link(13, nil)
		lifecycleSQL(t, e, "UPDATE task SET state='failed' WHERE id=$1", broken)
		accept(link(13, doc{"youtrackFollowUp": true}), person, acceptanceBasis{})
		settle()
		var code string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT code FROM task WHERE id=$1", broken).Scan(&code); err != nil {
			t.Fatal(err)
		}
		check("another task failed", 13, false, 1, code+" is not finished")

		// The plan whose summary is on the card keeps it open until its goal is confirmed, though its anchor has no card.
		anchor := call("task_create", doc{"title": "Invented", "projectId": project}, 200)["id"].(string)
		work := link(16, nil)
		record := func(revision int, evidence any) {
			t.Helper()
			lifecycleSQL(t, e, "INSERT INTO fplan_revision(task_id,project_id,revision,request_id,request,snapshot,recorded_by) VALUES($1,$2,$3::int,$3::text,'{}',$4::text::jsonb,'x')",
				anchor, project, revision, string(jsonBytes(doc{"taskId": anchor, "revision": revision, "goalVersion": 1, "goalEvidence": evidence, "requestSummary": true,
					"items": []doc{{"id": "WORK", "version": 1, "taskIds": []string{work}, "evidence": evidence}}})))
		}
		record(1, nil)
		lifecycleSQL(t, e, "INSERT INTO fplan_tracker(task_id,project_id,binding_id,issue_id,next_attempt_at) VALUES($1,$2,'cards-pm','2-16','9999-12-31')", anchor, project)
		accept(work, person, acceptanceBasis{})
		settle()
		check("the plan is not verified", 16, false, 1, "not confirmed: WORK, goal")

		// Quick successive changes of a plan join into one summary, sent after the last of them.
		write(func(q *Request) error {
			task, err := taskLoad(q, anchor)
			if err != nil {
				return err
			}
			for _, change := range []func() error{
				func() error { return wakeFplanTaskChange(q, task) },
				func() error { return queueFplanTracker(q, task, fplanSnapshot{RequestSummary: true}) },
				func() error { return wakeFplanTaskChange(q, task) },
			} {
				if err := change(); err != nil {
					return err
				}
				for wait, want := range map[time.Duration]int{time.Minute: 0, 3 * time.Minute: 1} {
					if due, err := fplanTrackerDue(q, time.Now().Add(wait), 16); err != nil || len(due) != want {
						t.Errorf("%d summaries due %s after a plan change, want %d (%v)", len(due), wait, want, err)
					}
				}
			}
			// The confirmed goal is told at once, before the issue is closed.
			if err := queueFplanTracker(q, task, fplanSnapshot{RequestSummary: true, Confirmed: true}); err != nil {
				return err
			}
			if due, err := fplanTrackerDue(q, time.Now(), 16); err != nil || len(due) != 1 {
				t.Errorf("%d summaries due once the goal is confirmed, want 1 (%v)", len(due), err)
			}
			return nil
		})

		// Work that ran after its check loses the confirmation: the item and the summary say why until it is checked again.
		checked := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,directed_by,started_at,ended_at,data)
			VALUES('cards-rerun','agent_run','succeeded','confirmed',$1,$2,$3,$4,$4,'{}')`, project, work, testOwnerEmail, checked.Add(time.Hour))
		for i, c := range []struct {
			at           time.Time
			status, want string
		}{
			{checked, "awaiting_work", "A work task ran again after the check of 2 January, 03:04 UTC"},
			{time.Now(), "confirmed", ""},
		} {
			record(2+i, doc{"outcome": "passed", "agreementVersion": 1, "checkedAt": c.at, "actor": testOwnerEmail})
			view := call("fplan_get", doc{"taskId": anchor, "history": true}, 200)["plans"].([]any)[0].(map[string]any)
			if shown := string(jsonBytes(view)); strings.Contains(shown, testOwnerEmail) || strings.Count(shown, `"actor":"Owner"`) != 4+2*i {
				t.Errorf("who checked the plan and its revisions: %s", shown)
			}
			item := view["current"].(map[string]any)["items"].([]any)[0].(map[string]any)
			summary, _ := view["summaryPreview"].(map[string]any)["always"].(string)
			if reason, _ := item["statusReason"].(string); item["status"] != c.status || reason != c.want ||
				!strings.Contains(summary, c.status+strings.TrimSuffix(" · "+c.want, " · ")+" · [work task]") {
				t.Errorf("work checked at %s shows %v and %q", c.at, item, summary)
			}
		}
		accept(link(16, doc{"youtrackFollowUp": true}), person, acceptanceBasis{})
		settle()
		check("the plan is confirmed", 16, true, 2, clean)

		for _, revision := range []int{3, 4} {
			call("fplan_apply", doc{"taskId": anchor, "requestId": newID(), "action": "report",
				"baseRevision": revision, "itemId": "WORK", "version": fmt.Sprint("invented-v", revision)}, 200)
			reconcile()
		}
		var problemID string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT min(id) FROM problem WHERE source=$1 HAVING count(*)=1 AND bool_and(state='open' AND data->>'revision'='5')`, youtrackAgreementSource).Scan(&problemID); err != nil {
			t.Fatalf("expected one agreement Problem refreshed to revision 5: %v", err)
		}
		record(6, nil) // WORK now awaits work, so this is a different discrepancy.
		reconcile()
		call("problem_update", doc{"id": problemID, "close": "fixed", "note": "Invented decision on revision 5"}, 200)
		reconcile()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM problem WHERE source=$1 AND state='open' AND data->>'revision'='6'`, youtrackAgreementSource).Scan(&problemID); err != nil {
			t.Fatalf("the earlier decision suppressed a different discrepancy: %v", err)
		}
		call("problem_update", doc{"id": problemID, "close": "fixed", "note": "Invented decision"}, 200)
		reconcile()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT min(id) FROM problem WHERE source=$1 HAVING count(*)=2 AND bool_and(state='closed')`, youtrackAgreementSource).Scan(&problemID); err != nil {
			t.Fatalf("agreement Problem reopened for the same observation: %v", err)
		}

		// Another task appears between the notice and State Done.
		late, added := link(2, nil), false
		beforeDone = func(id string) {
			if n, _ := closing(2); id == "2-2" && n == 1 && !added {
				added = true
				lifecycleSQL(t, e, "INSERT INTO task(id,project_id,title,state,directed_by) VALUES('late-task',$1,'Invented','queued',$2)", project, testOwnerEmail)
				lifecycleSQL(t, e, "INSERT INTO youtrack_follow_up(task_id,binding_id,issue_id,project_id) VALUES('late-task','cards-pm','2-2',$1)", project)
			}
		}
		accept(late, person, acceptanceBasis{})
		settle()
		beforeDone = func(string) {}
		check("a task linked just before State Done", 2, false, 1, clean)
		write(func(q *Request) error { return cancelTask(q, "late-task", "") })
		reconcile()
		check("the last open task cancelled", 2, false, 1, clean)

		// A gap on every path: one notice that names it, and the issue stays open.
		requires := func(issue int, requirements string) {
			t.Helper()
			task := link(issue, nil)
			lifecycleSQL(t, e, "UPDATE task SET completion_requirements=$2 WHERE id=$1", task, []byte(requirements))
			accept(task, deliveryActor, acceptanceBasis{policy: "Invented"})
		}
		requires(5, `{"liveCheck":"Read tomorrow's run"}`)
		requires(6, `{"acceptance":"human"}`)
		settle()
		reconcile()
		check("accepted with a gap", 3, false, 1, "The page was not seen by (address)")
		_, last := closing(3)
		quoted := strings.Split(last, "`")
		if strings.Contains(last, "example.com") || len(quoted) != 3 || len([]rune(quoted[1])) > youtrackGapLimit {
			t.Errorf("the gap notice is not limited: %q", last)
		}
		check("delivered with a gap", 4, false, 1, "The check never ran.")
		check("installed before its live check", 5, false, 1, "Read tomorrow's run")
		check("installed before a person's acceptance", 6, false, 1, gap)

		// A direct database change queues nothing; reconciliation does, for a task completed from notices_from on.
		for issue, set := range map[int]string{
			7:  "accepted_at=now(),accepted_by='x@invented',acceptance_evidence='{\"manual\":\"x\"}'",
			8:  "accepted_at=now(),accepted_by='x@invented',acceptance_evidence='{\"gap\":\"Not seen live.\"}'",
			9:  "accepted_at=now()-interval '2 hours',accepted_by='x@invented'",
			14: "accepted_at=now(),accepted_by='x@invented',acceptance_evidence='{\"manual\":\"x\"}',completion_requirements='{\"liveCheck\":\"Read the page\"}'",
			15: "accepted_at=now(),accepted_by='x@invented',acceptance_evidence='{\"manual\":\"x\"}',completion_requirements='{\"acceptance\":\"human\"}'",
		} {
			lifecycleSQL(t, e, "UPDATE task SET state='completed',"+set+" WHERE id=$1", link(issue, nil))
		}
		reconcile()
		reconcile()
		check("closed in the database", 7, true, 1, clean)
		check("closed in the database with a gap", 8, false, 1, "Not seen live.")
		check("closed in the database before its live check", 14, false, 1, "Read the page")
		check("closed in the database before a person's acceptance", 15, false, 1, "a person's acceptance")
		check("completed before the release", 9, false, 0, "")

		// A person closes the issue while its task is open.
		problems := func() (open, all, count int) {
			t.Helper()
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FILTER (WHERE state='open' AND severity='info'),count(*),coalesce(max(count),0) FROM problem WHERE source='youtrack-closed-early'").Scan(&open, &all, &count); err != nil {
				t.Fatal(err)
			}
			return open, all, count
		}
		early := link(10, nil)
		done := func(at int64) { cards["2-10"].resolved, cards["2-10"].updated = at, nowMs() }
		done(nowMs() + 1)
		reconcile()
		reconcile()
		if open, all, count := problems(); open != 1 || all != 1 || count != 1 {
			t.Errorf("closed early: %d open of %d Problems, count %d, want one", open, all, count)
		}
		var state string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM task WHERE id=$1", early).Scan(&state); err != nil || !openTask[state] {
			t.Errorf("closed early: task %q, %v", state, err)
		}
		done(0)
		reconcile()
		if open, _, _ := problems(); open != 0 {
			t.Error("the Problem stays open after the issue was reopened")
		}
		cards["2-11"].resolved = 1 // closed before its task was linked
		link(11, nil)
		ended := link(12, nil)
		cards["2-12"].resolved, cards["2-12"].updated = nowMs()+1, nowMs()
		reconcile()
		if open, _, _ := problems(); open != 1 {
			t.Errorf("%d open Problems, want one for the issue closed after its link", open)
		}
		write(func(q *Request) error { return cancelTask(q, ended, "") })
		reconcile()
		if open, _, _ := problems(); open != 0 {
			t.Error("the Problem stays open after its task ended")
		}
	})

	t.Run("offered file", func(t *testing.T) {
		const merged, installed = "merged", "installed"
		head, merge := strings.Repeat("a", 40), strings.Repeat("b", 40)
		at := func(minutes int) time.Time {
			return now.Add(time.Duration(minutes-60) * time.Minute).Truncate(time.Second)
		}
		// The publisher stores the required file, a later turn of its conversation reports nothing, then the change merges.
		offer := func(name, stage, check string) (task, publisher, file string) {
			task, publisher, file = newID(), newID(), newID()
			sid, first, tail, verifier := newID(), newID(), newID(), newID()
			project, host, repo, url := "specq", "github.com", "taskqorg/specq", "https://github.com/taskqorg/specq/pull/59"
			pr := deliveryMergedPR{Number: 59, Branch: "fleet/" + sid, HeadSHA: head, MergeSHA: merge, Stage: stage, Delivered: true,
				MergedAt: at(20).Format(time.RFC3339), DeliveredAt: at(20).Format(time.RFC3339)}
			if stage == installed {
				project, host, repo, url = "cs", "gitlab.ufobe.com", "gradus/cyprusbz", "https://gitlab.ufobe.com/gradus/cyprusbz/-/merge_requests/59"
				pr.DeliveredAt, pr.GitLab = at(25).Format(time.RFC3339), &gitLabInstallation{Policy: "p", Pipeline: 7}
			}
			pr.Repo, pr.URL = repo, url
			if name == "closed with a gap" {
				project = "fleetcloses"
			}
			requirements := doc{"visualImpact": "nonvisual"}
			if check != "" {
				requirements["liveCheck"] = check
			}
			lifecycleSQL(t, e, "INSERT INTO task(id,project_id,title,state,directed_by,completion_requirements) VALUES($1,$2,$3,'in_progress',$4,$5::text::jsonb)",
				task, project, name, testOwnerEmail, string(jsonBytes(requirements)))
			lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", sid, task, project, testOwnerEmail)
			run := func(id string, from, to int, data doc) {
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,task_id,session_id,project_id,directed_by,started_at,ended_at,data)
					VALUES($1,'agent_run','succeeded',$2,$3,$4,$5,$6,$7,$8::text::jsonb)`, id, task, sid, project, testOwnerEmail, at(from), at(to), string(jsonBytes(data)))
			}
			key := deliveryCheckKey(task, check, pr)
			published, last := doc{"report": doc{"outcome": "succeeded"}}, doc{}
			if strings.HasPrefix(name, "reported") { // T-PAH-14: the turn that merged reports, the publisher holds the file
				published, last = last, published
				lifecycleSQL(t, e, `UPDATE task SET result_destination='Reviewed pull request and verification report',
					completion_requirements=completion_requirements||'{"requiredCapabilities":["postgresql-fixture"]}' WHERE id=$1`, task)
			}
			run(first, 0, 1, doc{})
			run(publisher, 2, 10, published)
			run(tail, 11, 12, last)
			if check != "" {
				run(verifier, 30, 35, doc{"report": doc{"outcome": "succeeded", "liveCheck": key}})
				lifecycleSQL(t, e, "INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline) VALUES($1,$2,$3,$4,$5)", key, task, project, verifier, at(40))
			}
			lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,task_id,required,state)
				VALUES($1,$2,'prod','h',1,'text/plain','original.txt',$3,$4,true,'stored')`, file, project, publisher, task)
			if name == "closed with a gap" { // the required file is in another conversation, so it cannot be carried along
				otherSid := newID()
				lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", otherSid, task, project, testOwnerEmail)
				lifecycleSQL(t, e, "UPDATE execution SET session_id=$2 WHERE id=$1", first, otherSid)
				lifecycleSQL(t, e, "UPDATE artifact SET execution_id=$2 WHERE id=$1", file, first)
			}
			for _, a := range []struct{ target, field string }{{"publishing:" + repo, "publish_draft"}, {"forge:" + repo, "code-review"}} {
				lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,project_id,at,value) VALUES($1,'invented',$2,$3,$4,$5,$6::text::jsonb)", newID(), a.target, a.field, project, at(9),
					string(jsonBytes(doc{"sourceExecutionId": publisher, "host": host, "repo": repo, "number": 59, "branch": pr.Branch, "headSha": head,
						"taskId": task, "sessionId": sid, "independent": true})))
			}
			lifecycleSQL(t, e, "INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3::text::jsonb,$4)", task, project,
				string(jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: true})), key)
			if name == "closed with a gap" {
				return task, publisher, file
			}
			if name == "reported with its own file" { // T-FLT-893: the publisher holds none, an earlier run does
				lifecycleSQL(t, e, "UPDATE artifact SET execution_id=$2 WHERE id=$1", file, first)
				publisher, file = tail, newID()
				lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,task_id,required,state)
					VALUES($1,$2,'prod','h',1,'text/plain','own.txt',$3,$4,true,'stored')`, file, project, tail, task)
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				ok, err := reconcileTaskDelivery(q, task, pr)
				if err == nil && !ok {
					err = fmt.Errorf("no offer")
				}
				return err
			}); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return task, publisher, file
		}
		// A delivered task without its required file waits for a decision; Fleet never closes it by itself. Risk: the decision
		// to close it with the gap records no acceptance, and a task that depends on it stays queued for ever (T-FLT-1403).
		if code, reply := e.callJSON(t, "POST", "/api/ops/project_create", doc{"id": "fleetcloses", "requestId": "fleetcloses", "content": doc{"contextFiles": []doc{{"path": "rules.md", "text": "Invented"}}, "settings": doc{
			"id": "fleetcloses", "name": "Invented", "contextFiles": []string{"rules.md"}, "integration": doc{"mode": "pr", "autoAccept": true},
			"repos": []doc{{"id": "main", "remote": "git@gitlab.ufobe.com:gradus/cyprusbz.git", "forge": "gitlab", "defaultBranch": "main"}}}}}, e.ownerHeaders()); code != 200 {
			t.Fatal(code, reply)
		}
		for _, reopened := range []bool{false, true} { // a result that a person reopened stays rejected
			closed, _, _ := offer("closed with a gap", installed, "")
			want := "completed fleet:delivery t No eligible result"
			if reopened {
				want = "completed nobody f"
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,actor,target,field,project_id,at,value) SELECT $2,'invented','task:'||task_id,'result_reopened',project_id,now(),
					jsonb_build_object('delivery',proof) FROM task_delivery_result WHERE task_id=$1`, closed, newID())
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				_, _, err := decideTaskAction(q, time.Now(), db.TaskWake{SourceID: closed})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			var waits, problem, closure string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT t.state,p.id FROM task t,problem p WHERE t.id=$1 AND p.cause=$2 AND p.state='open'", closed, taskRecoveryCause(closed, "delivery")).Scan(&waits, &problem); err != nil || waits != "waiting" {
				t.Fatalf("missing file, reopened %v: %q, %v", reopened, waits, err)
			}
			if code, reply := e.callJSON(t, "POST", "/api/ops/problem_recover", doc{"id": problem, "action": "complete_with_gap", "reason": "Invented"}, e.ownerHeaders()); code != 200 {
				t.Fatalf("missing file, reopened %v: %d %v", reopened, code, reply)
			}
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT concat_ws(' ',state,coalesce(accepted_by,'nobody'),task_result_ready(id),acceptance_evidence->>'gap') FROM task WHERE id=$1", closed).Scan(&closure); err != nil ||
				!strings.HasPrefix(closure, want) {
				t.Errorf("closed with the gap, reopened %v: %q, %v", reopened, closure, err)
			}
		}
		_, _, foreign := offer("another task", merged, "")
		for _, c := range []struct {
			name, stage, check string
			change             string // SQL after the offer; $1 is the task
			ids                func(file string) []string
			want               int
		}{
			{name: "ends at the merge", stage: merged, want: 200},
			{name: "installed", stage: installed, want: 200},
			{name: "reported after the review", stage: merged, want: 200},
			{name: "reported after the review", stage: installed, want: 200},
			{name: "reported with its own file", stage: merged, want: 200},
			{name: "merged, with a site check", stage: merged, check: "Open the page", want: 200},
			{name: "installed, with a site check", stage: installed, check: "Open the page", want: 200},
			{name: "without the file", stage: merged, ids: func(string) []string { return []string{} }, want: 409},
			{name: "with a file of another task too", stage: merged, ids: func(f string) []string { return []string{f, foreign} }, want: 409},
			{name: "with a file of another run", stage: merged, want: 409, change: `UPDATE artifact SET execution_id=(SELECT id FROM execution WHERE task_id=$1 ORDER BY seq DESC LIMIT 1) WHERE task_id=$1`},
			{name: "file withdrawn", stage: merged, want: 409, change: `UPDATE artifact SET state='deleted',deleted_at=now() WHERE task_id=$1`},
			{name: "file replaced", stage: merged, want: 409, change: `WITH old AS (UPDATE artifact SET state='deleted',deleted_at=now() WHERE task_id=$1 RETURNING *)
				INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,task_id,required,state)
				SELECT id||'-new',project_id,scope,'other',size,media_type,name,execution_id,task_id,true,'stored' FROM old`},
			{name: "an earlier required file refused after the offer", stage: installed, want: 409, change: `UPDATE execution SET data='{"requiredArtifacts":["lost.txt"],"refusedArtifacts":[{"name":"lost.txt","at":"2026-12-01T00:00:00Z"}]}'
				WHERE id=(SELECT id FROM execution WHERE task_id=$1 ORDER BY seq LIMIT 1)`},
			{name: "not delivered, whatever the offer says", stage: merged, want: 409, change: `WITH offer AS (UPDATE task SET delivered_result=jsonb_set(delivered_result,'{delivery,delivered}','true') WHERE id=$1)
				UPDATE task_delivery_result SET proof=jsonb_set(proof,'{delivered}','false') WHERE task_id=$1`},
			{name: "another change delivered", stage: merged, want: 409, change: `UPDATE task_delivery_result SET proof=jsonb_set(proof,'{headSha}',to_jsonb(repeat('c',40))) WHERE task_id=$1`},
		} {
			task, publisher, file := offer(c.name, c.stage, c.check)
			var result, run string
			var files []string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT delivered_result->>'resultId',delivered_result->>'executionId',
				ARRAY(SELECT jsonb_array_elements_text(delivered_result->'artifactIds')) FROM task WHERE id=$1`, task).Scan(&result, &run, &files); err != nil || run != publisher || len(files) != 1 || files[0] != file {
				t.Fatalf("%s: offered run %s and files %v, %v; want %s and %s", c.name, run, files, err, publisher, file)
			}
			if c.change != "" {
				lifecycleSQL(t, e, c.change, task)
			}
			body := doc{"taskId": task, "resultId": result}
			if c.ids != nil {
				body["artifactIds"] = c.ids(file)
			}
			if c.want == 200 { // the task's own run does not reopen or judge its own work
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					q.person, q.agent = &Person{Email: testOwnerEmail, Owner: true}, "execution:"+run
					_, err := settleDeliveredResult(q, &contract.TaskSettleResultRequest{TaskId: task, ResultId: result}, true)
					return err
				}); err == nil || !strings.Contains(err.Error(), "cannot settle") {
					t.Errorf("%s: reopened by the run that did the work: %v", c.name, err)
				}
			}
			code, reply := e.callJSON(t, "POST", "/api/ops/task_accept", body, e.ownerHeaders())
			var accepted bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT accepted_at IS NOT NULL AND accepted_artifact_ids=ARRAY[$2::text] FROM task WHERE id=$1", task, file).Scan(&accepted); err != nil {
				t.Fatal(err)
			}
			if code != c.want || accepted != (c.want == 200) {
				t.Errorf("%s: answer %d %v, accepted %v, want %d", c.name, code, reply["message"], accepted, c.want)
			}
		}
	})

	// A YouTrack grant that lists its projects. Risk: an outside agent reads or changes an issue outside the list, by a
	// key, inside a command or in a search, or the list opens for a person the grant does not name.
	t.Run("youtrack projects of an outside agent", func(t *testing.T) {
		const project = "listed"
		if code, reply := e.callJSON(t, "POST", "/api/ops/project_create", doc{"id": project, "requestId": project, "content": doc{"contextFiles": []doc{{"path": "rules.md", "text": "Invented"}}, "settings": doc{
			"id": project, "name": "Invented", "contextFiles": []string{"rules.md"}}}}, e.ownerHeaders()); code != 200 {
			t.Fatal(code, reply)
		}
		tools := []string{}
		for _, tool := range hubYoutrackTools {
			tools = append(tools, tool.name)
		}
		lifecycleSQL(t, e, `INSERT INTO api_connection(id,name,provider,holder,payload) VALUES ('connection:youtrack','youtrack','youtrack',$1,$2) ON CONFLICT (id) DO UPDATE SET payload=excluded.payload`,
			testOwnerEmail, jsonBytes(doc{"access": doc{"projects": []string{"*"}}, "intake": "all", "tools": tools}))
		// The worker of coding-task asks for GitLab by provider. Risk: a project without it refuses every run, so no comparison starts.
		undo := errors.New("undo")
		if err := e.app.store.Write(e.ctx, scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail)), []string{GLOBAL}, func(q *Request) error {
			run, err := startRun(q, pipelineStartOptions{File: "coding-task.json", ProjectID: ptr(project)})
			if err != nil {
				return err
			}
			if err := run.selectStep(q, 0); err != nil {
				return err
			}
			if entry := run.entry(0); run.State != "running" || entry.ExecutionRef == nil {
				t.Errorf("a coding run in a project without GitLab: %s, %+v", run.State, entry.Problem)
			}
			// A local agent keeps YouTrack and gets no paid provider, whose calls name their project on the hub alone.
			for _, provider := range hubOnlyProviders {
				if err := apiConnectionPut(q, apiConnection{ID: "connection:own-" + provider, Name: "own-" + provider, Provider: provider, Holder: testOwnerEmail, Intake: "all", Access: connAccess{Projects: []string{"*"}}}); err != nil {
					return err
				}
			}
			if names, err := localAgentWanted(q, "invented-claude"); err != nil || !slices.Contains(names, "youtrack") || strings.Contains(strings.Join(names, " "), "own-") {
				t.Errorf("a local agent's connections: %v (%v)", names, err)
			}
			// The gateway refuses them to a personal token made before, and still serves them to a Fleet run.
			asked := []string{"youtrack"}
			for _, provider := range hubOnlyProviders {
				asked = append(asked, "own-"+provider)
			}
			for _, c := range []struct {
				run  mintRun
				want []string
			}{{mintRun{DirectedBy: ptr(testOwnerEmail), Personal: ptr("invented-codex")}, asked[:1]}, {mintRun{DirectedBy: ptr(testOwnerEmail), ProjectID: ptr(project)}, asked}} {
				grant, err := mintGrantFor(q, c.run, asked)
				if err != nil || grant.Token == nil {
					t.Fatalf("no token: %v", err)
				}
				snap, err := connSnapshot(q)
				if err != nil {
					return err
				}
				i := slices.IndexFunc(snap.Tokens, func(tok contract.GatewayRunToken) bool { return tok.Sha256 == sha256hex([]byte(*grant.Token)) })
				if i < 0 || !slices.Equal(snap.Tokens[i].Connections, c.want) {
					t.Errorf("the gateway serves a token (personal: %t) at %d of %s, want %v", c.run.Personal != nil, i, jsonBytes(snap.Tokens), c.want)
				}
			}
			return undo
		}); !errors.Is(err, undo) {
			t.Fatal(err)
		}
		sent, searched, moved, key := []string{}, "", false, "BBB"
		open, download := youtrackOpen, youtrackDownload
		defer func() { youtrackOpen, youtrackDownload = open, download }()
		youtrackOpen = func(context.Context, *App, string) (youtrackCall, func(), error) {
			return func(_ context.Context, tool string, args any) contract.CallLine {
				in, _ := jsonAs[map[string]any](jsonBytes(args))
				var out any = doc{}
				switch tool {
				case "projects":
					out = []doc{{"id": "0-1", "shortName": "AAA"}, {"id": "0-2", "shortName": "BBB"}, {"id": "0-3", "shortName": "CCC"}}
				case "handoff_issue": // AAA-9 has moved to CCC
					id, home := "2-1", map[string]string{"AAA-1": "0-1", "BBB-1": "0-2"}[in["issue"].(string)]
					out = doc{"id": id, "idReadable": in["issue"], "project": doc{"id": firstString(home, "0-3")}}
				case "handoff_project":
					out = doc{"id": in["project"], "shortName": key}
				case "outside_issues_search":
					if searched = in["query"].(string); strings.Contains(searched, "Executor") {
						return contract.CallLine{Outcome: contract.CallOutcomeError, Status: 400}
					}
					rows := []doc{{"idReadable": "BBB-1", "project": doc{"id": "0-2"}}}
					if moved {
						rows = append(rows, doc{"idReadable": "CCC-1", "project": doc{"id": "0-3"}})
					}
					out = rows
				case "outside_issue_comments":
					rows := []doc{}
					for i := range 51 { // the last one is on the second page
						rows = append(rows, doc{"id": fmt.Sprint("4-", i), "issue": doc{"project": doc{"id": "0-1"}}, "attachments": []doc{{"id": fmt.Sprint("9-", i), "size": 9}}})
					}
					out = rows[int(in["skip"].(float64)):min(int(in["skip"].(float64))+50, 51)]
				case "outside_issue_get":
					out = doc{"customFields": []doc{{"name": "State", "$type": "StateIssueCustomField"}, {"name": "Assignee", "$type": "SingleUserIssueCustomField"}, {"name": "Fix versions", "$type": "MultiVersionIssueCustomField"}},
						"attachments": []doc{{"id": "8-1", "size": 9}, {"id": "8-2", "size": agentHubMaxArtifactBytes + 1}}}
				default:
					sent = append(sent, tool+" "+string(jsonBytes(args)))
				}
				return contract.CallLine{Outcome: contract.CallOutcomeOk, Status: 200, Output: jsonBytes(out)}
			}, func() {}, nil
		}
		youtrackDownload = func(_ context.Context, _ *App, _, issue, attachment, dir string) contract.CallLine {
			sent = append(sent, "download "+attachment)
			file := filepath.Join(dir, "note.txt")
			if err := os.WriteFile(file, []byte(issue+" "+attachment), 0o600); err != nil {
				t.Error(err)
			}
			return contract.CallLine{Outcome: contract.CallOutcomeOk, Status: 200, Output: jsonBytes(doc{"path": file, "name": "note.txt", "mimeType": "text/plain", "bytes": 9})}
		}
		ask := func(scope doc, people []string, want int) map[string]any {
			t.Helper()
			code, reply := e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": project, "requestId": newID(), "kind": "youtrack", "level": "write", "scope": scope, "people": people, "reason": "Invented"}, e.ownerHeaders())
			if code != want {
				t.Fatalf("ask %v for %v: %d %v, want %d", scope, people, code, reply, want)
			}
			return reply
		}
		owner := []string{testOwnerEmail}
		ask(doc{"youtrackProjects": []string{}}, owner, 400)
		ask(doc{"youtrackProjects": []string{"*"}}, owner, 400)
		ask(doc{"youtrackProjects": []string{"AAA"}}, nil, 400)
		grant := ask(doc{"youtrackProjects": []string{"bbb", "AAA"}}, owner, 200)
		auth := &hubAuthContext{person: e.app.peopleSnapshot().person(testOwnerEmail), connID: "listed", session: outsideSessionPrefix + "listed/1"}
		// A request of an outside session names that session on the grant and on its card, not the person it works for.
		lifecycleSQL(t, e, `INSERT INTO oauth_client(client_id,client_name,redirect_uris) VALUES ('asks-client','fixture',ARRAY['http://localhost/callback'])`)
		lifecycleSQL(t, e, `INSERT INTO agent_connection(id,person_email,label,client_id,client_claim,run_token_id) VALUES ('asks',$1,'Invented agent','asks-client','fixture','')`, testOwnerEmail)
		session := &hubFleetCall{auth: &hubAuthContext{person: auth.person, connID: "asks"}, sessionID: "ms_asks.signature", started: time.Now()}
		if out, err := e.app.dispatchHubFleetOp(e.ctx, httptest.NewRequest("POST", "/mcp", nil), session, "access_grant_ask", jsonBytes(doc{"projectId": project, "requestId": newID(), "kind": "youtrack", "level": "read",
			"scope": doc{"youtrackProjects": []string{"CCC"}}, "people": owner, "reason": "Invented"})); err != nil {
			t.Error(err)
		} else {
			card := jsonPathString(jsonBytes(out.result), "questionId")
			if by := jsonPathString(jsonBytes(out.result), "askedBy"); !strings.HasPrefix(by, "Session for ") {
				t.Errorf("access_grant_ask names %q", by)
			}
			for op, body := range map[string]doc{"access_grants": {"projectId": project}, "questions_list": {"questionId": card}, "entity_card": {"kind": "question", "id": card}} {
				if _, reply := e.callJSON(t, "POST", "/api/ops/"+op, body, e.ownerHeaders()); !strings.Contains(string(jsonBytes(reply)), `"Session for `+signatureWord(auth.person.Name, signatureLetters)+`"`) {
					t.Errorf("the request of an outside session in %s: %s", op, jsonBytes(reply))
				}
			}
			if code, reply := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": card, "answer": approvalNo}, e.ownerHeaders()); code != 200 {
				t.Error(code, reply)
			}
		}
		call := func(tool string, args doc) (string, error) {
			args["projectId"] = project
			site, hub := browserOrigin, e.app.agentHubOrigin // the record opens on the site: the Hub's address has no pages
			browserOrigin, e.app.agentHubOrigin = "https://site.invented.test", "https://hub.invented.test"
			out, err := e.app.dispatchHubYoutrackTool(e.ctx, auth, tool, jsonBytes(args))
			browserOrigin, e.app.agentHubOrigin = site, hub
			if line := "— [Session for unnamed](https://site.invented.test/executions/" + out.recordID + `)"`; err == nil && (out.recordID != "") != strings.Contains(strings.Join(sent, "\n"), line) {
				t.Errorf("%s reached YouTrack without its signature and record %q: %v", tool, out.recordID, sent)
			}
			return string(jsonBytes(out.result)), err
		}
		if _, err := call("projects", doc{}); err == nil {
			t.Error("a grant the owner has not approved serves")
		}
		if code, reply := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": grant["questionId"], "answer": approvalYes}, e.ownerHeaders()); code != 200 {
			t.Fatal(code, reply)
		}
		k := newWorkKit(e.app, func() time.Time { return time.Now().Add(time.Second) }, 1)
		for range 3 {
			if err := k.passQueue(e.ctx, kitQueueNamed("access-work")); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := call("projects", doc{}); err != nil || got != `[{"project":"AAA","level":"write"},{"project":"BBB","level":"write"}]` {
			t.Errorf("granted projects %s, %v", got, err)
		}
		// An outside agent tests a ready grant that it may use; it never gives the rights again.
		lifecycleSQL(t, e, `INSERT INTO agent_connection(id,person_email,label,client_id,client_claim,run_token_id) VALUES ('asks-unnamed','agents@trial.test','Invented agent','asks-client','fixture','')`)
		unnamed := e.app.peopleSnapshot().person("agents@trial.test") // full access, but the grant does not name it
		for _, c := range []struct {
			by     *Person
			conn   string
			body   doc
			status int
		}{{auth.person, "asks", doc{}, 200}, {auth.person, "asks", doc{"provision": true}, 403}, {unnamed, "asks-unnamed", doc{}, 404}} {
			c.body["projectId"], c.body["grant"] = project, grant["id"]
			hub, status := &hubFleetCall{auth: &hubAuthContext{person: c.by, connID: c.conn}, sessionID: "ms_asks.signature", started: time.Now()}, 200
			out, err := e.app.dispatchHubFleetOp(e.ctx, httptest.NewRequest("POST", "/mcp", nil), hub, "access_grant_check", jsonBytes(c.body))
			if err != nil {
				status, _, _ = errorAnswer(err)
			}
			if status != c.status {
				t.Errorf("access_grant_check %v by the agent of %s: %d %s (%v), want %d", c.body, c.by.Email, status, jsonBytes(out.result), err, c.status)
			}
		}
		for _, c := range []struct {
			name, tool string
			args       doc
			sent, got  string // what reached YouTrack, or the reply
		}{
			{"a comment", "comment_add", doc{"issue": "AAA-1", "text": "Invented"}, `handoff_post_comment {"issue":"2-1","text":"Invented\n\n— [`, ""},
			{"a new issue", "issue_create", doc{"youtrackProject": "BBB", "summary": "Invented"}, `outside_issue_create {"boundProject":"0-2","summary":"Invented","description":"— [`, ""},
			{"fields", "command", doc{"issue": "BBB-1", "query": "state {In Progress} Assignee Unassigned"},
				`"customFields":[{"name":"State","$type":"StateIssueCustomField","value":{"name":"In Progress"}},{"name":"Assignee","$type":"SingleUserIssueCustomField","value":null}]`, ""},
			{"a move behind a field stays a field value", "command", doc{"issue": "AAA-1", "query": "State Done project CCC"}, `"value":{"name":"Done project CCC"}`, ""},
			{"a search", "issues_search", doc{"youtrackProject": "BBB", "query": "Invented"}, "", `[{"idReadable":"BBB-1","project":{"id":"0-2"}}]`},
			{"an attachment", "attachment_get", doc{"issue": "AAA-1", "attachment": "8-1"}, "download 8-1", `"content":"AAA-1 8-1"`},
			{"an attachment of a comment", "attachment_get", doc{"issue": "AAA-1", "attachment": "9-50"}, "download 9-50", `"content":"AAA-1 9-50"`},
			{"an attachment of another issue", "attachment_get", doc{"issue": "AAA-1", "attachment": "7-1"}, "", ""},
			{"a large attachment", "attachment_get", doc{"issue": "AAA-1", "attachment": "8-2"}, "", ""},
			{"another project", "issue_get", doc{"issue": "CCC-1"}, "", ""},
			{"another project's comments", "issue_comments", doc{"issue": "CCC-1"}, "", ""},
			{"another project under a granted name", "issue_update", doc{"youtrackProject": "AAA", "issue": "CCC-1", "summary": "Invented"}, "", ""},
			{"a moved issue", "comment_add", doc{"issue": "AAA-9", "text": "Invented"}, "", ""},
			{"a moved issue's attachment", "attachment_get", doc{"issue": "AAA-9", "attachment": "8-1"}, "", ""},
			{"a command on another project", "command", doc{"issue": "CCC-1", "query": "State Done"}, "", ""},
			{"a move", "command", doc{"issue": "AAA-1", "query": "move to project CCC"}, "", ""},
			{"a link", "command", doc{"issue": "AAA-1", "query": "relates to CCC-1"}, "", ""},
			{"a field of many values", "command", doc{"issue": "AAA-1", "query": "Fix versions 1"}, "", ""},
			{"a search of another project", "issues_search", doc{"youtrackProject": "CCC"}, "", ""},
			{"a search of no project", "issues_search", doc{"query": "Invented"}, "", ""},
			{"an issue in another project", "issue_create", doc{"youtrackProject": "CCC", "summary": "Invented"}, "", ""},
		} {
			sent = nil
			got, err := call(c.tool, c.args)
			if (err == nil) != (c.sent+c.got != "") || c.sent == "" && len(sent) > 0 || !strings.Contains(strings.Join(sent, "\n"), c.sent) || !strings.Contains(got, c.got) {
				t.Errorf("%s: sent %v, reply %s, error %v", c.name, sent, got, err)
			}
		}
		for query, want := range map[string]string{
			"":                      "project: {BBB}",
			"sort by: updated desc": "project: {BBB} sort by: updated desc",
			"login or page":         `project: {BBB} and ("login" "or" "page")`,
			"project: bbb #Unresolved\nState: {In Progress}, -Done sort by: updated desc": "project: {BBB} and (#Unresolved State: {In Progress}, -Done) and sort by: updated desc",
			"updated: 2026-12-01..2026-12-24 Type: or":                                    "project: {BBB} and (updated: 2026-12-01 .. 2026-12-24 Type: {or})",
			"updated: 2026-12-01 .. 2026-12-24 login":                                     `project: {BBB} and (updated: 2026-12-01 .. 2026-12-24 "login")`,
			"don't cafe\u0301 State: {Won't fix}":                                         "project: {BBB} and (\"don't\" \"cafe\u0301\" State: {Won't fix})",
			"login project: BBB page State: {Open} new":                                   `project: {BBB} and ("login" "page" State: {Open} "new")`,
			"State: In Progress":                                                          "", "State: Open, In Progress": "", "State: Won't fix": "", "Type: a..b": "", "updated: 2026-12-01 ..": "", "updated: 2026 .. or": "", "'a'": "",
			"вход BBB-1": `project: {BBB} and ("вход" "BBB-1")`,
			"(a)":        "", "a)": "", `"a)"`: "", "{a)}": "", "State: {a)}": "", "State: {a": "", "State: a}": "", `"a`: "", "a\\": "", "a, b": "",
			"project: CCC": "", "project: BBB, CCC": "", "project: -BBB": "", "#Invented": "", "#{Invented}": "", "tag: Invented": "", "saved search: Invented": "",
			"relates to: CCC-1": "", "links: CCC-1": "", "has: links": "", "sort by: votes": "", "a // b": "", "a*": "", "issue id: CCC-1": "",
		} {
			searched = ""
			if _, err := call("issues_search", doc{"youtrackProject": "BBB", "query": query}); searched != want || (err == nil) != (want != "") {
				t.Errorf("search %q: sent %q, %v, want %q", query, searched, err, want)
			}
		}
		var refused *HTTPError
		if _, err := call("issues_search", doc{"youtrackProject": "BBB", "query": "Executor: Agent"}); !errors.As(err, &refused) || refused.Code != 400 || !strings.Contains(refused.Msg, "youtrack_issue_get") {
			t.Errorf("a search YouTrack does not accept: %v, want 400 with a hint", err)
		}
		key = "DDD"
		if _, err := call("issues_search", doc{"youtrackProject": "BBB"}); err == nil {
			t.Error("a search ran after the key of the project had changed")
		}
		key, moved = "BBB", true
		if got, err := call("issues_search", doc{"youtrackProject": "BBB"}); err == nil || got != "null" {
			t.Errorf("a page with a row of another project: %s, %v", got, err)
		}
		lifecycleSQL(t, e, `UPDATE access_grant SET payload=jsonb_set(payload,'{people}','["member@trial.test"]') WHERE id=$1`, grant["id"])
		if _, err := call("issue_get", doc{"issue": "AAA-1"}); err == nil {
			t.Error("a grant serves a person it does not name")
		}
	})

	t.Run("Meshy v2 preflight is audited outside v1 health", func(t *testing.T) {
		const project, agent = "specq", "meshy-preflight-agent"
		const token = "run-token:" + agent
		const connection = "meshy-preflight-fixture"
		for _, raw := range []json.RawMessage{
			json.RawMessage(`{"projectId":"fleet","connection":"meshy","tool":"balance","meshyV2Read":true,"arguments":{"jobId":"abcd"},"arguments":{}}`),
			json.RawMessage(`{"projectId":"fleet","connection":"meshy","tool":"image_to_3d","meshyV2Read":true,"meshyV2Read":false,"arguments":{}}`),
		} {
			_, err := e.app.dispatchHubConnection(e.ctx, nil, hubConnectionCall, raw)
			status, message, _ := errorAnswer(err)
			if status != 400 || message != "The Meshy v2 check received an unknown or repeated field" {
				t.Fatalf("ambiguous request reached dispatch: %d %s", status, message)
			}
		}
		lifecycleSQL(t, e, `INSERT INTO oauth_client(client_id,client_name,redirect_uris) VALUES ('meshy-preflight-client','fixture',ARRAY['http://localhost/callback'])`)
		lifecycleSQL(t, e, `INSERT INTO agent_connection(id,person_email,label,client_id,client_claim,run_token_id) VALUES ($1,$2,'fixture','meshy-preflight-client','fixture',$3)`, agent, testOwnerEmail, token)
		auth := &hubAuthContext{person: e.app.peopleSnapshot().person(testOwnerEmail), connID: agent}
		ctx, span := obs.Start(e.ctx, "meshy-preflight-audit", obs.KindInternal)
		defer span.End(nil)
		write := func(f func(q *Request) error) {
			t.Helper()
			if err := e.app.store.Write(ctx, nil, nil, f); err != nil {
				t.Fatal(err)
			}
		}
		write(func(q *Request) error {
			return runTokenPut(q, runToken{ID: token, Sha256: agent, DirectedBy: ptr(testOwnerEmail), Personal: ptr(agentHubTokenPrefix + agent), CreatedAt: jsonBytes(nowMs())})
		})
		lifecycleSQL(t, e, `INSERT INTO api_connection(id,name,provider,payload) VALUES ('connection:meshy-preflight-fixture',$1,'meshy','{"intake":"all","tools":["balance"]}')`, connection)
		at := nowMs() - 10000
		record := func(call string, succeeded, preflight, hubFirst bool) {
			at += 100
			outcome, status, code := contract.CallOutcomeError, int64(502), ptr("provider-unreachable")
			if succeeded {
				outcome, status, code = contract.CallOutcomeOk, 200, nil
			}
			hub := func() {
				write(func(q *Request) error {
					return insertHubToolRun(q, auth, "", hubConnectionCall, hubToolOutcome{
						callID: call, sharedRow: true, connection: connection, providerTool: "balance", projectID: ptr(project),
						outcome: outcome, status: status, errorCode: code, meshyV2Read: preflight,
						decision: obs.HTTPDecision(int(status), nil),
					}, at, 5)
				})
			}
			gateway := func() {
				write(func(q *Request) error {
					line := contract.CallLine{CallId: call, TokenSha256: ptr(agent), ExecutionId: ptr(""),
						Connection: connection, Tool: "balance", Status: status, Outcome: outcome, ErrorCode: code, StartedAt: at, Ms: 5,
						DecisionVersion: new(int64(obs.DecisionVersion))}
					if preflight {
						line.MeshyV2Read = ptr(true)
					}
					_, err := connRecord(q, line)
					return err
				})
			}
			if hubFirst {
				hub()
				gateway()
			} else {
				gateway()
				hub()
			}
		}
		readHealth := func() (db.AccessLastCallsRow, string) {
			t.Helper()
			var row db.AccessLastCallsRow
			var tokenHealth string
			err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				health, err := q.db().AccessLastCalls(q.ctx(), db.AccessLastCallsParams{
					Names: []string{connection}, Split: true, CallerCodes: []string{"provider-unreachable"}, NonHealthCodes: []string{},
				})
				if err != nil {
					return err
				}
				if len(health) != 1 {
					return fmt.Errorf("expected one health row, got %d", len(health))
				}
				row = health[0]
				run, err := runTokenMaybe(q, token)
				if err != nil {
					return err
				}
				if run == nil {
					return errors.New("fixture token disappeared")
				}
				tokenHealth = string(jsonBytes(run.Calls[connection]))
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			return row, tokenHealth
		}
		var failedV1, failedV2 []string
		for _, hubFirst := range []bool{false, true} {
			succeeded := !hubFirst
			v1 := newID()
			record(v1, succeeded, false, false)
			if !succeeded {
				failedV1 = append(failedV1, v1)
			}
			before, tokenBefore := readHealth()
			want := "failed"
			if succeeded {
				want = "succeeded"
			}
			if before.LastID != "call:"+v1 || before.HealthState != want || tokenBefore == "{}" {
				t.Fatalf("missing v1 baseline: %+v, token %s", before, tokenBefore)
			}
			for _, v2Succeeded := range []bool{false, true} {
				v2 := newID()
				record(v2, v2Succeeded, true, hubFirst)
				after, tokenAfter := readHealth()
				if after != before || tokenAfter != tokenBefore {
					t.Errorf("v2 changed ordinary health: %+v -> %+v, token %s -> %s", before, after, tokenBefore, tokenAfter)
				}
				if !v2Succeeded {
					failedV2 = append(failedV2, v2)
				} else {
					var audited int
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution e JOIN execution_spend s ON s.execution_id=e.id
						WHERE e.id='call:'||$1 AND e.project_id=$2 AND s.connection=$3 AND e.state='succeeded'
						AND e.data->'meshyV2Read'='true'::jsonb`, v2, project, connection).Scan(&audited); err != nil || audited != 1 {
						t.Errorf("expected one project audit row for the v2 success, got %d, %v", audited, err)
					}
				}
			}
		}
		checkGapsAndAudit := func(stage string) {
			t.Helper()
			for _, v2 := range failedV2 {
				var audited int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution e JOIN execution_spend s ON s.execution_id=e.id
					WHERE e.id='call:'||$1 AND e.project_id=$2 AND s.connection=$3 AND e.directed_by=$4 AND e.state='failed'
					AND e.data->'meshyV2Read'='true'::jsonb AND e.data->>'agentConnectionId'=$5
					AND e.data->>'errorCode'='provider-unreachable' AND e.data->'status'='502'::jsonb
					AND e.data->'gatewayLine'='true'::jsonb AND e.data->'gatewayDecision' IS NOT NULL
					AND e.data->'hubDecision'->>'traceId'=$6`, v2, project, connection, testOwnerEmail, agent, span.TraceID).Scan(&audited); err != nil || audited != 1 {
					t.Errorf("%s: expected one attributed v2 failure with gateway decision and Hub trace, got %d, %v", stage, audited, err)
				}
				var v2Gap bool
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM agent_gap WHERE id='call:'||$1)`, v2).Scan(&v2Gap); err != nil || v2Gap {
					t.Errorf("%s: expected no v2 gap, got %t, %v", stage, v2Gap, err)
				}
			}
			for _, v1 := range failedV1 {
				var class string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT class FROM agent_gap WHERE id='call:'||$1`, v1).Scan(&class); err != nil || class != "gateway-provider-down:"+connection {
					t.Errorf("%s: expected v1 provider-down gap, got %q, %v", stage, class, err)
				}
			}
		}
		checkGapsAndAudit("before reclassification")
		if _, err := reclassifyGaps(e.ctx, e.app, nil, 1, false); err != nil {
			t.Fatal(err)
		}
		checkGapsAndAudit("after reclassification")
	})

	// An outside agent's connection_call has two records, the hub's and the gateway's line. Risk: its spend is lost or
	// counted twice, so a stop budget does not hold, it has no price, or the call is missing in the project's History.
	t.Run("spend of an outside agent", func(t *testing.T) {
		const project, conn = "specq", "agent-spend"
		const token = "run-token:agent-spend"
		lifecycleSQL(t, e, `INSERT INTO api_connection(id,name,provider,payload) VALUES ('connection:paid','paid','tavily','{"intake":"all","billing":"per_use","tools":["web_search"],"access":{"projects":["specq"]}}')`)
		lifecycleSQL(t, e, `INSERT INTO oauth_client(client_id,client_name,redirect_uris) VALUES ('spend-client','fixture',ARRAY['http://localhost/callback'])`)
		lifecycleSQL(t, e, `INSERT INTO agent_connection(id,person_email,label,client_id,client_claim,run_token_id) VALUES ($1,$2,'fixture','spend-client','fixture',$3)`, conn, testOwnerEmail, token)
		auth := &hubAuthContext{person: e.app.peopleSnapshot().person(testOwnerEmail), connID: conn}
		write := func(f func(q *Request) error) {
			t.Helper()
			if err := e.app.store.Write(e.ctx, nil, nil, f); err != nil {
				t.Fatal(err)
			}
		}
		write(func(q *Request) error {
			return runTokenPut(q, runToken{ID: token, Sha256: "agent-spend", DirectedBy: ptr(testOwnerEmail), Personal: ptr(agentHubTokenPrefix + conn), CreatedAt: jsonBytes(nowMs())})
		})
		// The connection renews its own sign-in. A client that lost the answer asks again and goes on; any other second use
		// of a refresh token ends the connection.
		renew := func(refresh string) string {
			t.Helper()
			w := httptest.NewRecorder()
			e.app.agentHubTokenRefresh(w, httptest.NewRequest("POST", "/oauth/token", nil), refresh, "spend-client")
			var got oauthTokenReply
			_ = json.Unmarshal(w.Body.Bytes(), &got)
			return got.RefreshToken
		}
		signIn := func(name string) {
			lifecycleSQL(t, e, `INSERT INTO agent_connection(id,person_email,label,client_id,client_claim,run_token_id) VALUES ($1,$2,'fixture','spend-client','fixture','')`, name, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO oauth_token(id,sha256,kind,agent_connection_id,client_id,person_email,expires_at) VALUES ($1,$2,'refresh',$1,'spend-client',$3,now()+interval '1 day')`,
				name, sha256hex([]byte(name)), testOwnerEmail)
		}
		signIn("renew-lost")
		lost := renew("renew-lost")
		again := renew("renew-lost")
		if last := renew("renew-lost"); lost == "" || again == "" || last == "" || renew(last) == "" {
			t.Error("a client that lost the answer of a renewal cannot renew again")
		}
		var live, repeats int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM oauth_token WHERE agent_connection_id='renew-lost' AND kind='access' AND revoked_at IS NULL),
			(SELECT count(*) FROM audit_log WHERE target='agent-connection:renew-lost' AND field='renewed-again' AND value->>'clientId'='spend-client')`).Scan(&live, &repeats); err != nil || live != 2 || repeats != 2 {
			t.Errorf("after two repeats and one renewal: %d live access tokens, %d audit rows (%v); want 2 and 2", live, repeats, err)
		}
		signIn("renew-used")
		if next := renew("renew-used"); renew(renew(next)) == "" || renew("renew-used") != "" || renew(next) != "" {
			t.Error("a refresh token was accepted after its replacement had been used")
		}
		signIn("renew-superseded")
		lost = renew("renew-superseded")
		if kept := renew("renew-superseded"); renew(kept) == "" || renew(lost) != "" || renew(kept) != "" {
			t.Error("a refresh token replaced by a repeated renewal was accepted")
		}
		signIn("renew-late")
		late := renew("renew-late")
		lifecycleSQL(t, e, `UPDATE oauth_token SET revoked_at=now()-interval '3 minutes' WHERE id='renew-late'`)
		if renew("renew-late") != "" || renew(late) != "" {
			t.Error("a second use after the overlap did not end the connection")
		}
		// What the hub reads from a files grant becomes an artifact of the project, so the grant covers all its people.
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			for who, want := range map[string]bool{"": true, "member@trial.test": true, "outsider@trial.test": false} {
				g := accessGrant{}
				if g.ProjectID, g.Kind, g.Level = "desiign", "files", "read"; who != "" {
					g.People = []string{who}
				}
				if got, err := grantCoversProject(q, g); err != nil || got != want {
					t.Errorf("a files grant for %q covers the project: %v, %v, want %v", who, got, err, want)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, `INSERT INTO price_entry(id,subject,unit,price,currency,source,observed_at,effective_from) VALUES ('paid-credit','paid/web_search','credits',0.01,'USD','owner','2026-01-01','2026-01-01')`)
		spent := 0.0
		for _, c := range []struct {
			name         string
			hub, gateway contract.CallOutcome
			lineFirst    bool
			want         string
		}{
			{"hub first", contract.CallOutcomeOk, contract.CallOutcomeOk, false, "succeeded"},
			{"line first", contract.CallOutcomeOk, contract.CallOutcomeOk, true, "succeeded"},
			{"lost answer, hub first", contract.CallOutcomeUnknown, contract.CallOutcomeOk, false, "succeeded"},
			{"lost answer, line first", contract.CallOutcomeUnknown, contract.CallOutcomeOk, true, "succeeded"},
			{"reply not stored, hub first", contract.CallOutcomeError, contract.CallOutcomeOk, false, "failed"},
			{"reply not stored, line first", contract.CallOutcomeError, contract.CallOutcomeOk, true, "failed"},
		} {
			call := newID()
			hub := func() {
				write(func(q *Request) error {
					return insertHubToolRun(q, auth, "", hubConnectionCall, hubToolOutcome{callID: call, sharedRow: true, connection: "paid", providerTool: "web_search",
						projectID: ptr(project), outcome: c.hub, status: 200, detail: ptr("tool: web_search; artifact: kept")}, nowMs(), 5)
				})
			}
			line := func() {
				for range 2 { // a repeated pass over the spool counts nothing again
					write(func(q *Request) error {
						l := contract.CallLine{CallId: call, TokenSha256: ptr("agent-spend"), ExecutionId: ptr(""), Connection: "paid", Tool: "web_search",
							Status: 200, Outcome: c.gateway, StartedAt: nowMs(), Ms: 5, Usage: &contract.CallUsage{Unit: "credits", Amount: 50}}
						if !c.lineFirst { // a model's reply: priced by its tokens, not by the tool's credits
							l.Tokens, l.Model = &contract.CallTokens{Input: 7, Output: 3}, ptr("invented-model")
						}
						_, err := connRecord(q, l)
						return err
					})
				}
			}
			if c.lineFirst {
				line()
				hub()
			} else {
				hub()
				line()
			}
			spent += 50
			var state, got, detail, subject string
			var usage, cost float64
			var tokens, history int64
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT x.state::text, x.project_id, x.data->>'detail', (x.data->'usage'->>'amount')::float8, coalesce(t.tokens_input,0), s.conn_subject, coalesce(s.cost_value,0)::float8,
				(SELECT count(*) FROM activity a WHERE a.subject='execution:'||x.id AND a.project_id=$2 AND a.detail->>'detail' LIKE '%artifact: kept' AND a.outcome=CASE x.state WHEN 'succeeded' THEN 'ok' ELSE 'failed' END)
				FROM execution x JOIN execution_totals t ON t.execution_id=x.id AND t.project_id=x.project_id JOIN execution_spend s ON s.execution_id=x.id WHERE x.id='call:'||$1`, call, project).
				Scan(&state, &got, &detail, &usage, &tokens, &subject, &cost, &history); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			wantTokens, wantCost := int64(7), 0.0
			if c.lineFirst {
				wantTokens, wantCost = 0, 0.5
			}
			if subject != "paid/web_search" || cost != wantCost {
				t.Errorf("%s: priced as %q at %v, want paid/web_search at %v", c.name, subject, cost, wantCost)
			}
			if state != c.want || got != project || !strings.HasSuffix(detail, "artifact: kept") || usage != 50 || tokens != wantTokens || history != 1 {
				t.Errorf("%s: %s on %s, %q, usage %v, tokens %d, %d history entries", c.name, state, got, detail, usage, tokens, history)
			}
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				credits, _, err := spend(q, db.Budget{Scope: "connection", ScopeID: "paid", Unit: "credits"})
				if err != nil {
					return err
				}
				calls, _, err := spend(q, db.Budget{Scope: "connection", ScopeID: "paid", Unit: "calls"})
				if err == nil && (*credits != spent || *calls != spent/50) {
					t.Errorf("%s: the budget reads %v credits in %v calls, want %v", c.name, *credits, *calls, spent)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Work on a completed task: a read-only site visit leaves the ratio of the Waste alert, a writing run and a failed visit stay.
		visited := newID()
		lifecycleSQL(t, e, "INSERT INTO task(id,title,state,project_id,created_at,accepted_at) VALUES($1,$1,'completed',$2,'2026-06-01T08:00:00Z','2026-06-01T09:00:00Z')", visited, project)
		for access, runs := range map[string]map[string]float64{"read": {"succeeded": 1, "failed": 4}, "write": {"succeeded": 2}} {
			for state, usd := range runs {
				run := visited + access + state
				lifecycleSQL(t, e, `INSERT INTO session(id,task_id,directed_by,project_id,payload) VALUES($1,$2,$3,$4,jsonb_build_object('access',$5::text,'branch',$5='write','siteTargetId','web'))`,
					run, visited, testOwnerEmail, project, access)
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at,ended_at)
					VALUES($1,'agent_run',$2::execution_state,'confirmed',$3,$1,$4,$5,'2026-06-01T10:10:00Z','2026-06-01T10:20:00Z')`, run, state, visited, project, testOwnerEmail)
				lifecycleSQL(t, e, `INSERT INTO execution_spend(execution_id,project_id,started_at,kind,state,purpose,cost_currency,cost_basis,cost_value)
					SELECT id,project_id,started_at,kind,state,'task','USD','subscription',$2::float8 FROM execution WHERE id=$1
					ON CONFLICT (execution_id) DO UPDATE SET stale=false,payload=NULL,cost_unpriced=0,cost_currency='USD',cost_basis='subscription',cost_value=$2::float8`, run, usd)
			}
		}
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,review_task_id,project_id,directed_by) VALUES($1||'review','agent_run','succeeded','confirmed',$1,$2,$3)`, visited, project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO review_result_work(execution_id,status,review_head,verdict,delivered_at) VALUES($1||'review','completed','one','fail',now()),
			($1||'readsucceeded','completed','one','pass',now()), ($1||'writesucceeded','completed','two','pass',now()), ($1||'readfailed','failed','three',NULL,now())`, visited)
		// A lost run, the run that a person's message started 40 minutes later, and the 15 minutes in which no host admitted it.
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,problem,task_id,session_id,project_id,directed_by,started_at,ended_at)
			VALUES($1||'lost','agent_run','failed','unconfirmed','unknown:abandoned',$1,$1||'writesucceeded',$2,$3,'2026-06-01T11:00:00Z','2026-06-01T11:20:00Z'),
			($1||'next','agent_run','succeeded','confirmed',NULL,$1,$1||'writesucceeded',$2,$3,'2026-06-01T12:00:00Z','2026-06-01T12:10:00Z')`, visited, project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,project_id,task_id,state,execution_id,sent_by,created_at) VALUES($1||'message',$1||'writesucceeded',$2,$1,'started',$1||'next',$3,'2026-06-01T11:40:00Z')`, visited, project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO route_decision(execution_id,project_id,at,candidates,winner) VALUES($1||'next',$2,'2026-06-01T11:40:00Z','[{"cause":"full","skipped":"every slot is taken"}]',NULL),
			($1||'next',$2,'2026-06-01T11:45:00Z','[{"cause":"full","skipped":"still taken"}]',NULL), ($1||'next',$2,'2026-06-01T11:55:00Z','[]','{}')`, visited, project)
		// Two paid calls after that hour: one of the task's work, one of Fleet itself.
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,project_id,directed_by,system_actor,started_at,ended_at)
			SELECT $1||actor,'tool_run','succeeded','confirmed',$1,$2,$3,nullif(actor,'paid'),'2026-06-01T13:00:00Z','2026-06-01T13:00:01Z' FROM unnest(ARRAY['paid','coordinator']) actor`, visited, project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO execution_spend(execution_id,project_id,started_at,kind,state,purpose,system_actor,connection,has_conn_cost,cost_currency,cost_basis,cost_value)
			SELECT id,project_id,started_at,kind,state,'task',system_actor,'paid',true,'USD','estimated',0.5 FROM execution WHERE kind='tool_run' AND task_id=$1
			ON CONFLICT (execution_id) DO UPDATE SET stale=false,payload=NULL,cost_unpriced=0,connection='paid',has_conn_cost=true,cost_currency='USD',cost_basis='estimated',cost_value=0.5`, visited)
		lifecycleSQL(t, e, `UPDATE execution_spend SET cost_unpriced=1 WHERE execution_id=$1||'paid'`, visited)
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			hour := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
			rows, err := q.db().LiveWasteSpend(q.ctx(), db.LiveWasteSpendParams{WinFrom: hour, WinTo: hour.Add(time.Hour), TaskIds: []string{visited}})
			got := ""
			for _, row := range rows {
				got += fmt.Sprintf("%s %v excluded %v;", row.Category, row.Usd, row.PostSiteUsd)
			}
			if got != "failed 4 excluded 0;unattributed 3 excluded 1;" {
				t.Errorf("spend on a completed task: %s", got)
			}
			if err != nil {
				return err
			}
			// The work report counts one round for each head with a verdict, whether the run names the task as reviewed or as its own.
			flow, err := q.db().WorkReportTaskFlow(q.ctx(), db.WorkReportTaskFlowParams{WinFrom: hour.Add(-36 * time.Hour), WinMid: hour.Add(-12 * time.Hour), WinTo: hour.Add(12 * time.Hour), ProjectID: ptr(project)})
			if want := (db.WorkReportTaskFlowRow{Opened: 1, Closed: 1, Reviewed: 1, Rounds: 2}); flow != want {
				t.Errorf("the task flow of the report: %+v, want %+v", flow, want)
			}
			if err != nil {
				return err
			}
			lost, err := q.db().WorkReportReliability(q.ctx(), db.WorkReportReliabilityParams{WinFrom: hour, WinTo: hour.Add(12 * time.Hour), ProjectID: ptr(project)})
			if want := (db.WorkReportReliabilityRow{Lost: 1, Resumed: 1, ResumedByPerson: 1, P50Ms: 40 * 60e3, P95Ms: 40 * 60e3, StoppedMinutes: 15, StoppedReason: "still taken"}); lost != want {
				t.Errorf("the reliability figures of the report: %+v, want %+v", lost, want)
			}
			if err != nil {
				return err
			}
			paid, err := q.db().WorkReportPaidCalls(q.ctx(), db.WorkReportPaidCallsParams{WinFrom: hour, WinTo: hour.Add(12 * time.Hour), ProjectID: ptr(project)})
			report := workReportOf(workReportIn{mid: hour, to: hour.Add(12 * time.Hour), paid: paid})
			if got := report.Totals; got.Runs != 0 || got.Cost.BilledUsd != 0.5 || len(report.ByProject) != 1 || report.ByProject[0].Cost.BilledUsd != 0.5 || got.Cost.Unpriced != 1 || !strings.Contains(strings.Join(report.Notes, " "), "billed 0.50 USD (1 of them a lower bound, 0 without a USD figure)") {
				t.Errorf("the paid calls of the report: %+v by project %+v, want 0.5 USD paid as a lower bound and no run: %v", got, report.ByProject, report.Notes)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, "DELETE FROM route_decision WHERE starts_with(execution_id,$1)", visited)
		lifecycleSQL(t, e, "DELETE FROM execution WHERE task_id=$1 OR review_task_id=$1", visited)
		lifecycleSQL(t, e, "DELETE FROM session WHERE task_id=$1", visited)
		lifecycleSQL(t, e, "DELETE FROM task WHERE id=$1", visited)
		// History shows the signature of the session that called. A session that Fleet never named reads as one, with the
		// product its program says it is and the person, whatever else the program states.
		whom := " for " + signatureWord(e.app.peopleSnapshot().person(testOwnerEmail).Name, signatureLetters)
		for claim, want := range map[string]string{"claude-code 2.1": "Cl Session", "codex-mcp-client 1": "Cx Session", "bot:x": "Session", "execution:x": "Session", "": "Session"} {
			as := *auth
			as.clientClaim = claim
			write(func(q *Request) error {
				return insertHubToolRun(q, &as, "ms_1a2bcdef.signature", "tasks_list", hubToolOutcome{connection: "agent-hub", projectID: ptr(project), outcome: contract.CallOutcomeOk, status: 200}, nowMs(), 5)
			})
			if _, reply := e.callJSON(t, "POST", "/api/ops/history_view", doc{"projectIds": []string{project}, "limit": 1}, e.ownerHeaders()); !strings.Contains(string(jsonBytes(reply)), `"actor":"`+want+whom+`"`) || !strings.Contains(string(jsonBytes(reply)), `"reads":true`) {
				t.Errorf("the actor of a call by %q in History: %s", claim, jsonBytes(reply))
			}
		}
		// What the session does is audited and shown as its act, beside the person; the task keeps the person as its creator.
		func() {
			caller := *auth
			caller.clientClaim = "fixture"
			hub := &hubFleetCall{auth: &caller, sessionID: "ms_9z8yinvented.signature", started: time.Now()}
			host := "invented-hub-placement"
			if code, body := e.callJSON(t, "POST", "/api/ops/hosts_register", doc{"id": host, "holder": "agents@trial.test"}, e.ownerHeaders()); code != 200 {
				t.Fatalf("register shared executor: HTTP %d (%v)", code, body["error"])
			}
			made, err := e.app.dispatchHubFleetOp(e.ctx, httptest.NewRequest("POST", "/mcp", nil), hub, "task_create", jsonBytes(doc{
				"projectId": project, "title": "Invented outside task", "requestId": newID(), "placement": doc{"hostId": host},
			}))
			if err != nil {
				t.Fatal(err)
			}
			task := made.result.(taskCreateReply).Id
			if _, err := e.app.dispatchHubFleetOp(e.ctx, httptest.NewRequest("POST", "/mcp", nil), hub, "task_update", jsonBytes(doc{
				"projectId": project, "taskId": task, "title": "Invented outside task, edited", "placement": doc{"harness": "codex"},
			})); err != nil {
				t.Fatal(err)
			}
			wantPlacement := doc{"hostId": host, "harness": "codex"}
			var saved []byte
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT placement FROM task WHERE id=$1", task).Scan(&saved); err != nil || !sameJSON(saved, jsonBytes(wantPlacement)) {
				t.Fatalf("task placement from Hub writes: %s, %v", saved, err)
			}
			read, err := e.app.dispatchHubFleetOp(e.ctx, httptest.NewRequest("POST", "/mcp", nil), hub, "task_get", jsonBytes(doc{"projectId": project, "taskId": task}))
			if err != nil {
				t.Fatal(err)
			}
			if got := read.result.(contract.TaskDetail).Placement; !sameJSON(jsonBytes(got), saved) {
				t.Errorf("Hub task_get placement: %s, want %s", jsonBytes(got), saved)
			}
			checkHubTaskAcceptance(t, e, hub, project)
			// The status answers for the project of the call only.
			if out, err := e.app.dispatchHubTool(e.ctx, httptest.NewRequest("POST", "/mcp", nil), &caller, "publishing_status", jsonBytes(doc{"projectId": project, "taskId": task})); err != nil {
				t.Errorf("publishing_status on the hub: %v", err)
			} else if got, ok := out.result.(contract.PublishingStatusReply); !ok || slices.ContainsFunc(got.Capabilities, func(c contract.PublishingCapability) bool { return c.ProjectId != project }) {
				t.Errorf("publishing_status on the hub: %s", jsonBytes(out.result))
			}
			// A picture is a link with its thumbnail's, never base64; the project of the call bounds the methods and the runs.
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id) VALUES ('hub-picture','host_job','succeeded',$1),('hub-foreign-run','pipeline_run','succeeded','fleet')`, project)
			lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,derived_from_artifact_id,role,state)
				VALUES ('hub-picture',$1,'prod','h',9,'image/png','boat.png','hub-picture',NULL,'original','stored'),('hub-thumbnail',$1,'prod','h',3,'image/jpeg','boat.jpg','hub-picture','hub-picture','thumbnail','stored')`, project)
			if out, err := e.app.dispatchHubTool(e.ctx, httptest.NewRequest("POST", "/mcp", nil), &caller, "artifact_get", jsonBytes(doc{"projectId": project, "artifactId": "hub-picture"})); err != nil {
				t.Errorf("a picture on the hub: %v", err)
			} else if link, _ := out.result.(hubFileReply); link.URL == "" || link.Thumbnail == nil || link.Thumbnail.ArtifactID != "hub-thumbnail" {
				t.Errorf("a picture on the hub: %s", jsonBytes(out.result))
			}
			if out, err := e.app.dispatchHubFleetOp(e.ctx, httptest.NewRequest("POST", "/mcp", nil), hub, "catalogue", jsonBytes(doc{"projectId": project})); err != nil || !strings.Contains(string(jsonBytes(out.result)), `"methods":[{`) ||
				!strings.Contains(string(jsonBytes(out.result)), `"recommendedFor":["`) || strings.Count(string(jsonBytes(out.result)), `"recommendedFor":["`) != strings.Count(string(jsonBytes(out.result)), `"recommendedFor":["`+project+`"]`) {
				t.Errorf("catalogue on the hub: %v %.300s", err, jsonBytes(out.result))
			}
			if out, err := e.app.dispatchHubFleetOp(e.ctx, httptest.NewRequest("POST", "/mcp", nil), hub, "pipeline_get", jsonBytes(doc{"projectId": project, "runId": "hub-foreign-run"})); err == nil || strings.Contains(string(jsonBytes(out.result))+err.Error(), "fleet") {
				t.Errorf("a run of another project on the hub: %v %s", err, jsonBytes(out.result))
			}
			// A revoked connection starts nothing. A run names its project, person and session, and stands under the call's record.
			var before string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM task WHERE id=$1", task).Scan(&before); err != nil {
				t.Fatal(err)
			}
			starter := &hubFleetCall{auth: &caller, sessionID: hub.sessionID, started: time.Now()} // one per call, as the hub makes them
			for _, revoked := range []bool{true, false} {
				lifecycleSQL(t, e, "UPDATE agent_connection SET revoked_at=CASE WHEN $2 THEN now() END WHERE id=$1", conn, revoked)
				out, err := e.app.dispatchHubFleetOp(e.ctx, httptest.NewRequest("POST", "/mcp", nil), starter, "pipeline_run", jsonBytes(doc{"projectId": project, "requestId": "hub-run", "methodId": "coding-task", "query": "Invented", "taskId": task}))
				if revoked {
					if err == nil || !strings.Contains(err.Error(), "revoked") {
						t.Errorf("a run by a revoked connection: %v", err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				run, _ := out.result.(contract.PipelineRunReply)
				var got string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT concat_ws(' ', x.project_id, x.directed_by, h.actor, c.data->>'tool', c.data->>'agentConnectionId') FROM execution x JOIN execution c ON c.id=x.parent_execution_id
					JOIN activity h ON h.subject='execution:'||x.id AND h.verb='started' WHERE x.id=$1`, run.Id).Scan(&got); err != nil || got != strings.Join([]string{project, testOwnerEmail, hub.session(), "pipeline_run", conn}, " ") || run.State != "running" || run.Example != nil {
					t.Errorf("a run through the hub: %q (%v) %s", got, err, jsonBytes(run))
				}
				// The run is for the task and no work of it: the task counts its cost once and has its file, and is as it was.
				write(func(q *Request) error {
					return q.db().ArtMarkResult(q.ctx(), db.ArtMarkResultParams{ID: "hub-picture", ParentExecutionID: ptr(starter.recordID)})
				})
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT concat_ws(' ', x.task_id, (SELECT count(*) FROM unnest(l.leaf_ids) i WHERE i=x.id), (SELECT count(*) FROM execution o WHERE o.task_id=t.id), t.state, (SELECT a.task_id=t.id FROM artifact a WHERE a.id='hub-picture'))
					FROM execution x, task t, fleet_task_resource_lineage(t.id,true) l WHERE x.id=$1 AND t.id=$2`, run.Id, task).Scan(&got); err != nil || got != "1 0 "+before+" t" {
					t.Errorf("a run for a task: %q (%v), want its cost once, no run of the task, the state %s and the file", got, err, before)
				}
				if _, err := e.app.dispatchHubFleetOp(e.ctx, httptest.NewRequest("POST", "/mcp", nil), starter, "pipeline_run", jsonBytes(doc{"projectId": project, "requestId": "hub-run-2", "methodId": "coding-task", "query": "Invented", "taskId": "T-NONE-1"})); err == nil || !strings.Contains(err.Error(), "a task of the named project") {
					t.Errorf("a run for a task that the project does not have: %v", err)
				}
				if _, err := e.app.dispatchHubFleetOp(e.ctx, httptest.NewRequest("POST", "/mcp", nil), starter, "pipeline_run", jsonBytes(doc{"projectId": project, "requestId": "hub-run-3", "methodId": "coding-task", "query": "Invented", "taskId": 7})); err == nil || !strings.Contains(err.Error(), "as text") {
					t.Errorf("a run for a task named by a number: %v", err)
				}
				// A run costs money: its refusal advises no other project, as a read's does.
				lifecycleSQL(t, e, "INSERT INTO task(id,project_id,title,state) VALUES ('hub-elsewhere','desiign','Invented','in_progress')")
				for tool, advises := range map[string]bool{"pipeline_run": false, "task_get": true} {
					body := doc{"projectId": project, "taskId": "hub-elsewhere"}
					if !advises {
						body["requestId"], body["methodId"], body["query"] = "hub-run-4", "coding-task", "Invented"
					}
					if res, rpcErr := e.app.agentHubToolCall(e.ctx, httptest.NewRequest("POST", "/mcp", nil), &caller, "ms_advised.signature", tool, jsonBytes(body)); rpcErr != nil || !res.IsError || !strings.Contains(strings.ToLower(res.Content[0].Text), "found") || strings.Contains(res.Content[0].Text, "ask again") != advises {
						t.Errorf("%s for a task of another project: %v %+v", tool, rpcErr, res.Content)
					}
				}
				lifecycleSQL(t, e, "DELETE FROM task WHERE id='hub-elsewhere'")
				// A required file is progress of the task from a step of its own pipeline, whose runs have no task, and none from a hub run.
				lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,project_id,task_id) VALUES ('own-step','pipeline_step','succeeded',$1,$2)", project, task)
				for parent, want := range map[string]int{run.Id: 0, "own-step": 1} {
					lifecycleSQL(t, e, "UPDATE execution SET parent_execution_id=$1 WHERE id='hub-picture'", parent)
					lifecycleSQL(t, e, "UPDATE artifact SET required=true WHERE id='hub-picture'")
					write(func(q *Request) error {
						progress, err := q.db().TaskRecoveryProgress(q.ctx(), &task)
						facts, err2 := q.db().TaskRunFacts(q.ctx(), task)
						if len(progress) != want || len(facts) != want {
							t.Errorf("a required file of a run under %s: %v %v, want %d of each", parent, progress, facts, want)
						}
						return errors.Join(err, err2)
					})
				}
				lifecycleSQL(t, e, "UPDATE artifact SET required=false WHERE id='hub-picture'")
				lifecycleSQL(t, e, "UPDATE execution SET parent_execution_id=NULL WHERE id='hub-picture'")
				lifecycleSQL(t, e, "DELETE FROM execution WHERE id='own-step'")
				lifecycleSQL(t, e, "DELETE FROM pipeline_work WHERE run_id=$1", run.Id)
				lifecycleSQL(t, e, "UPDATE execution SET state='cancelled',ended_at=now() WHERE id=$1", run.Id)
			}
			if slices.Contains(hubFleetOps, "task_live_check_attach") {
				t.Error("an outside session must not attach evidence for its own work")
			}
			var creator, by, behalf, shown string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.created_by, a.actor, a.on_behalf_of, h.actor FROM task t JOIN audit_log a ON a.target='task:'||t.id AND a.field='edited'
				JOIN activity h ON h.subject='task:'||t.id AND h.verb='created' WHERE t.id=$1`, task).Scan(&creator, &by, &behalf, &shown); err != nil ||
				creator != testOwnerEmail || behalf != testOwnerEmail || by != "agent-connection:"+conn+"/ms_9z8yinvented" || shown != by {
				t.Errorf("an outside session's task: created by %q, audited as %q for %q, in History as %q (%v)", creator, by, behalf, shown, err)
			}
			person, unnamed := e.app.peopleSnapshot().person(testOwnerEmail), "Session"+whom
			var taskSession string
			for _, kind := range []string{"task", "call"} { // the task's own entry, and that of the call that made it
				_, reply := e.callJSON(t, "POST", "/api/ops/history_view", doc{"taskId": task, "kinds": []string{kind}, "inspect": true}, e.ownerHeaders())
				if want := `"actor":"` + unnamed + `"`; !strings.Contains(string(jsonBytes(reply)), want) || strings.Contains(string(jsonBytes(reply)), "for agent-connection:") {
					t.Errorf("an outside session's %s entry in History, want %s: %s", kind, want, jsonBytes(reply))
				}
				var page contract.HistoryViewReply
				if err := json.Unmarshal(jsonBytes(reply), &page); err != nil {
					t.Fatal(err)
				}
				var matching bool
				for _, entry := range page.Entries {
					if deref(entry.Actor) != unnamed {
						continue
					}
					for _, facet := range entry.Filters {
						if facet.Field == contract.HistoryFieldSession && facet.Value != "" {
							if kind == "task" {
								taskSession = facet.Value
							}
							matching = matching || facet.Value == taskSession
						}
					}
				}
				if !matching {
					t.Errorf("outside session filter missing from %s history: %+v", kind, page.Entries)
				}
			}
			// The calls can be left out: runs are without them, and so is everything else.
			for kinds, body := range map[string]doc{"run": {"kinds": []string{"run"}}, "run and task": {"kinds": []string{"run", "task"}}, "all but calls": {"excludeKinds": []string{"call"}}} {
				body["taskId"] = task
				if _, reply := e.callJSON(t, "POST", "/api/ops/history_view", body, e.ownerHeaders()); strings.Contains(string(jsonBytes(reply)), "agentConnectionId") || strings.Contains(string(jsonBytes(reply)), `"verb":"created"`) != (kinds != "run") {
					t.Errorf("History of %s for a task that a call made: %s", kinds, jsonBytes(reply))
				}
			}
			if _, reply := e.callJSON(t, "POST", "/api/ops/task_get", doc{"taskId": task}, e.ownerHeaders()); !strings.Contains(string(jsonBytes(reply)), `"createdBy":"`+unnamed+`"`) {
				t.Errorf("the creator of an outside task on its page: %s", jsonBytes(reply))
			}
			if _, reply := e.callJSON(t, "POST", "/api/ops/task_list", doc{"projectId": project}, e.ownerHeaders()); !strings.Contains(string(jsonBytes(reply)), `"createdBy":"`+unnamed+`"`) {
				t.Errorf("the creator of an outside task in the list: %s", jsonBytes(reply))
			}
			// A question without a task: the stored connection of an approval card, and an answer of the session.
			var question string
			write(func(q *Request) (err error) {
				q.person, q.hubFleet = person, hub
				if question, err = openApproval(q, questionAsk{ProjectID: project, AskedBy: ptr("agent-connection:" + conn)}, approvalScope{Action: "invented", What: "Invented?", Where: "Invented"}, nil); err != nil {
					return err
				}
				_, err = recordQuestionAnswer(q, db.Question{ID: question, ProjectID: ptr(project)}, "Yes", person.Email)
				return err
			})
			for op, body := range map[string]doc{"questions_list": {"questionId": question}, "entity_card": {"kind": "question", "id": question}} {
				if _, reply := e.callJSON(t, "POST", "/api/ops/"+op, body, e.ownerHeaders()); !strings.Contains(string(jsonBytes(reply)), `Asked by: `+unnamed+`\n`) || strings.Contains(string(jsonBytes(reply)), "agent-connection:") {
					t.Errorf("an outside session's question without a task in %s: %s", op, jsonBytes(reply))
				}
			}
			// A title names what the session does from then on; its earlier acts keep the signature of their time. No two live
			// sessions have one signature: a session is live for an hour after its last call.
			as := *auth
			as.clientClaim = "claude-code 2.1"
			call := func(session, title string) contract.HistoryEntry {
				args := doc{"machine": "invented-mac"}
				if title != "" {
					args["sessionTitle"] = title
				}
				if res, rpcErr := e.app.agentHubToolCall(e.ctx, httptest.NewRequest("POST", "/mcp", nil), &as, session, "my_access", jsonBytes(args)); rpcErr != nil || res.IsError {
					t.Fatal(title, rpcErr, res.Content)
				}
				var reply contract.HistoryViewReply
				if _, body := e.callJSON(t, "POST", "/api/ops/history_view", doc{"kinds": []string{"call"}, "limit": 1}, e.ownerHeaders()); json.Unmarshal(jsonBytes(body), &reply) != nil || len(reply.Entries) != 1 {
					t.Fatalf("the newest call in History: %s", jsonBytes(body))
				}
				return reply.Entries[0]
			}
			const other, third = "ms_other.signature", "ms_third.signature"
			acts, sessions := map[int64]string{}, map[int64]string{}
			for _, c := range []struct{ session, title, want string }{
				{"ms_unknown.signature", "", "Cl Session"}, // the stated machine is no host of Fleet
				{"host", "", ""},
				{hub.sessionID, "", "Cl WorkStation"}, // the host's display name, whole
				{hub.sessionID, "MASTER, for Invented", "Cl MASTER"},
				{other, "master", "Cl master/2"},
				{other, "", "Cl master/2"},
				{other, "To\u0438\u0306 7 letters", "Cl To\u04397le"}, // one letter from its two marks
				{other, "Fleet", "Cl WorkStation"},                    // a word that is not a session's
				{"silent", "", ""},
				{third, "MASTER", "Cl MASTER"},
				{hub.sessionID, "", "Cl MASTER/2"},
				{"restart", "", ""},
				{"ms_fourth.signature", "MASTER", "Cl MASTER/3"},
			} {
				if c.session == "host" {
					lifecycleSQL(t, e, `INSERT INTO host(id,host_id,state,payload) VALUES('host:invented-mac','invented-mac','active','{"name":"Work Station"}')`)
					defer lifecycleSQL(t, e, "DELETE FROM host WHERE id='host:invented-mac'")
					continue
				}
				if c.session == "restart" { // a new coordinator knows the live sessions from their records
					e.app.hub().signatures = nil
					continue
				}
				if c.session == "silent" {
					h, name := e.app.hub(), hub.session()
					h.signatures[name] = signedSession{h.signatures[name].text, time.Now().Add(-sessionLive)}
					continue
				}
				entry := call(c.session, c.title)
				acts[entry.Seq], sessions[entry.Seq] = c.want+whom, fplanActor(&Request{hubFleet: &hubFleetCall{auth: &as, sessionID: c.session}})
				if deref(entry.Actor) != c.want+whom || entry.Signature == nil || deref(entry.Signature.Agent) != "claude" || " for "+entry.Signature.Whom != whom {
					t.Errorf("a call of %s titled %q in History, want %q: %s", c.session, c.title, c.want+whom, jsonBytes(entry))
				}
			}
			var reply contract.HistoryViewReply
			if _, body := e.callJSON(t, "POST", "/api/ops/history_view", doc{"kinds": []string{"call"}, "limit": 50}, e.ownerHeaders()); json.Unmarshal(jsonBytes(body), &reply) != nil {
				t.Fatalf("History: %s", jsonBytes(body))
			}
			for _, entry := range reply.Entries {
				if want, ok := acts[entry.Seq]; ok && deref(entry.Actor) != want {
					t.Errorf("an earlier call reads %q, want %q", deref(entry.Actor), want)
				}
			}
			// A plan's revision too keeps the signature of its time, and a report and a check that of the revision they came with.
			kept, came := "Cl MASTER"+whom, 0.0
			for _, entry := range reply.Entries { // newest first
				if acts[entry.Seq] == kept {
					came = entry.At
				}
			}
			var revisions []db.FplanHistoryRow
			var recorders []string
			for _, entry := range reply.Entries {
				if acts[entry.Seq] == "" {
					continue
				}
				plan := fplanSnapshot{Items: []fplanItem{{}}}
				if entry.At >= came {
					by := fplanActor(&Request{hubFleet: hub})
					plan.Items[0].ReportedBy, plan.GoalEvidence = by, &fplanEvidence{Actor: by}
				}
				revisions = append(revisions, db.FplanHistoryRow{Revision: int32(len(revisions)), RecordedBy: sessions[entry.Seq], RecordedAt: time.UnixMilli(int64(entry.At)), Snapshot: jsonBytes(plan)})
				recorders = append(recorders, acts[entry.Seq])
			}
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				signed, err := signPlan(q, revisions, &fplanSnapshot{})
				for i := range signed {
					if got := revisions[i].RecordedBy; got != recorders[i] {
						t.Errorf("an earlier revision reads %q, want %q", got, recorders[i])
					}
					if by, check := signed[i].Items[0].ReportedBy, signed[i].GoalEvidence; check != nil && (by != kept || check.Actor != kept) {
						t.Errorf("a revision names the report of %q and the check of %q, want %q", by, check.Actor, kept)
					}
				}
				if err != nil || len(signed) != len(acts) || signed[0].GoalEvidence == nil {
					t.Errorf("%d signed revisions: %v", len(signed), err)
				}
				// No session of a connection checks what another session of it reported, also where only the connection is stored.
				anchor, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				q.person, q.hubFleet = person, &hubFleetCall{auth: &as, sessionID: other}
				for by, refused := range map[string]bool{fplanActor(q): true, hub.session(): true, outsideSessionPrefix + as.connID: true, outsideSessionPrefix + "elsewhere/1": false, "execution:invented": false} {
					for _, item := range []*string{ptr("WORK"), nil} { // the item, and the goal of the plan
						plan := fplanSnapshot{Items: []fplanItem{{FplanItem: contract.FplanItem{Id: "WORK"}, ReportedBy: by}}}
						err := recordFplanProgress(q, anchor, &plan, &contract.FplanApplyRequest{Action: "verify", ItemId: item, Evidence: &contract.FplanCheck{}}, fplanActor(q))
						if code, _, _ := errorAnswer(err); code != map[bool]int{true: 403, false: 400}[refused] { // 400: independent, but no evidence
							t.Errorf("a check of what %s reported: %v, refused %t", by, err, refused)
						}
					}
				}
				return nil
			}); err != nil {
				t.Error(err)
			}
			// A failed call says why, and names the code it asked for to a reader who may see what the code names.
			lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data) VALUES ('asked-here','problem:invented:asked-here','direct',$1,'Invented','{}'),('asked-away','problem:invented:asked-away','direct','elsewhere','Invented','{}')`, project)
			codeOf := func(id string) (code string) {
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT 'P-' || seq FROM problem WHERE id=$1", id).Scan(&code); err != nil {
					t.Fatal(err)
				}
				return code
			}
			here, away := codeOf("asked-here"), codeOf("asked-away")
			for _, asked := range []string{here, away, "Invented words, " + here} {
				if res, rpcErr := e.app.agentHubToolCall(e.ctx, httptest.NewRequest("POST", "/mcp", nil), &as, third, "task_get", jsonBytes(doc{"projectId": project, "taskId": asked})); rpcErr != nil || !res.IsError {
					t.Fatal(asked, rpcErr, res.Content)
				}
			}
			var refusal string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(data->>'refusal','') FROM execution WHERE data->>'asked'=$1 ORDER BY seq DESC LIMIT 1", here).Scan(&refusal); err != nil || refusal != "not-found" {
				t.Errorf("the stored code of a refused call: %q %v", refusal, err)
			}
			_, site := e.callJSON(t, "POST", "/api/ops/history_view", doc{"projectIds": []string{project}, "limit": 3}, e.ownerHeaders())
			narrow, err := e.app.dispatchHubTool(e.ctx, httptest.NewRequest("POST", "/mcp", nil), &as, "history_view", jsonBytes(doc{"projectId": project, "limit": 3}))
			for name, c := range map[string]struct {
				reply any
				want  []string // newest first
			}{"every project": {site, []string{"", away, here}}, "one project": {narrow.result, []string{"", "", here}}} {
				var got contract.HistoryViewReply
				if json.Unmarshal(jsonBytes(c.reply), &got) != nil || err != nil || len(got.Entries) != 3 {
					t.Fatalf("failed calls for a reader of %s: %v %s", name, err, jsonBytes(c.reply))
				}
				for i, want := range c.want {
					if detail := jsonBytes(got.Entries[i].Detail); jsonPathString(detail, "asked") != want || jsonPathString(detail, "status") != "404" {
						t.Errorf("failed call %d for a reader of %s, want %q: %s", i, name, want, detail)
					}
				}
			}
			lifecycleSQL(t, e, "DELETE FROM problem WHERE id IN ('asked-here','asked-away')")
			if _, reply := e.callJSON(t, "POST", "/api/ops/history_view", doc{"taskId": task, "kinds": []string{"task"}}, e.ownerHeaders()); !strings.Contains(string(jsonBytes(reply)), `"actor":"`+unnamed+`"`) {
				t.Errorf("a task's entry from before the title: %s", jsonBytes(reply))
			}
			// A run is named by its task, its number there and whom it works for: the bot in works_for_bot_id, where empty is
			// nobody and only an older run without it falls back to the bot of its task. A review counts as a run of its task.
			lifecycleSQL(t, e, "INSERT INTO bot(id,project_id,director,revision) VALUES ('signed-bot',$1,$2,1)", project, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
				VALUES ('signed-bot',1,'Inv PM','','pm','','','','',false,'{}')`)
			// Who paused it, on its page and in the changes of its settings: the session, not the person whose login the row keeps.
			write(func(q *Request) error {
				q.person, q.hubFleet = person, hub
				// No agent stops another's work, so the operation refuses the session; the test stores the pause itself.
				_, err := botPauseOp(q, &contract.BotPauseRequest{BotId: "signed-bot", Paused: true})
				if code, _, _ := errorAnswer(err); code != 403 {
					t.Errorf("an outside session pauses a bot: %v, want 403", err)
				}
				return errors.Join(q.db().BotSetPaused(q.ctx(), db.BotSetPausedParams{ID: "signed-bot", Paused: true, PausedBy: ptr(actor(q, "fleet"))}),
					audit(q, "bot:signed-bot", "paused", false, true, auditExtra{ProjectID: ptr(project)}))
			})
			for op, c := range map[string]struct {
				body doc
				name string
			}{"bot_get": {doc{"botId": "signed-bot"}, "pausedBy"}, "setting_changes": {doc{"target": "bot:signed-bot"}, "by"}} {
				if _, reply := e.callJSON(t, "POST", "/api/ops/"+op, c.body, e.ownerHeaders()); !strings.Contains(string(jsonBytes(reply)), `"`+c.name+`":"Cl MASTER/2`+whom+`"`) {
					t.Errorf("who paused a bot, in %s: %s", op, jsonBytes(reply))
				}
			}
			lifecycleSQL(t, e, "UPDATE bot SET paused=false WHERE id='signed-bot'")
			// Whoever person_groups gives a group reads its history too, and no other group's. The people list's own audit
			// stays the owner's; on the History page it is for whoever reads the roster.
			lifecycleSQL(t, e, "INSERT INTO person_group(id,name) VALUES ('near','Invented near'),('shared','Invented shared'),('foreign','Invented foreign')")
			lifecycleSQL(t, e, "INSERT INTO project_person_group(project_id,group_id) VALUES ($1,'near'),($1,'shared'),('desiign','shared'),('elsewhere','foreign')", project)
			write(func(q *Request) error {
				q.person = person
				return errors.Join(auditPersonGroup(q, "near", "name", nil, "Invented near"), auditPersonGroup(q, "foreign", "name", nil, "Invented foreign"),
					// All were given the project that every reader here sees, so row security alone would show these.
					audit(q, "person-group:near", "project:"+project, false, true, auditExtra{ProjectID: ptr(project)}),
					audit(q, "person-group:shared", "project:"+project, false, true, auditExtra{ProjectID: ptr(project)}),
					audit(q, "person-group:foreign", "project:"+project, false, true, auditExtra{ProjectID: ptr(project)}),
					audit(q, "people", "invented", nil, true, auditExtra{}))
			})
			for email, role := range map[string]string{"architect@invented.test": "architect", "operator@invented.test": "operator"} {
				lifecycleSQL(t, e, `INSERT INTO person(email,name,roles) VALUES ($1,$1,'{`+role+`}')`, email)
				lifecycleSQL(t, e, `INSERT INTO person_grant(email,object_kind,object_id) VALUES ($1,'project',$2)`, email, project)
			}
			groupsSeen := func(who, page string, sees []string) {
				for _, id := range []string{"near", "shared", "foreign"} {
					if want := slices.Contains(sees, "person-group:"+id); strings.Contains(page, "person-group:"+id) != want || strings.Contains(page, "Invented "+id) != want {
						t.Errorf("%s reads the group %s in History, want %t: %s", who, id, want, page)
					}
				}
			}
			agents := &Person{Email: "site-agents", AccessCommonName: "invented.access", Roles: []string{"operator", "architect"}, Grants: []personGrant{{Kind: "*"}}}
			for _, c := range []struct {
				who    *Person
				roster bool
				sees   []string
			}{
				{person, true, []string{"person-group:near", "person-group:shared", "person-group:foreign", "people"}},
				{agents, true, []string{"person-group:near", "person-group:shared", "person-group:foreign"}},
				{&Person{Email: "architect@invented.test", Roles: []string{"architect"}, Grants: []personGrant{{"project", project}}}, false, []string{"person-group:near"}},
				{&Person{Email: "operator@invented.test", Roles: []string{"operator"}, Grants: []personGrant{{"project", project}}}, false, nil},
			} {
				for _, target := range []string{"person-group:near", "person-group:shared", "person-group:foreign", "people"} {
					for _, body := range []doc{{"target": target}, {"limit": 100}} { // the target alone, and among all changes
						reply, err := e.app.runOp(&Request{app: e.app, person: c.who}, "setting_changes", jsonBytes(body), nil)
						if got := strings.Contains(string(jsonBytes(reply)), `"target":"`+target+`"`); err != nil || got != slices.Contains(c.sees, target) {
							t.Errorf("%s reads the history of %s with %v: %t, %v", c.who.Email, target, body, got, err)
						}
					}
				}
				page, err := e.app.runOp(&Request{app: e.app, person: c.who}, "history_view", jsonBytes(doc{"kinds": []string{"access"}, "limit": 200}), nil)
				if got := strings.Contains(string(jsonBytes(page)), `"subject":"people"`); err != nil || got != c.roster {
					t.Errorf("%s reads the changes of the people list in History: %t, %v", c.who.Email, got, err)
				}
				groupsSeen(c.who.Email, string(jsonBytes(page)), c.sees)
			}
			// An outside session of the owner reads one project, and there the groups that person_groups gives that session: also
			// one with a second project, not one with a project closed to outside agents.
			page, err := e.app.dispatchHubTool(e.ctx, httptest.NewRequest("POST", "/mcp", nil), auth, "history_view", jsonBytes(doc{"projectId": project, "kinds": []string{"access"}}))
			if err != nil {
				t.Error(err)
			}
			groupsSeen("an outside session", string(jsonBytes(page.result)), []string{"person-group:near", "person-group:shared"})
			lifecycleSQL(t, e, "DELETE FROM project_person_group WHERE group_id IN ('near','shared','foreign')")
			lifecycleSQL(t, e, "DELETE FROM person_group WHERE id IN ('near','shared','foreign')")
			lifecycleSQL(t, e, "DELETE FROM person_grant WHERE email LIKE '%@invented.test'")
			lifecycleSQL(t, e, "DELETE FROM person WHERE email LIKE '%@invented.test'")
			lifecycleSQL(t, e, "INSERT INTO task(id,project_id,title,state) VALUES ('signed-task',$1,'Invented signed task','queued')", project)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,harness,directed_by,task_id,review_task_id,works_for_bot_id,spend_bot_id) VALUES
				('signed-1','agent_run','succeeded',$1,'codex',$2,'signed-task',NULL,'signed-bot',NULL),
				('signed-2','agent_run','succeeded',$1,'claude',$2,NULL,'signed-task','','signed-bot'),
				('signed-3','agent_run','succeeded',$1,'claude',$2,'signed-task',NULL,NULL,'signed-bot')`, project, testOwnerEmail)
			var code string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT code FROM task WHERE id='signed-task'").Scan(&code); err != nil {
				t.Fatal(err)
			}
			signed, err := db.New(e.ownerStore.pool).HistoryExecutionActors(e.ctx, []string{"signed-1", "signed-2", "signed-3"})
			if err != nil || len(signed) != 3 {
				t.Fatal(signed, err)
			}
			for _, x := range signed {
				want := map[string]string{"signed-1": "Cx " + code + " for InvPM", "signed-2": "Cl " + code + "/2" + whom, "signed-3": "Cl " + code + "/3 for InvPM"}[x.ID]
				if got := executionSignature(&Request{app: e.app}, x); got.Text != want {
					t.Errorf("run %s reads %q, want %q", x.ID, got.Text, want)
				}
			}
			// Every move and every host job is signed: Fleet's own also where it borrows a person's rights, the owner's by him.
			for id, begin := range map[string]func(*Request) error{"signed-lab": pinsAsOwner, "signed-lab-own": func(q *Request) error { q.person = person; return nil }} {
				write(func(q *Request) error {
					return errors.Join(begin(q), experimentInsert(q, db.LabExperimentInsertParams{ID: id, ProjectID: project, Kind: "single", PipelineID: "invented", Repeats: 1,
						Examples: []byte("[]"), Variants: []byte("[]"), Evaluators: []byte("[]"), Budgets: []byte("[]"), RequestedBy: ptr(testOwnerEmail)}))
				})
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,experiment_id,harness,directed_by,started_at,ended_at) SELECT $2::text||'-'||k,k::execution_kind,'succeeded',$1,$2,
					CASE k WHEN 'agent_run' THEN 'antigravity' END,$3,now(),now() FROM unnest(ARRAY['pipeline_run','pipeline_step','agent_run']) k`, project, id, testOwnerEmail)
				write(func(q *Request) error {
					// The name is all that differs: both have the rights of the person who is recorded as the requester.
					if p, err := labRequester(q, id); err != nil || p.Email != testOwnerEmail {
						t.Errorf("the trials of %s have the rights of %v: %v", id, p, err)
					}
					s, err := signedAs(q, "execution:"+id+"-agent_run", 0)
					if want := map[string]string{"signed-lab": "Ag Session for Fleet", "signed-lab-own": "Ag Session" + whom}[id]; err != nil || s.Text != want {
						t.Errorf("the agent of a trial of %s reads %v, want %q: %v", id, s, want, err)
					}
					return nil
				})
			}
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,text,asked_by,state) SELECT 'signed-ask-'||n,'operator_decision',$1,'Invented','fleet','open' FROM generate_series(1,2) n`, project)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,directed_by,started_at,ended_at,data) SELECT 'signed-job-'||n,'host_job','succeeded',$1,$2,now(),now(),
				jsonb_build_object('startedBy',jsonb_build_array(CASE n WHEN 1 THEN 'fleet:host-job' ELSE 'execution:signed-1' END)) FROM generate_series(1,2) n`, project, testOwnerEmail)
			write(func(q *Request) error {
				if err := questionsWithdraw(q, []string{"signed-ask-1"}); err != nil {
					return err
				}
				if err := pinsAsOwner(q); err != nil || q.person.Email != person.Email {
					return errors.Join(err, errors.New("the qualification does not act as the owner"))
				}
				if _, err := experimentTransition(q, "signed-lab", experimentEvent{To: "running"}); err != nil {
					return err
				}
				_, err := questionTransition(q, "signed-ask-2", questionEvent{To: "withdrawn"})
				return err
			})
			write(func(q *Request) error {
				q.person = person
				return experimentsStop(q, []string{"signed-lab"}, "invented")
			})
			rows, err := e.ownerStore.pool.Query(e.ctx, "SELECT subject || ' ' || verb, actor FROM activity WHERE subject LIKE '%:signed-lab%' OR subject LIKE '%:signed-ask-%' OR subject LIKE '%:signed-job-%'")
			if err != nil {
				t.Fatal(err)
			}
			signedBy, act, name := map[string]string{}, "", (*string)(nil)
			if _, err := pgx.ForEachRow(rows, []any{&act, &name}, func() error { signedBy[act] = deref(name); return nil }); err != nil {
				t.Fatal(err)
			}
			for act, want := range map[string]string{"experiment:signed-lab created": "fleet", "execution:signed-lab-pipeline_run finished": "fleet", "execution:signed-lab-pipeline_step finished": "fleet",
				"experiment:signed-lab-own created": testOwnerEmail, "execution:signed-lab-own-pipeline_run finished": testOwnerEmail, "execution:signed-lab-own-pipeline_step finished": testOwnerEmail, "experiment:signed-lab running": "fleet", "experiment:signed-lab stopped": testOwnerEmail, "question:signed-ask-1 withdrawn": "fleet",
				"question:signed-ask-2 withdrawn": "fleet", "execution:signed-job-1 finished": "fleet:host-job", "execution:signed-job-2 finished": "execution:signed-1"} {
				if signedBy[act] != want {
					t.Errorf("%s is signed %q, want %q", act, signedBy[act], want)
				}
			}
			lifecycleSQL(t, e, "DELETE FROM execution WHERE id LIKE 'signed-lab-%'")
			lifecycleSQL(t, e, "DELETE FROM activity WHERE subject LIKE 'execution:signed-lab-%'")
			// What a call did is told by the table that declares its tool, never by its name.
			for tool, want := range map[string]string{"thread_entries": "read", "my_access": "read", "connection_tools": "read", "run_jobs": "read", "web_search": "read", "bugsink_issues": "read", "youtrack_issue_get": "read",
				"task_update": "change", "server_restart": "change", "youtrack_command": "change", "edit_message_text": "change", "get_updates": "change", "sql_query": "read", "server_logs": "read", siteCallTool: "", projectReadinessTool: "", "http_request": "", "invented": ""} {
				if reads, known := callReads(tool); known != (want != "") || known && reads != (want == "read") {
					t.Errorf("a call of %s reads %v, known %v, want %q", tool, reads, known, want)
				}
			}
			// A message that a run wrote is that run's, though the row keeps the person whose rights it has.
			lifecycleSQL(t, e, "INSERT INTO session(id,project_id,directed_by) VALUES ('signed-talk',$1,$2)", project, testOwnerEmail)
			lifecycleSQL(t, e, `UPDATE execution SET session_id='signed-talk', data='{"traceActor":"execution:signed-1"}' WHERE id='signed-2'`)
			lifecycleSQL(t, e, "INSERT INTO message(id,session_id,execution_id,project_id,text,sent_by,payload) VALUES ('signed-message','signed-talk','signed-2',$1,'Invented','"+testOwnerEmail+"','{}')", project)
			if _, thread := e.callJSON(t, "POST", "/api/ops/thread_entries", doc{"key": doc{"session": "signed-talk"}, "limit": 5}, e.ownerHeaders()); !strings.Contains(string(jsonBytes(thread)), `"by":"Cx `+code+` for InvPM"`) {
				t.Errorf("a message that a run wrote: %s", jsonBytes(thread))
			}
			if _, wrote := e.callJSON(t, "POST", "/api/ops/history_view", doc{"sessionId": "signed-talk", "verbs": []string{"wrote"}}, e.ownerHeaders()); !strings.Contains(string(jsonBytes(wrote)), `"actor":"Cx `+code+` for InvPM"`) || !strings.Contains(string(jsonBytes(wrote)), `"text":"Invented"`) {
				t.Errorf("a message that a run wrote, in History: %s", jsonBytes(wrote))
			}
			// The first start of a task is Fleet's own, in the name of the person whose rights the run has.
			lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_build_object('traceActor',$1::text,'startedBy',jsonb_build_array('fleet:task')) WHERE id='signed-2'`, testOwnerEmail)
			if _, thread := e.callJSON(t, "POST", "/api/ops/thread_entries", doc{"key": doc{"session": "signed-talk"}, "limit": 5}, e.ownerHeaders()); !strings.Contains(string(jsonBytes(thread)), `"by":"Fleet"`) {
				t.Errorf("the first start of a task: %s", jsonBytes(thread))
			}
			// A message that a running turn took names its writer itself: the run does not know it.
			lifecycleSQL(t, e, `UPDATE message SET payload='{"writer":"execution:signed-1"}' WHERE id='signed-message'`)
			if _, thread := e.callJSON(t, "POST", "/api/ops/thread_entries", doc{"key": doc{"session": "signed-talk"}, "limit": 5}, e.ownerHeaders()); !strings.Contains(string(jsonBytes(thread)), `"by":"Cx `+code+` for InvPM"`) {
				t.Errorf("a message that a running turn took: %s", jsonBytes(thread))
			}
			// A bot renamed after the run started changes no signature of that run.
			lifecycleSQL(t, e, "UPDATE execution SET started_at=now() WHERE id='signed-1'")
			lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty,created_at)
				VALUES ('signed-bot',2,'Renamed','','pm','','','','',false,'{}',now()+interval '1 minute')`)
			lifecycleSQL(t, e, "UPDATE bot SET revision=2 WHERE id='signed-bot'")
			if _, card := e.callJSON(t, "POST", "/api/ops/entity_card", doc{"kind": "execution", "id": "signed-1"}, e.ownerHeaders()); !strings.Contains(string(jsonBytes(card)), `"text":"Cx `+code+` for InvPM"`) {
				t.Errorf("a run's own record: %s", jsonBytes(card))
			}
			// The references of a screen take one read for all runs and one for all results.
			lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,state)
				SELECT 'signed-result-'||n,$1,'prod','h'||n,1,'text/plain','invented.md','signed-1','stored' FROM generate_series(1,2) n`, project)
			refs := func(as *Request, want int, ids ...string) (calls uint32) {
				ctx, span := obs.Start(e.ctx, "refs", obs.KindInternal)
				var r contract.EntityRefsRequest
				for _, id := range ids {
					kind := contract.EntityKindExecution
					if strings.HasPrefix(id, "signed-result") {
						kind = contract.EntityKindResult
					}
					r.Refs = append(r.Refs, contract.EntityCardRequest{Kind: &kind, Id: &id})
				}
				if err := e.app.store.Read(ctx, as, func(q *Request) error {
					got, err := entityRefs(q, &r)
					if err == nil && len(got.Items) != want {
						t.Errorf("references to %v: %s", ids, jsonBytes(got))
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if span.End(nil); span.PgCalls == nil {
					t.Fatal("the references read nothing")
				}
				return *span.PgCalls
			}
			if few, many := refs(nil, 2, "signed-1", "signed-result-1"), refs(nil, 5, "signed-1", "signed-2", "signed-3", "signed-none", "signed-result-1", "signed-result-2"); many != few {
				t.Errorf("two references took %d database calls, six took %d", few, many)
			}
			// The batch keeps the rights: nothing of another project, and a Lab run only for an architect.
			lifecycleSQL(t, e, "INSERT INTO experiment(id,project_id,kind,pipeline_id) VALUES ('signed-ref-lab',$1,'single','invented')", project)
			lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,project_id,experiment_id) VALUES ('signed-trial','pipeline_run','succeeded',$1,'signed-ref-lab')", project)
			for _, c := range []struct {
				role, project string
				want          int
			}{{"architect", project, 3}, {"operator", project, 2}, {"architect", "desiign", 0}} {
				refs(&Request{app: e.app, person: &Person{Email: "reader@trial.test", Roles: []string{c.role}, Grants: []personGrant{{Kind: "project", ID: c.project}}}}, c.want, "signed-1", "signed-result-1", "signed-trial")
			}
			// A read that names a narrower kind of a run is touched by those changes only.
			lifecycleSQL(t, e, "INSERT INTO session(id,project_id,directed_by,bot_id) VALUES ('signed-bot-talk',$1,$2,'signed-bot')", project, testOwnerEmail)
			const insertRun, writeRun = "INSERT INTO execution(id,kind,project_id,session_id,state) VALUES ", "UPDATE execution SET data=coalesce(data,'{}')||'{\"invented\":1}' WHERE id="
			for _, c := range []struct{ id, sql, want string }{
				{"signed-own", insertRun + "('signed-own','agent_run','specq','signed-bot-talk','succeeded')", "bot_list nav_counts work_stalls_view"},
				{"signed-own", writeRun + "'signed-own'", "bot_list"},
				{"signed-other", insertRun + "('signed-other','agent_run','specq','signed-talk','succeeded')", "nav_counts work_stalls_view"},
				{"signed-other", writeRun + "'signed-other'", ""},
				{"signed-start", insertRun + "('signed-start','host_job','specq',NULL,'preparing')", "nav_counts work_stalls_view"},
				{"signed-start", writeRun + "'signed-start'", "nav_counts work_stalls_view"}, // for example another reason to wait
				{"signed-start", "UPDATE execution SET state='succeeded' WHERE id='signed-start'", "nav_counts work_stalls_view"},
			} {
				var cursor int64
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT max(seq) FROM change").Scan(&cursor); err != nil {
					t.Fatal(err)
				}
				lifecycleSQL(t, e, c.sql)
				var got []string
				for held := true; held; { // a running transaction of the app holds the feed back for a moment
					if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
						cs, _, _, waits, err := since(q.ctx(), q.tx, cursor, 500)
						held, got = waits, nil
						for _, x := range cs {
							for _, op := range []string{"bot_list", "nav_counts", "work_stalls_view"} {
								if x.Kind == "execution" && x.Id == c.id && slices.Contains(x.Touches, op) && !slices.Contains(got, op) {
									got = append(got, op)
								}
							}
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				if strings.Join(got, " ") != c.want {
					t.Errorf("%s touches %v, want %q", c.sql, got, c.want)
				}
			}
			for actor, want := range map[string]string{"execution:signed-1": "Cx " + code + " for InvPM", testOwnerEmail: strings.TrimPrefix(whom, " for "), deliveryActor: "Fleet", "operator": "unnamed", "": "Author unavailable"} {
				if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
					got, err := telegramAnswerHistory(q, "invented", "acceptance", "accepted", actor, nil, "en", "")
					if err == nil && got.Actor != want {
						t.Errorf("an answer of %q on a Telegram card reads %q, want %q", actor, got.Actor, want)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			for want, x := range map[string]db.HistoryExecutionActorsRow{
				"Cx T-INV-1" + whom:      {ID: "x", Harness: "codex", TaskCode: "T-INV-1", Number: 1, DirectedBy: testOwnerEmail},
				"Cl T-INV-1/2 for InvPM": {ID: "x", Harness: "claude", TaskCode: "T-INV-1", Number: 2, BotName: "Inv PM", DirectedBy: testOwnerEmail},
				"Ag T-INV-1/3 for Fleet": {ID: "x", Harness: "antigravity", TaskCode: "T-INV-1", Number: 3},
				"Cl InvPM":               {ID: "x", Harness: "claude", BotName: "Inv PM", BotTalk: true},
				"Cl Session for InvPM":   {ID: "x", Harness: "claude", BotName: "Inv PM", DirectedBy: testOwnerEmail},
			} {
				got := executionSignature(&Request{app: e.app}, x)
				if got.Text != want {
					t.Errorf("a run reads %q, want %q", got.Text, want)
				}
				if x.BotTalk {
					values := historyValues(contract.HistoryEntry{Signature: &got}, "", "", "")
					for field, match := range map[contract.HistoryField]bool{contract.HistoryFieldAnyRole: true, contract.HistoryFieldNoAgent: false} {
						if found := slices.ContainsFunc(values, func(v historyValue) bool { return v.field == field && v.value == "InvPM" }); found != match {
							t.Errorf("bot's own runs match %s=%v, want %v", field, found, match)
						}
					}
				}
			}
			const silent, active, recent, closed = "ms_access_silent", "ms_access_active", "ms_access_recent", "ms_access_closed"
			oldCall, recentCall := now.Add(-26*time.Hour).UnixMilli(), now.Add(-time.Hour).UnixMilli()
			for _, c := range []struct {
				chat, tool string
				at         int64
				outcome    contract.CallOutcome
			}{
				{silent, "task_get", oldCall, contract.CallOutcomeError},
				{active, "task_get", oldCall, contract.CallOutcomeError},
				{active, hubDoctorTool, recentCall, contract.CallOutcomeOk},
				{recent, "task_get", recentCall, contract.CallOutcomeError},
				{closed, "task_get", oldCall, contract.CallOutcomeError},
				{closed, "task_get", recentCall, contract.CallOutcomeOk},
			} {
				if err := e.app.recordHubToolRun(e.ctx, &as, c.chat, c.tool, hubToolOutcome{connection: "agent-hub", outcome: c.outcome}, c.at, 5); err != nil {
					t.Fatal(err)
				}
			}
			var access contract.AgentConnectionsListReply
			if code, reply := e.callJSON(t, "POST", "/api/ops/agent_connections_list", doc{"includeTools": true}, e.ownerHeaders()); code != 200 || json.Unmarshal(jsonBytes(reply), &access) != nil {
				t.Fatalf("external agents: HTTP %d %s", code, jsonBytes(reply))
			}
			i := slices.IndexFunc(access.ExternalAgents, func(a contract.ExternalAgent) bool { return a.Id == as.connID })
			if i < 0 || deref(access.ExternalAgents[i].Machine) != "invented-mac (stated by the agent)" {
				t.Fatalf("the machine a session states, on its connection: %s", jsonBytes(access.ExternalAgents))
			}
			for chat, want := range map[string]bool{silent: false, active: true, recent: true, closed: false} {
				failed := slices.ContainsFunc(access.ExternalAgents[i].Tools, func(tool contract.ExternalTool) bool {
					return tool.Tool == "task_get" && deref(tool.ChatId) == chat && tool.State == contract.ExternalToolStateFailed
				})
				if failed != want {
					t.Errorf("Access shows an open failure for %s: %t, want %t", chat, failed, want)
				}
			}
			// Two runs of one task that end one after the other are two entries, and one with ×2 only when the reader folds.
			for _, run := range []string{"signed-1", "signed-3"} {
				lifecycleSQL(t, e, "UPDATE execution SET started_at=now(),ended_at=now() WHERE id=$1", run)
			}
			// Two holds for one reason fold, one for another reason does not.
			for _, why := range []string{"Invented", "Invented", "Another"} {
				lifecycleSQL(t, e, "UPDATE task SET state='paused',pause_reason='held',hold_reason=$1 WHERE id='signed-task'", why)
				lifecycleSQL(t, e, "UPDATE task SET state='queued',pause_reason=NULL,hold_reason=NULL WHERE id='signed-task'")
			}
			run, hold := []string{"run"}, []string{"task"}
			for _, c := range []struct {
				body doc
				want []int64 // n of each entry
			}{{doc{"kinds": run}, []int64{1, 1}}, {doc{"kinds": run, "fold": true}, []int64{2}}, {doc{"kinds": run, "limit": 1}, []int64{1}},
				{doc{"kinds": hold, "outcome": "stopped"}, []int64{1, 1, 1}}, {doc{"kinds": hold, "outcome": "stopped", "fold": true}, []int64{1, 2}}} {
				c.body["taskId"] = "signed-task"
				var got contract.HistoryViewReply
				_, body := e.callJSON(t, "POST", "/api/ops/history_view", c.body, e.ownerHeaders())
				if json.Unmarshal(jsonBytes(body), &got) != nil || !slices.EqualFunc(got.Entries, c.want, func(x contract.HistoryEntry, n int64) bool { return x.N == n && (x.FirstSeq != nil) == (n > 1) }) || (got.NextCursor != nil) != (c.body["limit"] != nil) {
					t.Errorf("History of the signed task for %v: %s", c.body, jsonBytes(body))
				}
			}
			// A run under way, a Problem of the task and one admitted merge are entries too, each of a kind the reader can leave out.
			lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,project_id,harness,directed_by,task_id,started_at) VALUES ('signed-4','agent_run','running',$1,'codex',$2,'signed-task',now())", project, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data) VALUES ('shown','problem:invented:shown','direct',$1,'Invented wait: secret host','{"taskId":"signed-task","stallKind":"handoff","reason":"secret host"}')`, project)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,parent_execution_id,pipeline_id,started_at,ended_at,data) VALUES ('signed-5','pipeline_step','succeeded',$1,'signed-task','signed-4','invented',now(),now(),'{"id":"preview"}')`, project)
			lifecycleSQL(t, e, "UPDATE session SET title='Invented talk' WHERE id='signed-talk'")
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				p, err := q.db().ProblemGet(q.ctx(), "shown")
				talk, serr := sessionByID(q, "signed-talk")
				if err = errors.Join(err, serr); err != nil {
					return err
				}
				for _, x := range []struct {
					field      string
					prev, next any
					reason     string
				}{{"edited", nil, []string{"title"}, ""}, {"holdReason", "Invented", "Later words", ""}, {"dependency", task, "", "Done elsewhere"}, {"acceptance_refused", nil, doc{}, "No proof"}} {
					if err := audit(q, "task:signed-task", x.field, x.prev, x.next, auditExtra{ProjectID: ptr(project), Reason: x.reason}); err != nil {
						return err
					}
				}
				b := &contract.PublishingHostRecord{Repo: "invented", Number: 7}
				entry, merr := mergeEntry(q, project, "signed-task", b)
				return errors.Join(merr, markSessionArchived(q, &talk), problemHistory(q, p.Seq, p.ProjectID, "open", nil, "new", p.Text), problemHistory(q, p.Seq, p.ProjectID, "close", nil, "nothing-to-do", ""),
					problemHistory(q, p.Seq, p.ProjectID, "open", "cleared", "back", p.Text), audit(q, mergeRequestBinding(project, b), "merge_admitted", nil, nil, entry),
					audit(q, mergeReceiptBinding(project, "invented", b), "merge_admitted", nil, nil, entry))
			}); err != nil {
				t.Fatal(err)
			}
			wait := codeOf("shown") + " Invented wait: the hand-over waits."
			titled, step := code+" Invented signed task", "finished invented step preview"
			for want, body := range map[string]doc{
				strings.Join([]string{"merge admitted " + titled + " · invented#7", "returned " + wait, "closed " + wait, "opened " + wait, step, "started " + titled}, "\n"):                                         {"excludeKinds": hold, "limit": 6},
				strings.Join([]string{"merge admitted " + titled + " · invented#7", step, "finished " + titled}, "\n"):                                                                                                {"excludeKinds": []string{"task", "problem"}, "excludeVerbs": []string{"started"}, "limit": 3},
				strings.Join([]string{"returned " + wait, "closed " + wait, "opened " + wait}, "\n"):                                                                                                                  {"kinds": []string{"problem"}},
				strings.Join([]string{"acceptance refused " + titled + " · No proof", "dependency changed " + titled + " · Done elsewhere", "reason changed " + titled + " · Later words", "edited " + titled}, "\n"): {"kinds": hold, "limit": 4},
				"archived Invented talk": {"kinds": []string{"conversation"}, "sessionId": "signed-talk", "excludeVerbs": []string{"wrote"}},
				"edited " + titled:       {"verbs": []string{"edited", "opened"}, "kinds": hold},
				"started " + titled:      {"kinds": run, "actor": "codex", "since": time.Now().Add(-time.Hour).UnixMilli(), "limit": 1},
				"":                       {"until": 1},
			} {
				if body["sessionId"] == nil {
					body["taskId"] = strings.ToLower(code) // a code asks for the same task as its id
				}
				_, reply := e.callJSON(t, "POST", "/api/ops/history_view", body, e.ownerHeaders())
				body["projectId"] = project
				hub, err := e.app.dispatchHubTool(e.ctx, httptest.NewRequest("POST", "/mcp", nil), &as, "history_view", jsonBytes(body))
				for reader, reply := range map[string]any{"the page": reply, "an outside agent": hub.result} {
					var got contract.HistoryViewReply
					_ = json.Unmarshal(jsonBytes(reply), &got)
					var words []string
					for _, x := range got.Entries {
						why := jsonPathString(jsonBytes(x.Detail), "reason")
						if why != "" {
							why = " · " + why
						}
						words = append(words, x.Verb+" "+x.Title+why)
					}
					if err != nil || strings.Join(words, "\n") != want {
						t.Errorf("History of %s for %v: %v\n%s\nwant:\n%s", reader, body, err, strings.Join(words, "\n"), want)
					}
				}
			}
			// Where Fleet put a run, or why it found no place, are entries of their own, also folded. Only the decision
			// that tells of a wait is one, and a reader limited to the project gets the route and the plain cause.
			for _, x := range []struct {
				said, cause, winner string
				told                bool
			}{{"invented-host is full (1 of 2)", "full", "", true}, {"invented-host is full (2 of 2)", "full", "", false}, {"invented-host is down", "route_down", "", true},
				{"", "", `{"host":"invented-host","harness":"codex","model":"invented-model","move":{"reason":"other-host is down"}}`, false}, {"", "", `{"host":"invented-host","harness":"codex","model":"invented-model"}`, false}} {
				lifecycleSQL(t, e, "UPDATE execution SET data=jsonb_build_object('waitDetail',$1::text,'startWaitTold',$2::boolean,'dispatchPlacementWait',jsonb_build_object('code',$3::text)) WHERE id='signed-4'", x.said, x.told, x.cause)
				lifecycleSQL(t, e, "INSERT INTO route_decision(execution_id,project_id,host_id,candidates,winner) VALUES ('signed-4',$1,'asking-host',jsonb_build_array(jsonb_build_object('cause',$2::text)),nullif($3::text,'')::jsonb)", project, x.cause, x.winner)
			}
			lifecycleSQL(t, e, "INSERT INTO person(email,name,roles) VALUES ('operator@invented.test','operator@invented.test','{operator}')")
			lifecycleSQL(t, e, "INSERT INTO person_grant(email,object_kind,object_id) VALUES ('operator@invented.test','project',$1)", project)
			checkHistorySearch := func(who *Person, filter doc, want int64) {
				t.Helper()
				read := func(op string, request doc, reply any) {
					t.Helper()
					out, err := e.app.runOp(&Request{app: e.app, person: who}, op, jsonBytes(request), nil)
					if err != nil {
						t.Fatal(err)
					}
					if err := json.Unmarshal(jsonBytes(out), reply); err != nil {
						t.Fatal(err)
					}
				}
				var rows contract.HistoryViewReply
				var summary contract.HistorySummaryReply
				var suggestions contract.HistorySuggestionsReply
				read("history_view", filter, &rows)
				if rows.Period == nil || rows.Period.Since == nil || rows.Period.Until == nil {
					t.Fatalf("History did not report its effective search period: %+v", rows.Period)
				}
				filter["since"], filter["until"] = *rows.Period.Since, *rows.Period.Until
				read("history_summary", doc{"filter": filter}, &summary)
				read("history_suggestions", doc{"filter": filter, "field": "kind"}, &suggestions)
				var intervals, suggested int64
				for _, interval := range summary.Intervals {
					intervals += interval.Events
				}
				for _, v := range suggestions.Suggestions {
					suggested += v.Count
				}
				if int64(len(rows.Entries)) != want || summary.Events != want || len(summary.Intervals) != 60 || intervals != want || suggested != want {
					t.Errorf("History search %q for %s: rows %d, events %d, interval events %d, suggestion events %d, want %d",
						filter["query"], who.Email, len(rows.Entries), summary.Events, intervals, suggested, want)
				}
			}
			lifecycleSQL(t, e, "INSERT INTO person(email,name,roles) VALUES ('history-search@example.test','Viewer','{viewer}')")
			lifecycleSQL(t, e, "INSERT INTO person_grant(email,object_kind,object_id) VALUES ('history-search@example.test','project',$1)", project)
			for _, who := range []*Person{person, {Email: "operator@invented.test"}, {Email: "history-search@example.test"}} {
				var reasonMatches int64
				if who == person {
					reasonMatches = 1
				}
				checkHistorySearch(who, doc{"taskId": "signed-task", "verbs": []string{"placed", "not placed"}, "query": "OTHER HOST down"}, reasonMatches)
				checkHistorySearch(who, doc{"taskId": "signed-task", "verbs": []string{"placed", "not placed"}, "query": "not placed Fleet"}, 2)
				checkHistorySearch(who, doc{"taskId": "signed-task", "verbs": []string{"placed", "not placed"}, "query": "not placed Fleet",
					"conditions": []doc{{"field": "operation", "value": "not placed", "exclude": true}}}, 0)
				checkHistorySearch(who, doc{"sessionId": "signed-talk", "verbs": []string{"wrote"}, "query": "Message InvPM Codex"}, 1)
				checkHistorySearch(who, doc{"sessionId": "signed-talk", "verbs": []string{"wrote"},
					"conditions": []doc{{"field": "anyRole", "value": "InvPM"}, {"field": "agent", "value": "codex"}}}, 1)
				checkHistorySearch(who, doc{"sessionId": "signed-talk", "verbs": []string{"wrote"},
					"conditions": []doc{{"field": "noAgent", "value": "InvPM"}, {"field": "agent", "value": "codex"}}}, 0)
			}
			// Ingest order and event time can differ. The cursor follows the
			// exact event time used by search instead of dropping lower seqs.
			lifecycleSQL(t, e, "UPDATE activity SET at=at-interval '1 day' WHERE seq=(SELECT max(seq) FROM activity WHERE group_key LIKE 'route_decision:%')")
			filter := doc{"taskId": "signed-task", "verbs": []string{"placed", "not placed"}, "limit": 1}
			for _, extra := range []doc{{"query": "Fleet placed"}, {"eventTime": true}} {
				for k, v := range filter {
					extra[k] = v
				}
				var last *contract.HistoryEntry
				for i := range 4 {
					reply, err := e.app.runOp(&Request{app: e.app, person: person}, "history_view", jsonBytes(extra), nil)
					if err != nil {
						t.Fatal(err)
					}
					page := reply.(contract.HistoryViewReply)
					if len(page.Entries) != 1 || (page.NextCursor == nil) != (i == 3) {
						t.Fatalf("History search page %d: %+v", i, page)
					}
					row := page.Entries[0]
					if last != nil && (row.At > last.At || row.At == last.At && row.Seq >= last.Seq) {
						t.Errorf("History search cursor returned %d at %v after %d at %v", row.Seq, row.At, last.Seq, last.At)
					}
					last, extra["before"] = &row, page.NextCursor
				}
			}
			// Cross the first search batch and the unprefixed suggestion limit
			// with events written by the normal tool-run activity trigger.
			lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,project_id,directed_by,started_at,ended_at,data) "+
				"SELECT 'history-batch-' || n, 'tool_run', 'succeeded', $1, $2, now(), now(), "+
				"jsonb_build_object('agentConnectionId','batch-connection','mcpSessionId',CASE WHEN n <= 2 THEN 'batch-rename' ELSE 'batch-other' END, "+
				"'clientClaim','codex','tool','batchprobe:' || (n%45)) FROM generate_series(1,541) n", project, testOwnerEmail)
			for i, name := range []string{"Alpha", "Beta"} {
				stated := time.Now().Add(time.Duration(-14+i) * 24 * time.Hour)
				lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,at,value) VALUES ($1,$2,'agent-session:batch-connection/batch-rename','signature',$3,$4::jsonb)",
					newID(), testOwnerEmail, stated, string(jsonBytes(signatureOf("codex", name, "Invented"))))
				lifecycleSQL(t, e, "UPDATE activity SET at=$2 WHERE subject=$1", fmt.Sprintf("execution:history-batch-%d", i+1), stated.Add(time.Hour))
			}
			batchFilter := doc{"query": "batchprobe",
				"conditions": []doc{{"field": "kind", "value": "call"}, {"field": "project", "value": project}}}
			askHints := func(field, prefix string) []contract.HistorySuggestion {
				t.Helper()
				out, err := e.app.runOp(&Request{app: e.app, person: person}, "history_suggestions",
					jsonBytes(doc{"filter": batchFilter, "field": field, "prefix": prefix}), nil)
				if err != nil {
					t.Fatal(err)
				}
				return out.(contract.HistorySuggestionsReply).Suggestions
			}
			if hints := askHints("project", "Specq"); len(hints) != 1 || hints[0].Value != project || hints[0].Label == "" {
				t.Errorf("project suggestions by readable name: %+v", hints)
			}
			if hints := askHints("operation", ""); len(hints) != 40 || hints[0].Value != "batchprobe:1" || hints[0].Count != 13 {
				t.Errorf("top operation suggestions: %+v", hints)
			}
			if hints := askHints("session", "Alpha"); len(hints) != 1 || hints[0].Count != 2 || !strings.Contains(hints[0].Label, "Alpha") {
				t.Errorf("suggestion for a past session name: %+v", hints)
			}
			date := time.Date(2025, time.December, 18, 23, 30, 0, 0, time.UTC)
			lifecycleSQL(t, e, "UPDATE activity SET at=$1 WHERE subject='execution:history-batch-1'", date)
			checkHistorySearch(person, doc{"query": "19 Dec batchprobe", "timezone": "Asia/Bangkok", "since": date.Add(-time.Hour).UnixMilli(), "until": date.Add(time.Hour).UnixMilli()}, 1)
			lifecycleSQL(t, e, "DELETE FROM activity WHERE subject LIKE 'execution:history-batch-%'")
			lifecycleSQL(t, e, "DELETE FROM execution_totals WHERE execution_id LIKE 'history-batch-%'")
			lifecycleSQL(t, e, "DELETE FROM execution WHERE id LIKE 'history-batch-%'")
			lifecycleSQL(t, e, "DELETE FROM audit_log WHERE target='agent-session:batch-connection/batch-rename'")
			lifecycleSQL(t, e, "DELETE FROM person_grant WHERE email='history-search@example.test'")
			lifecycleSQL(t, e, "DELETE FROM person WHERE email='history-search@example.test'")
			for who, c := range map[*Person][]string{
				person: {"placed on invented-host, codex invented-model: ", "placed on invented-host, codex invented-model: other-host is down", "not placed on , : invented-host is down", "not placed on , : invented-host is full (1 of 2)"},
				{Email: "operator@invented.test", Roles: []string{"operator"}, Grants: []personGrant{{"project", project}}}: {"placed on invented-host, codex invented-model: ", "placed on invented-host, codex invented-model: ", "not placed on , : Eligible routes are down", "not placed on , : "},
			} {
				for _, fold := range []bool{false, true} {
					reply, err := e.app.runOp(&Request{app: e.app, person: who}, "history_view", jsonBytes(doc{"taskId": "signed-task", "verbs": []string{"placed", "not placed"}, "fold": fold}), nil)
					var got contract.HistoryViewReply
					_ = json.Unmarshal(jsonBytes(reply), &got)
					var said []string
					for _, x := range got.Entries {
						d := jsonBytes(x.Detail)
						said = append(said, x.Verb+" on "+deref(x.HostId)+", "+strings.TrimSpace(jsonPathString(d, "harness")+" "+jsonPathString(d, "model"))+": "+jsonPathString(d, "reason"))
						if deref(x.Actor) != "Fleet" || x.Title != titled || x.N != 1 {
							t.Errorf("a placement in History: %s", jsonBytes(x))
						}
					}
					if err != nil || !slices.Equal(said, c) || strings.Contains(string(jsonBytes(reply)), "asking-host") {
						t.Errorf("placements for %s, fold %v: %v %q, want %q", who.Email, fold, err, said, c)
					}
				}
			}
			lifecycleSQL(t, e, "DELETE FROM activity WHERE group_key LIKE 'route_decision:%'")
			lifecycleSQL(t, e, "DELETE FROM person_grant WHERE email='operator@invented.test'")
			lifecycleSQL(t, e, "DELETE FROM person WHERE email='operator@invented.test'")
			// An entry whose run is gone takes its title from the entry's own task, else from its conversation. A message that is
			// gone is no entry.
			lifecycleSQL(t, e, `INSERT INTO activity(kind,verb,outcome,section,subject,project_id,task_id,session_id,group_key) VALUES
				('run','finished','ok','work','execution:signed-gone',$1,'signed-task','signed-talk','signed-gone'),
				('run','finished','ok','work','execution:signed-gone',$1,NULL,'signed-talk','signed-gone'),
				('conversation','wrote','info','work','message:signed-gone',$1,NULL,'signed-talk','signed-gone')`, project)
			var gone contract.HistoryViewReply
			_, left := e.callJSON(t, "POST", "/api/ops/history_view", doc{"sessionId": "signed-talk", "limit": 2}, e.ownerHeaders())
			if err := json.Unmarshal(jsonBytes(left), &gone); err != nil || len(gone.Entries) != 2 || gone.Entries[0].Title != "Invented talk" || gone.Entries[1].Title != titled {
				t.Errorf("entries whose run or message is gone: %v %s", err, jsonBytes(left))
			}
			lifecycleSQL(t, e, "DELETE FROM activity WHERE group_key='signed-gone'")
			// A folded row keeps the newest title even when an older failure supplies its subject.
			lifecycleSQL(t, e, "INSERT INTO session(id,project_id,directed_by) VALUES ('folded-title-talk',$1,$2)", project, testOwnerEmail)
			const insertFoldedRun = `INSERT INTO execution(id,kind,state,project_id,session_id,harness,started_at,ended_at)
				VALUES ($1,'agent_run',$2,$3,'folded-title-talk','codex',now(),now())`
			lifecycleSQL(t, e, insertFoldedRun, "folded-title-older", "failed", project)
			lifecycleSQL(t, e, insertFoldedRun, "folded-title-newer", "succeeded", project)
			lifecycleSQL(t, e, "UPDATE execution SET task_id='signed-task' WHERE id='folded-title-older'")
			_, newest := e.callJSON(t, "POST", "/api/ops/history_view", doc{"sessionId": "folded-title-talk", "kinds": []string{"run"}, "limit": 1}, e.ownerHeaders())
			_, combined := e.callJSON(t, "POST", "/api/ops/history_view", doc{"sessionId": "folded-title-talk", "kinds": []string{"run"}, "fold": true}, e.ownerHeaders())
			var newestTitle, combinedTitle contract.HistoryViewReply
			if err := errors.Join(json.Unmarshal(jsonBytes(newest), &newestTitle), json.Unmarshal(jsonBytes(combined), &combinedTitle)); err != nil ||
				len(newestTitle.Entries) != 1 || len(combinedTitle.Entries) != 1 {
				t.Fatalf("unexpected History replies: %v, newest %s, folded %s", err, jsonBytes(newest), jsonBytes(combined))
			}
			latest, foldedTitle := newestTitle.Entries[0], combinedTitle.Entries[0]
			if latest.Outcome != "ok" || foldedTitle.Outcome != "failed" || foldedTitle.N != 2 || foldedTitle.Subject != "execution:folded-title-older" ||
				foldedTitle.Seq != latest.Seq || foldedTitle.Title != latest.Title {
				t.Errorf("folded History should keep the newest title and sequence: newest %s, folded %s", jsonBytes(newest), jsonBytes(combined))
			}
			for _, body := range []doc{{"taskId": "T-ZZ-1"}, {"taskId": "no-such-task"}, {"sessionId": code}} {
				if status, reply := e.callJSON(t, "POST", "/api/ops/history_view", body, e.ownerHeaders()); status != 400 {
					t.Errorf("History of %v, which nobody can read: %d %s", body, status, jsonBytes(reply))
				}
			}
			// A review's verdict is one entry of its task, signed by the reviewer; the same verdict read again and an unreadable one add none.
			lifecycleSQL(t, e, "INSERT INTO review_result_work(execution_id,status,delivered_at) SELECT id,'completed',now() FROM execution WHERE id IN ('signed-1','signed-2','signed-3')")
			for _, x := range [][2]string{{"signed-1", "Fail. One place is missed"}, {"signed-2", "Pass"}, {"signed-2", "Pass"}, {"signed-3", "Unclear"}} {
				write(func(q *Request) error {
					_, err := recordReviewVerdict(q, &agentSession{ReviewTaskID: "signed-task"}, &agentExecution{ID: x[0], ProjectID: project}, "## Verdict\n\n"+x[1]+"\n")
					return err
				})
			}
			var reviews contract.HistoryViewReply
			_, reviewed := e.callJSON(t, "POST", "/api/ops/history_view", doc{"taskId": "signed-task", "kinds": []string{"delivery"}, "excludeVerbs": []string{"merge admitted"}}, e.ownerHeaders())
			_ = json.Unmarshal(jsonBytes(reviewed), &reviews)
			var verdicts []string
			for _, x := range reviews.Entries {
				verdicts = append(verdicts, strings.Join([]string{deref(x.ActorId), deref(x.Actor), string(x.Section), x.Title, x.Verb, string(x.Outcome), jsonPathString(jsonBytes(x.Detail), "reason")}, " | "))
			}
			if want := []string{"execution:signed-2 | Cl " + code + "/2" + whom + " | system | " + titled + " | review passed | ok | ", "execution:signed-1 | Cx " + code + " for InvPM | system | " + titled + " | review failed | stopped | One place is missed"}; !slices.Equal(verdicts, want) {
				t.Errorf("the review verdicts in History: %q, want %q", verdicts, want)
			}
			// A host's update that did not succeed is an entry with its reason; one under way or done is none.
			lifecycleSQL(t, e, "INSERT INTO host(id,host_id,state) VALUES('host:invented-host','invented-host','active')")
			defer lifecycleSQL(t, e, "DELETE FROM host WHERE id='host:invented-host'")
			write(func(q *Request) (err error) {
				for _, r := range []contract.UpdateResult{{Version: "1.2", State: contract.UpdateStateError, Error: ptr("No space")}, {Version: "1.3", State: contract.UpdateStatePending},
					{Version: "1.3", State: contract.UpdateStateFailed}, {Version: "1.3", State: contract.UpdateStateOk}} {
					err = errors.Join(err, hostUpdateRecord(q, "invented-host", testOwnerEmail, "", nil, nil, r))
				}
				return err
			})
			var updates contract.HistoryViewReply
			_, updated := e.callJSON(t, "POST", "/api/ops/history_view", doc{"hostId": "invented-host", "kinds": []string{"release"}, "outcome": "failed"}, e.ownerHeaders())
			if err := json.Unmarshal(jsonBytes(updated), &updates); err != nil || len(updates.Entries) != 2 || updates.Entries[0].Verb != "rolled back" || updates.Entries[1].Verb != "failed" ||
				updates.Entries[1].Title != "Update to 1.2" || jsonPathString(jsonBytes(updates.Entries[1].Detail), "reason") != "No space" {
				t.Errorf("the updates of a host that did not succeed, in History: %v %s", err, jsonBytes(updated))
			}
			// The bad end of a run that never started and of a host job is an entry, once; a readiness check and a good job are none.
			for _, x := range [][3]string{{"early", "agent_run", "failed"}, {"queued", "agent_run", "cancelled"}, {"publishing", "host_job", "failed"}, {"readiness", "host_job", "failed"}, {"artifact-verify", "host_job", "succeeded"}} {
				lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,project_id,harness,host_id,data) VALUES ('unstarted-'||$1,$2::text::execution_kind,'preparing',$3,CASE WHEN $2='agent_run' THEN 'codex' END,'invented-host','{}')", x[0], x[1], project)
				lifecycleSQL(t, e, "INSERT INTO command(id,execution_id,host_id,kind) VALUES ('unstarted-'||$1,'unstarted-'||$1,'invented-host',$1)", x[0])
				lifecycleSQL(t, e, "UPDATE execution SET state=$2::text::execution_state, ended_at=now() WHERE id='unstarted-'||$1", x[0], x[2])
				if x[2] != "succeeded" {
					lifecycleSQL(t, e, "UPDATE execution SET started_at=now() WHERE id='unstarted-'||$1", x[0])
				}
			}
			var unstarted contract.HistoryViewReply
			_, ended := e.callJSON(t, "POST", "/api/ops/history_view", doc{"hostId": "invented-host", "kinds": []string{"run"}}, e.ownerHeaders())
			_ = json.Unmarshal(jsonBytes(ended), &unstarted)
			var ends []string
			for _, x := range unstarted.Entries {
				ends = append(ends, x.Title+" "+x.Verb+" "+string(x.Outcome))
			}
			if want := []string{"Publishing failed failed", "codex run stopped before its start stopped", "codex run failed before its start failed"}; !slices.Equal(ends, want) {
				t.Errorf("runs that never started and failed host jobs in History: %q, want %q", ends, want)
			}
			// A start that failed on one host is a failed copy of the run that went on: a neutral row beside it, no failure.
			lifecycleSQL(t, e, "INSERT INTO session(id,project_id,directed_by) VALUES ('unstarted-talk',$1,$2)", project, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,session_id,harness,host_id,started_at,ended_at,data) VALUES ('unstarted-went-on','agent_run','succeeded',$1,'unstarted-talk','codex','invented-host',now(),now(),'{}')`, project)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,session_id,harness,host_id,ended_at,data) VALUES ('unstarted-moved','agent_run','failed',$1,'unstarted-talk','codex','invented-host',now(),'{"hostFaultOf":"unstarted-went-on"}')`, project)
			var moved contract.HistoryViewReply
			_, folded := e.callJSON(t, "POST", "/api/ops/history_view", doc{"sessionId": "unstarted-talk", "kinds": []string{"run"}, "fold": true}, e.ownerHeaders())
			_ = json.Unmarshal(jsonBytes(folded), &moved)
			if x := moved.Entries; len(x) != 2 || x[0].Verb != "start failed, moved on" || x[0].Outcome != "info" || deref(x[0].HostId) != "invented-host" || x[1].Verb != "finished" || x[1].Outcome != "ok" || x[1].N != 1 {
				t.Errorf("a start that failed on one host and moved on, in History: %s", jsonBytes(folded))
			}
			lifecycleSQL(t, e, "DELETE FROM command WHERE id LIKE 'unstarted-%'")
			lifecycleSQL(t, e, "DELETE FROM execution_totals WHERE execution_id LIKE 'unstarted-%'")
			lifecycleSQL(t, e, "DELETE FROM execution WHERE id LIKE 'unstarted-%'")
			lifecycleSQL(t, e, "DELETE FROM session WHERE id='unstarted-talk'")
			// A merge outside Fleet names its author, and the agent only when the request's own text does.
			write(func(q *Request) (err error) {
				for n, body := range []string{"By hand, about claude", "Words\n\nGenerated with [Claude Code](https://invented.example)\n"} {
					p := dhPull{ghPull: ghPull{Number: int64(n + 1), Title: "Invented change", Body: body}}
					p.User.Login = "dev"
					err = errors.Join(err, outsideMerge(q, project, "invented/repo", p))
				}
				return err
			})
			// It names the person who has the login in their settings, and nobody once a second person has it.
			for _, c := range []struct {
				set    doc
				status int
				whom   string
			}{{doc{"githubLogin": "not a login"}, 400, "dev"}, {doc{"githubLogin": "Dev"}, 200, "Owner"}, {doc{"githubLogin": "dev", "email": "outsider@trial.test"}, 200, "dev"},
				{doc{"githubLogin": "", "email": "outsider@trial.test"}, 200, "Owner"}, {doc{"githubLogin": ""}, 200, "dev"}} {
				if status, out := e.callJSON(t, "POST", "/api/ops/person_settings_set", c.set, e.ownerHeaders()); status != c.status {
					t.Errorf("a GitHub login in the settings, %v: %d %s", c.set, status, jsonBytes(out))
				}
				var merges contract.HistoryViewReply
				_, merged := e.callJSON(t, "POST", "/api/ops/history_view", doc{"actor": "github:dev", "kinds": []string{"delivery"}, "inspect": true}, e.ownerHeaders())
				if err := json.Unmarshal(jsonBytes(merged), &merges); err != nil || len(merges.Entries) != 2 || deref(merges.Entries[0].Actor) != "Cl Session for "+c.whom || deref(merges.Entries[1].Actor) != c.whom ||
					merges.Entries[0].Verb+" "+merges.Entries[0].Title != "merged Invented change · invented/repo#2" {
					t.Errorf("merges outside Fleet in History after %v: %v %s", c.set, err, jsonBytes(merged))
					continue
				}
				for i, entry := range merges.Entries {
					has := func(field contract.HistoryField) bool {
						return slices.ContainsFunc(entry.Filters, func(v contract.HistoryEventFilter) bool {
							return v.Field == field && v.Value == c.whom
						})
					}
					if !has(contract.HistoryFieldAnyRole) || has(contract.HistoryFieldNoAgent) != (i == 1) {
						t.Errorf("History represented-party facets for external merge: %+v", entry.Filters)
					}
				}
			}
			// The owner's outside agent reads and sets the owner's login and nothing else of the settings; History names the session.
			// Another person's agent has neither operation.
			stranger := &hubAuthContext{person: &Person{Email: "outsider@trial.test", Roles: []string{"architect"}, Grants: []personGrant{{Kind: "*"}}}, connID: conn}
			for _, c := range []struct {
				by     *hubAuthContext
				op     string
				body   doc
				status int
				want   string
			}{{stranger, "person_settings_set", doc{"githubLogin": "dev"}, 403, ""}, {stranger, "person_settings_get", doc{}, 403, ""},
				{stranger, "people_list", doc{}, 403, ""}, {auth, "people_list", doc{"manage": true}, 403, ""},
				{auth, "person_settings_set", doc{"githubLogin": "dev", "email": "outsider@trial.test"}, 403, ""}, {auth, "person_settings_get", doc{"email": "outsider@trial.test"}, 403, ""},
				{auth, "person_settings_set", doc{"githubLogin": "dev", "timezone": "Europe/Nicosia"}, 403, ""}, {auth, "person_settings_set", doc{"githubLogin": "not a login"}, 400, ""},
				{auth, "person_settings_set", doc{"githubLogin": "Dev"}, 200, `{"githubLogin":"Dev"}`}, {auth, "person_settings_get", doc{}, 200, `{"githubLogin":"Dev"}`},
				{auth, "person_settings_set", doc{"githubLogin": ""}, 200, `{"githubLogin":""}`}} {
				out, err := e.app.dispatchHubFleetOp(e.ctx, httptest.NewRequest("POST", "/mcp", nil), &hubFleetCall{auth: c.by, sessionID: "ms_login.signature", started: time.Now()}, c.op, jsonBytes(c.body))
				status := 200
				if err != nil {
					status, _, _ = errorAnswer(err)
				}
				if status != c.status || err == nil && string(jsonBytes(out.result)) != c.want {
					t.Errorf("%s %v by an outside agent: %d %s (%v), want %d %s", c.op, c.body, status, jsonBytes(out.result), err, c.status, c.want)
				}
			}
			if out, err := e.app.dispatchHubFleetOp(e.ctx, httptest.NewRequest("POST", "/mcp", nil), &hubFleetCall{auth: auth, sessionID: "ms_login.signature", started: time.Now()}, "people_list", jsonBytes(doc{})); err != nil ||
				!strings.Contains(string(jsonBytes(out.result)), "member@trial.test") {
				t.Errorf("the people an outside agent of the owner reads: %s (%v)", jsonBytes(out.result), err)
			}
			var login contract.HistoryViewReply
			if _, body := e.callJSON(t, "POST", "/api/ops/history_view", doc{"kinds": []string{"access"}, "limit": 1}, e.ownerHeaders()); json.Unmarshal(jsonBytes(body), &login) != nil || len(login.Entries) != 1 ||
				!strings.HasPrefix(deref(login.Entries[0].ActorId), outsideSessionPrefix+conn) || jsonPathString(jsonBytes(login.Entries[0].Detail), "field") != "githubLogin" {
				t.Errorf("the login an outside agent set, in History: %s", jsonBytes(body))
			}
			// A changed setting or access, a release and a delivery step read as a sentence with the name of the thing, never its id.
			const uuid = "0a1b2c3d-0000-4000-8000-000000000001"
			lifecycleSQL(t, e, "INSERT INTO person_group(id,name) VALUES ('"+uuid+"','Readers')")
			lifecycleSQL(t, e, "INSERT INTO question(id,kind,project_id,text,state) VALUES ('long-words','agent_question',$1,repeat('q',400),'withdrawn')", project)
			lifecycleSQL(t, e, `INSERT INTO definition_revision SELECT (jsonb_populate_record(r, jsonb_build_object('revision', v.n, 'content', v.content))).* FROM definition_revision r,
				(VALUES (900,'{"contextFiles":[{"path":"a.md","text":"Old"}],"description":"This & that","settings":{"contextFiles":["a.md"],"repos":[],"name":"Invented"}}'),
				(901,'{"contextFiles":[{"path":"a.md","text":"New"}],"description":"This \u0026 that","settings":{"contextFiles":["a.md"],"repos":[1],"name":"Invented","liveCheck":{}}}')) v(n,content)
				WHERE r.kind='project' AND r.id=$1 AND r.revision=(SELECT max(revision) FROM definition_revision WHERE kind='project' AND id=$1)`, project)
			defer lifecycleSQL(t, e, "DELETE FROM definition_revision WHERE kind='project' AND id=$1 AND revision>=900", project)
			changes := []struct {
				target, field string
				prev, next    any
				want          string
			}{
				{"bot:signed-bot", "paused", false, true, "Bot Renamed paused"}, {"bot:signed-bot", "paused", true, false, "Bot Renamed resumed"},
				{"definition:project/fin", "revision", 8, 9, "Project fin saved as revision 9"}, {"trigger:" + uuid, "revision", 1, 2, "Trigger saved as revision 2"},
				{"definition:project/" + project, "revision", 900, 901, "Project " + project + " saved as revision 901: context files, live check, repos"}, {"access-grant:grant:" + uuid, "state", "provisioning", "failed", "failed: Access grant failed"},
				{"deleted-account:" + uuid, "account", "invented-account", "deleted", "Account invented-account removed"},
				{"host:invented-host", "harnesses", doc{"claude": doc{"allowed": true}, "codex": doc{"allowed": false}}, doc{"claude": doc{"allowed": true}, "codex": doc{"allowed": true}}, "Host invented-host agents changed: codex allowed"},
				{"host:invented-host", "release", "1.2", "1.3", "Host invented-host updated from 1.2 to 1.3"}, {"host:invented-host", "maxConcurrent", 3, nil, "Host invented-host run limit removed"},
				{installationBalanceTarget, capacityField, doc{"loadPerCpu": 2}, doc{"loadPerCpu": 2, "freeMemoryGiB": 5}, "Balancing capacity numbers changed: free memory that stays 3 to 5 GiB"},
				{installationBalanceTarget, "harnessPreferences.codex", nil, doc{"value": "prefer", "setBy": testOwnerEmail, "setAt": 1}, "Balancing preference for codex changed: normal to prefer"},
				{installationBalanceTarget, "harnessPreferences.claude", doc{"value": "avoid", "setBy": testOwnerEmail, "setAt": 1}, nil, "Balancing preference for claude changed: avoid to normal"},
				{installationBalanceTarget, "weights", nil, []int{4, 6, 0}, "Balancing shares changed: none to codex 4, antigravity 6"},
				{"account:" + uuid, "intake", "all", "paused", "Account intake changed from all to paused"}, {"access-grant:grant:" + uuid, "state", "asked", "provisioning", "Access grant being set up"},
				{"person-group:" + uuid, "member:" + testOwnerEmail, false, true, "Group Readers member Owner added"}, {"person-group:" + uuid, "project:fin", true, false, "Group Readers no longer has project fin"},
				{"publishing:invented/repo", "mark_ready", nil, doc{"number": 7, "title": "Draft: Invented", "body": strings.Repeat("x", 3000)}, "Invented · invented/repo#7 marked ready"},
				{"publishing:Invented/My_Repo", "request_merge", nil, nil, "A change in Invented/My_Repo merge requested"},
			}
			write(func(q *Request) (err error) {
				for _, c := range changes {
					err = errors.Join(err, audit(q, c.target, c.field, c.prev, c.next, auditExtra{ProjectID: ptr(project)}))
				}
				return err
			})
			var said contract.HistoryViewReply
			_, words := e.callJSON(t, "POST", "/api/ops/history_view", doc{"kinds": []string{"settings", "access", "release", "delivery", "question"}, "projectIds": []string{project}, "limit": 50}, e.ownerHeaders())
			_ = json.Unmarshal(jsonBytes(words), &said)
			var lines []string
			for _, x := range said.Entries {
				line := x.Title + " " + x.Verb
				if x.Outcome == contract.HistoryOutcomeFailed {
					line = "failed: " + line
				}
				lines = append(lines, line)
			}
			for _, c := range append(changes, struct {
				target, field string
				prev, next    any
				want          string
			}{want: strings.Repeat("q", 300) + "… asked"}) {
				if !slices.Contains(lines, c.want) {
					t.Errorf("History has no %q for %s %s:\n%s", c.want, c.target, c.field, strings.Join(lines, "\n"))
				}
			}
			// Equal calls of one session side by side are one row with ×N, only when the reader folds; a failed one stays a row.
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,directed_by,started_at,ended_at,data)
				SELECT 'alike-'||n,'tool_run',c.state::execution_state,$1,$2,now(),now(),jsonb_build_object('agentConnectionId','ac_invented','mcpSessionId',c.session||'.'||n,'tool',c.tool,'status',CASE WHEN n = 5 THEN 400 ELSE 0 END,'ms',0)
				|| CASE WHEN n = 5 THEN '{"sqlState":"42703","errorCode":"query-refused"}'::jsonb ELSE '{}'::jsonb END
				FROM (VALUES (1,'one','thread_entries','succeeded'),(2,'one','thread_entries','succeeded'),(3,'one','sql_query','succeeded'),(4,'two','sql_query','succeeded'),(5,'two','sql_query','failed'),(6,'two','sql_query','failed')) c(n,session,tool,state) ORDER BY n`, project, testOwnerEmail)
			for _, c := range []struct {
				fold, calls bool
				want        []int64
			}{{false, false, []int64{1, 1, 1, 1, 1, 1}}, {true, false, []int64{1, 1, 1, 1, 1, 1}}, {true, true, []int64{1, 1, 1, 1, 2}}} {
				var calls contract.HistoryViewReply
				_, alike := e.callJSON(t, "POST", "/api/ops/history_view", doc{"kinds": []string{"call"}, "projectIds": []string{project}, "fold": c.fold, "foldCalls": c.calls, "limit": len(c.want), "inspect": true}, e.ownerHeaders())
				if err := json.Unmarshal(jsonBytes(alike), &calls); err != nil || !slices.EqualFunc(calls.Entries, c.want, func(x contract.HistoryEntry, n int64) bool { return x.N == n }) {
					t.Errorf("equal calls with fold %v and foldCalls %v: %v %s", c.fold, c.calls, err, jsonBytes(alike))
					continue
				}
				for _, entry := range calls.Entries[:2] {
					if string(entry.Detail["ms"]) != "0" ||
						(entry.Subject == "execution:alike-5") != slices.ContainsFunc(entry.Filters, func(v contract.HistoryEventFilter) bool {
							return v.Field == contract.HistoryFieldSqlState && v.Value == "42703"
						}) || (entry.Subject == "execution:alike-5") != (string(entry.Detail["status"]) == `"400"`) {
						t.Errorf("History card call facts: %+v", entry)
					}
				}
			}
			lifecycleSQL(t, e, "DELETE FROM execution_totals WHERE execution_id LIKE 'alike-%'")
			lifecycleSQL(t, e, "DELETE FROM execution WHERE id LIKE 'alike-%'")
			lifecycleSQL(t, e, "DELETE FROM question WHERE id='long-words'")
			lifecycleSQL(t, e, "DELETE FROM person_group WHERE id='"+uuid+"'")
			lifecycleSQL(t, e, "DELETE FROM problem WHERE id='shown'")
			lifecycleSQL(t, e, "DELETE FROM execution WHERE id IN ('signed-4','signed-5')")
		}()
		// A person of two projects reads one of them at a time: no row of the other one, of their own conversation outside
		// projects or of a question to them elsewhere, and no request for a secret.
		func() {
			const reader = "two-projects@example.test"
			caller := *auth
			caller.person = &Person{Email: reader, Roles: []string{"operator"}, Grants: []personGrant{{Kind: "project", ID: project}, {Kind: "project", ID: "desiign"}}}
			lifecycleSQL(t, e, `INSERT INTO person(email,name,roles) VALUES ($1,$1,'{operator}')`, reader)
			lifecycleSQL(t, e, `INSERT INTO person_grant(email,object_kind,object_id) VALUES ($1,'project',$2),($1,'project','desiign')`, reader, project)
			people := map[string]*Person{reader: caller.person, "two-projects@namesake.test": {Email: "two-projects@namesake.test", Roles: []string{"operator"}}}
			for _, p := range e.app.peopleSnapshot().list() {
				people[p.Email] = p
			}
			e.app.publishPeople(people)
			for _, place := range []string{project, "desiign", "private"} {
				lifecycleSQL(t, e, `INSERT INTO session(id,project_id,directed_by,title) VALUES ('hubrow-'||$1,nullif($1,'private'),$2,'heliotrope '||$1)`, place, reader)
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,session_id,directed_by,data) VALUES ('hubrow-'||$1,'agent_run','succeeded',nullif($1,'private'),'hubrow-'||$1,$2,'{}')`, place, reader)
				lifecycleSQL(t, e, `INSERT INTO message(id,session_id,execution_id,project_id,text,payload) SELECT 'hubrow-'||$1||n,'hubrow-'||$1,'hubrow-'||$1,nullif($1,'private'),'heliotrope '||$1||repeat(' password=inventedvalue',(n=1)::int)||repeat('.',(n-1)*40000),'{}' FROM generate_series(1,3) n`, place)
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,execution_id,session_id,text,state,addressed_to) VALUES ('hubrow-'||$1,'agent_question',nullif($1,'private'),'hubrow-'||$1,'hubrow-'||$1,'heliotrope '||$1,'open',$2),
					('hubrow-away-'||$1,'agent_question',NULL,'hubrow-'||$1,'hubrow-'||$1,'heliotrope private','open',$2),
					('hubrow-secret-'||$1,'secret',nullif($1,'private'),'hubrow-'||$1,'hubrow-'||$1,'heliotrope secret','open',$2)`, place, reader)
				lifecycleSQL(t, e, `UPDATE question SET holds_work=false, addressed_to=$2 WHERE id='hubrow-away-'||$1`, place, reader)
				lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,state) VALUES ('hubrow-'||$1,nullif($1,'private'),'prod','h',1,'text/plain','heliotrope '||$1,'hubrow-'||$1,'stored')`, place)
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,directed_by,started_at,ended_at,data) VALUES ('hubrow-call-'||$1,'tool_run','succeeded',nullif($1,'private'),$2,now(),now(),'{"agentConnectionId":"hubrow","tool":"task_get"}')`, place, testOwnerEmail)
			}
			owner := whomOf(&Request{app: e.app}, testOwnerEmail, "")
			read := func(tool string, body doc) (string, error) {
				out, err := e.app.dispatchHubTool(e.ctx, httptest.NewRequest("POST", "/mcp", nil), &caller, tool, jsonBytes(body))
				return string(jsonBytes(out.result)), err
			}
			for own, other := range map[string]string{project: "desiign", "desiign": project} {
				key := doc{"session": "hubrow-" + own}
				for tool, c := range map[string]struct {
					body doc
					hits int
				}{
					"search":         {doc{"query": "heliotrope", "limit": 1000}, 3},
					"artifact_list":  {doc{"q": "heliotrope"}, 1},
					"thread_search":  {doc{"key": key, "q": "heliotrope"}, 4},
					"thread_entries": {doc{"key": key, "limit": 1}, 1},
					"session_get":    {doc{"sessionId": "hubrow-" + own}, 5},
					"history_view":   {doc{"verbs": []string{"wrote"}}, 6},
				} {
					c.body["projectId"] = own
					got, err := read(tool, c.body)
					if err != nil || strings.Count(got, "heliotrope "+own) < c.hits || strings.Contains(got, "heliotrope "+other) || strings.Contains(got, "heliotrope private") || strings.Contains(got, "heliotrope secret") {
						t.Errorf("%s of %s on the hub: %v, %.2000s", tool, own, err, got)
					}
					for _, foreign := range []string{other, "private"} {
						if c.body["key"] == nil {
							continue
						}
						c.body["key"] = doc{"session": "hubrow-" + foreign}
						if got, err := read(tool, c.body); err == nil {
							t.Errorf("%s of %s answers a conversation of %s: %.500s", tool, own, foreign, got)
						}
					}
				}
				if got, err := read("history_view", doc{"projectId": own, "kinds": []string{"access"}}); err != nil || strings.Contains(got, "being set up") != (own == project) || strings.Contains(got, "person-group") {
					t.Errorf("access changes of %s for a reader who is not the owner: %v %.2000s", own, err, got)
				}
				// A code of the other project is answered as one that does not exist.
				var foreign string
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT code FROM session WHERE id='hubrow-'||$1", other).Scan(&foreign); err != nil {
					t.Fatal(err)
				}
				for _, asked := range []string{foreign, "C-ZZ-1"} {
					if _, err := read("history_view", doc{"projectId": own, "sessionId": asked}); err == nil || !strings.Contains(err.Error(), "Nothing that you can read has the code "+asked+" here") {
						t.Errorf("History under %s of %s: %v", own, asked, err)
					}
				}
				// Another person's call names them as their signature does, never by their login, and the filter takes that name.
				if got, err := read("history_view", doc{"projectId": own, "kinds": []string{"call"}, "actor": owner}); err != nil || !strings.Contains(got, `"subject":"execution:hubrow-call-`+own+`"`) || !strings.Contains(got, `"actorId":"`+owner+`"`) || strings.Contains(got, testOwnerEmail) {
					t.Errorf("calls of %s in %s: %v %.2000s", owner, own, err, got)
				}
				if got, err := read("history_view", doc{"projectId": own, "kinds": []string{"call"}, "query": "external agent " + owner}); err != nil || !strings.Contains(got, `"subject":"execution:hubrow-call-`+own+`"`) || strings.Contains(got, `"subject":"execution:hubrow-call-`+other+`"`) {
					t.Errorf("search for an external signature of %s in %s: %v %.1000s", owner, own, err, got)
				}
				for _, op := range []string{"history_summary", "history_suggestions"} {
					request := doc{"projectId": own, "filter": doc{
						"projectIds": []string{other}, "sessionId": "hubrow-" + own, "query": "heliotrope", "verbs": []string{"wrote"},
					}}
					if op == "history_suggestions" {
						request["field"] = "kind"
					}
					out, err := read(op, request)
					var reply struct {
						Events      int64                        `json:"events"`
						Suggestions []contract.HistorySuggestion `json:"suggestions"`
					}
					if err != nil || json.Unmarshal([]byte(out), &reply) != nil || (op == "history_summary" && reply.Events != 3) ||
						(op == "history_suggestions" && (len(reply.Suggestions) != 1 || reply.Suggestions[0].Count != 3)) {
						t.Errorf("%s scoped to %s: %v %.1000s", op, own, err, out)
					}
				}
				// A name of two people gives the entries of both.
				lifecycleSQL(t, e, `INSERT INTO activity(kind,verb,outcome,section,subject,actor,project_id,group_key) VALUES ('settings','changed','info','system','bot:hubrow-1',$1,$2,'hubrow'),('settings','changed','info','system','bot:hubrow-2','two-projects@namesake.test',$2,'hubrow')`, reader, own)
				if got, err := read("history_view", doc{"projectId": own, "hostId": "", "kinds": []string{"settings"}, "actor": whomOf(&Request{app: e.app}, reader, "")}); err != nil || strings.Count(got, `"subject":"bot:hubrow-`) != 2 {
					t.Errorf("a name of two people: %v %.2000s", err, got)
				}
				if got, err := read("history_view", doc{"projectId": own, "sessionId": "hubrow-" + own, "verbs": []string{"wrote"}}); err != nil || !strings.Contains(got, "password=[redacted]") || strings.Contains(got, "inventedvalue") || len(got) > 10_000 {
					t.Errorf("the first lines of the messages in %s: %v %.2000s", own, err, got)
				}
				if _, err := read("thread_entries", doc{"projectId": own, "key": key}); err == nil || !strings.Contains(err.Error(), "smaller limit") {
					t.Errorf("a page over the reply cap: %v", err)
				}
			}
			// A Problem or task sought in the wrong project names its own project to a reader of both. A record that they may
			// not read is answered as one that does not exist.
			lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data) SELECT 'hubrow-'||p,'problem:invented:hubrow-'||p,'direct',nullif(p,'none'),'Invented','{}' FROM unnest(ARRAY['desiign','elsewhere','none']) p`)
			lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state) VALUES ('hubrow-desiign','desiign','Invented','in_progress')`)
			var code string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT code FROM task WHERE id='hubrow-desiign'").Scan(&code); err != nil {
				t.Fatal(err)
			}
			if res, rpcErr := e.app.agentHubToolCall(e.ctx, httptest.NewRequest("POST", "/mcp", nil), &caller, "ms_sought.signature", "task_get", jsonBytes(doc{"projectId": "desiign", "taskId": code})); rpcErr != nil || res.IsError {
				t.Errorf("a task by its code %s: %v %+v", code, rpcErr, res.Content)
			}
			sought := func(when string, wants map[string]string) {
				t.Helper()
				for asked, want := range wants {
					tool, id, _ := strings.Cut(asked, " ")
					body := doc{"projectId": project, "id": id}
					if !strings.HasPrefix(tool, "problem_") {
						body = doc{"projectId": project, "taskId": id}
					} else if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT 'P-' || seq FROM problem WHERE id=$1", id).Scan(&id); err == nil {
						body["id"] = id
					}
					res, rpcErr := e.app.agentHubToolCall(e.ctx, httptest.NewRequest("POST", "/mcp", nil), &caller, "ms_sought.signature", tool, jsonBytes(body))
					if rpcErr != nil || !res.IsError || res.Content[0].Text != want {
						t.Errorf("%s %s: %v %+v, want %q", asked, when, rpcErr, res.Content, want)
					}
				}
			}
			const elsewhere = " in this project. It belongs to project desiign: ask again with projectId desiign"
			sought("for a reader of both projects", map[string]string{
				"problem_get hubrow-desiign": "Not found" + elsewhere, "problem_history hubrow-desiign": "Not found" + elsewhere,
				"task_get hubrow-desiign": "Not found" + elsewhere, "fplan_get hubrow-desiign": "Not found" + elsewhere,
				"task_get " + code: "Not found" + elsewhere, "problem_get hubrow-elsewhere": "Not found", "problem_get hubrow-none": "Not found", "problem_get P-999999999": "Not found",
			})
			// The right to read a message is asked at each read: with a project taken from the person, or the message deleted, its
			// entries are gone from the page and from the hub.
			page := func() string {
				out, err := e.app.runOp(&Request{app: e.app, person: caller.person}, "history_view", jsonBytes(doc{"verbs": []string{"wrote"}, "limit": 200}), nil)
				if err != nil {
					t.Error(err)
				}
				return string(jsonBytes(out))
			}
			if got := page(); !strings.Contains(got, "heliotrope "+project) || !strings.Contains(got, "heliotrope desiign") || !strings.Contains(got, "heliotrope private") {
				t.Errorf("messages in History before a right is taken away: %.2000s", got)
			}
			lifecycleSQL(t, e, "DELETE FROM person_grant WHERE email=$1 AND object_id='desiign'", reader)
			if got := page(); !strings.Contains(got, "heliotrope "+project) || strings.Contains(got, "heliotrope desiign") {
				t.Errorf("messages in History without the right to a project: %.2000s", got)
			}
			const viewerEmail = "history-viewer@example.test"
			viewer := &Person{Email: viewerEmail, Roles: []string{"viewer"}}
			lifecycleSQL(t, e, "INSERT INTO person(email,name,roles) VALUES ($1,$1,'{viewer}')", viewerEmail)
			lifecycleSQL(t, e, "INSERT INTO person_grant(email,object_kind,object_id) VALUES ($1,'project',$2)", viewerEmail, project)
			now := time.Now()
			summary := func(who *Person, id string, want int64) {
				t.Helper()
				out, err := e.app.runOp(&Request{app: e.app, person: who}, "history_summary", jsonBytes(doc{"filter": doc{
					"sessionId": id, "verbs": []string{"wrote"},
					"since": now.Add(-time.Hour).UnixMilli(), "until": now.Add(time.Hour).UnixMilli(),
					"limit": 1, "fold": true,
				}}), nil)
				if err != nil {
					t.Fatal(err)
				}
				var got contract.HistorySummaryReply
				if err := json.Unmarshal(jsonBytes(out), &got); err != nil {
					t.Fatal(err)
				}
				var sum int64
				for _, interval := range got.Intervals {
					sum += interval.Events
				}
				if len(got.Intervals) != historyIntervals || sum != want || got.Events != want || got.Errors != 0 {
					t.Errorf("History summary of %s for %s: buckets %d, sum %d, events %d, errors %d, want %d events", id, who.Email, len(got.Intervals), sum, got.Events, got.Errors, want)
				}
			}
			for _, who := range []*Person{caller.person, viewer} {
				summary(who, "hubrow-"+project, 3)
				summary(who, "hubrow-desiign", 0)
			}
			// Move a trigger-written event to 1 microsecond past the fractional bucket edge.
			since := now.Add(-30 * time.Minute).UnixMilli()
			lifecycleSQL(t, e, `UPDATE activity SET at=$2 WHERE seq=(SELECT min(seq) FROM activity WHERE session_id=$1 AND verb='wrote')`,
				"hubrow-"+project, time.UnixMilli(since+17000).Add(501*time.Microsecond))
			filter := doc{"sessionId": "hubrow-" + project, "verbs": []string{"wrote"}, "since": since, "until": since + 1020030}
			r := &Request{app: e.app, person: viewer}
			out, err := e.app.runOp(r, "history_summary", jsonBytes(doc{"filter": filter}), nil)
			var bins contract.HistorySummaryReply
			if err != nil || json.Unmarshal(jsonBytes(out), &bins) != nil || len(bins.Intervals) != 60 || bins.Intervals[0].Events != 1 || bins.Intervals[1].Events != 0 {
				t.Fatalf("History summary at a fractional boundary: %+v, %v", bins, err)
			}
			filter["until"] = since + 17001
			out, err = e.app.runOp(&Request{app: e.app, person: viewer}, "history_view", jsonBytes(filter), nil)
			var selection contract.HistoryViewReply
			if err != nil || json.Unmarshal(jsonBytes(out), &selection) != nil || len(selection.Entries) != int(bins.Intervals[0].Events) {
				t.Fatalf("History selection at the ceiled boundary: %d rows, %v", len(selection.Entries), err)
			}
			sought("without the right to its project", map[string]string{"problem_get hubrow-desiign": "Not found", "fplan_get hubrow-desiign": "Not found"})
			if got, err := read("history_view", doc{"projectId": "desiign", "verbs": []string{"wrote"}}); err == nil {
				t.Errorf("messages on the hub without the right to the project: %.2000s", got)
			}
			if err := pgx.BeginFunc(e.ctx, e.ownerStore.pool, func(tx pgx.Tx) error {
				_, set := tx.Exec(e.ctx, "SELECT set_config('fleet.deleted','on',true)")
				_, err := tx.Exec(e.ctx, "UPDATE message SET tombstoned_at=now() WHERE id LIKE 'hubrow-%'")
				return errors.Join(set, err)
			}); err != nil {
				t.Fatal(err)
			}
			if got, err := read("history_view", doc{"projectId": project, "verbs": []string{"wrote"}}); err != nil || strings.Contains(got+page(), "heliotrope") {
				t.Errorf("deleted messages in History: %v %.2000s", err, got)
			}
			for _, who := range []*Person{caller.person, viewer} {
				summary(who, "hubrow-"+project, 0)
			}
			lifecycleSQL(t, e, "DELETE FROM person_grant WHERE email=$1", viewerEmail)
			lifecycleSQL(t, e, "DELETE FROM person WHERE email=$1", viewerEmail)
			delete(people, reader) // later cases count people, runs and results
			delete(people, "two-projects@namesake.test")
			e.app.publishPeople(people)
			lifecycleSQL(t, e, "DELETE FROM execution_totals WHERE execution_id IN (SELECT id FROM execution WHERE data->>'mcpSessionId'='ms_sought.signature')")
			lifecycleSQL(t, e, "DELETE FROM execution WHERE data->>'mcpSessionId'='ms_sought.signature'")
			for _, table := range []string{"question", "artifact", "problem", "task"} { // the messages go with their conversations
				lifecycleSQL(t, e, "DELETE FROM "+table+" WHERE id LIKE 'hubrow-%'")
			}
			lifecycleSQL(t, e, "DELETE FROM execution_totals WHERE execution_id LIKE 'hubrow-%'")
			lifecycleSQL(t, e, "DELETE FROM execution WHERE id LIKE 'hubrow-%'")
			lifecycleSQL(t, e, "DELETE FROM session WHERE id LIKE 'hubrow-%'")
			lifecycleSQL(t, e, "DELETE FROM person_grant WHERE email=$1", reader)
			lifecycleSQL(t, e, "DELETE FROM person WHERE email=$1", reader)
		}()
		// A free call costs nothing, a refused one neither; a billed call without an amount is a gap, never zero. Amounts may be
		// fractions. The daily check names the gap once per service and closes its Problem when the gap is gone.
		record := func(token, tool string, outcome contract.CallOutcome, usage *contract.CallUsage) string {
			id := newID()
			write(func(q *Request) error {
				_, err := connRecord(q, contract.CallLine{CallId: id, TokenSha256: &token, ExecutionId: ptr(""), Connection: "paid", Tool: tool,
					Status: 200, Outcome: outcome, StartedAt: nowMs(), Ms: 5, Usage: usage})
				return err
			})
			return "call:" + id
		}
		write(func(q *Request) error {
			return runTokenPut(q, runToken{ID: "run-token:own-spend", Sha256: "own-spend", SystemActor: ptr("coordinator"), CreatedAt: jsonBytes(nowMs())})
		})
		// Fleet's own read, under the token it really mints (a step token), is written once; a job's key keeps the full record.
		var system string
		write(func(q *Request) error {
			m, err := mintGrantFor(q, mintRun{ExecutionID: ptr("paid-read:one"), ProjectID: ptr(project), Step: true, SystemActor: ptr("coordinator")}, []string{"paid"})
			system = sha256hex([]byte(deref(m.Token)))
			return err
		})
		for key, want := range map[*string]int{nil: 0, ptr("paid:job"): 1} {
			id := newID()
			write(func(q *Request) error {
				_, err := connRecord(q, contract.CallLine{CallId: id, TokenSha256: &system, ExecutionId: ptr("paid-read:one"), Connection: "paid", Tool: "usage",
					Status: 200, Outcome: contract.CallOutcomeOk, StartedAt: nowMs(), Ms: 5, UsageKey: key})
				return err
			})
			var full int
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM execution WHERE id='call:'||$1", id).Scan(&full); err != nil || full != want {
				t.Errorf("a system read with usage key %v: %d full records (%v), want %d", deref(key), full, err, want)
			}
		}
		gap := record("own-spend", "web_extract", contract.CallOutcomeOk, nil)
		lost, free := record("own-spend", "web_extract", contract.CallOutcomeUnknown, nil), record("agent-spend", "usage", contract.CallOutcomeOk, nil)
		for id, want := range map[string]int64{gap: 1, record("own-spend", "web_extract", contract.CallOutcomeError, nil): 0, lost: 1, free: 0,
			record("agent-spend", "web_search", contract.CallOutcomeOk, &contract.CallUsage{Unit: "credits", Amount: 0.5}): 0} {
			var unpriced int64
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT cost_unpriced FROM execution_spend WHERE execution_id=$1", id).Scan(&unpriced); err != nil || unpriced != want {
				t.Errorf("%s: %d unpriced (%v), want %d", id, unpriced, err, want)
			}
			sums, err := func() (out map[string]contract.ResourceSummary, err error) {
				err = e.app.store.Read(e.ctx, nil, func(q *Request) error {
					out, err = summarizeResourceQuery(q, []string{"x"}, []string{"x"}, []string{id})
					return err
				})
				return out, err
			}()
			if cost := sums["x\x00x"].Cost; err != nil || want == 1 && (len(cost) != 1 || deref(cost[0].Reason) != unreportedCostReason || cost[0].Value != nil) || want == 0 && len(cost) == 1 && cost[0].Value == nil {
				t.Errorf("%s: cost %s (%v)", id, jsonBytes(cost), err)
			}
		}
		// A call takes the mark its connection had and keeps it. Risk: a changed mark turns past paid calls into subscription use.
		early := record("agent-spend", "usage", contract.CallOutcomeOk, nil)
		for _, mark := range []contract.Billing{contract.BillingSubscription, contract.BillingUnknown, contract.BillingPerUse} {
			var view contract.ConnectionView
			e.opInto(t, "connections_set_intake", doc{"connection": "paid", "intake": "all", "billing": mark}, e.ownerHeaders(), &view)
			late, got := record("agent-spend", "usage", contract.CallOutcomeOk, nil), ""
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT string_agg(fleet_billing_basis(NULL,'paid')||' '||coalesce(billing_basis,'none'),', ' ORDER BY execution_id=$2)
				FROM execution_totals WHERE execution_id IN ($1,$2)`, early, late).Scan(&got); err != nil {
				t.Fatal(err)
			}
			now := map[contract.Billing]string{contract.BillingSubscription: "subscription", contract.BillingUnknown: "unavailable", contract.BillingPerUse: "metered"}[mark]
			if want := now + " metered, " + now + " " + now; got != want || valueOr(view.Billing) != mark || view.BillingSince == nil {
				t.Errorf("marked %s: %q, want %q; the view says %s", mark, got, want, jsonBytes(view))
			}
		}
		check := func(when, want string, days int) {
			t.Helper()
			var got string
			if err := paidPass(e.ctx, e.app, time.Now().AddDate(0, 0, days)); err != nil {
				t.Fatal(err)
			}
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(string_agg(text,'; '),'') FROM problem WHERE cause='problem:cost:tavily' AND closed_at IS NULL").Scan(&got); err != nil {
				t.Fatal(err)
			}
			if want == "" && got != "" || !strings.Contains(got, want) {
				t.Errorf("%s: the Problem says %q, want %q", when, got, want)
			}
		}
		lifecycleSQL(t, e, `INSERT INTO api_connection(id,name,provider,payload) VALUES ('connection:jobs','jobs','meshy',jsonb_build_object('intake','all','tools',jsonb_build_array('image_to_3d','job_status'),'access',jsonb_build_object('people',jsonb_build_array($1::text),'projects',jsonb_build_array('specq'))))`, testOwnerEmail)
		// A job is charged once, on the call that started it, whoever read its end; a job Fleet did not start on its first read.
		jobLine := func(token, tool, job string, amount *float64) string {
			id, key := newID(), "jobs:"+job
			l := contract.CallLine{CallId: id, TokenSha256: &token, ExecutionId: ptr(""), Connection: "jobs", Tool: tool, Status: 200, Outcome: contract.CallOutcomeOk,
				StartedAt: nowMs() - 2*3600_000, Ms: 5, UsageKey: &key}
			if amount != nil {
				l.Usage = &contract.CallUsage{Unit: "credits", Amount: *amount}
			}
			if err := e.app.store.Write(e.ctx, nil, []string{"usageKey:" + key}, func(q *Request) error { _, err := connRecord(q, l); return err }); err != nil {
				t.Fatal(err)
			}
			return "call:" + id
		}
		submit := jobLine("agent-spend", "image_to_3d", "started", nil)
		read := ""
		gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			read += r.URL.Path + string(body)
			w.Header().Set("X-Fleet-Outcome", "ok")
			io.WriteString(w, "{}")
		}))
		defer gateway.Close()
		t.Setenv("FLEET_GATEWAY_URL", gateway.URL)
		if err := jobsRead(e.ctx, e.app, time.Now()); err != nil || read != `/v1/call/jobs/job_status{"jobId":"started"}` {
			t.Errorf("a job nobody read: %q (%v)", read, err)
		}
		read = ""
		lifecycleSQL(t, e, "UPDATE execution SET directed_by='left@trial.test', project_id=$2 WHERE id=$1", submit, project)
		if err := jobsRead(e.ctx, e.app, time.Now()); err != nil || read != `/v1/call/jobs/job_status{"jobId":"started"}` {
			t.Errorf("a job of a person who left: %q (%v)", read, err)
		}
		reads := []string{jobLine("own-spend", "job_status", "started", ptr(7.5)), jobLine("agent-spend", "job_status", "started", ptr(7.5))}
		reply := jobLine("own-spend", "image_to_3d", "at once", ptr(3.0))
		reads = append(reads, jobLine("own-spend", "job_status", "at once", ptr(3.0)))
		foreign := jobLine("own-spend", "job_status", "foreign", ptr(2.0))
		reads = append(reads, jobLine("agent-spend", "job_status", "foreign", ptr(2.0)))
		// The release before kept a pipeline's job on a row of its own: the migration keys it, so a later read adds nothing.
		const old = "spend-step:job:0"
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,started_at,data) VALUES ($1,'tool_run','succeeded',now(),'{"tool":"image_to_3d","connection":"jobs","requestId":"old"}')`, old)
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			return writeConnectionCost(q, old, map[string]any{"unit": "credits", "credits": 20, "amount": 20, "connection": "jobs"})
		}); err != nil {
			t.Fatal(err)
		}
		keyed, err := os.ReadFile("migrations/20261224T1900Z_job_usage_key.sql")
		if err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, string(keyed)[strings.Index(string(keyed), "UPDATE execution"):])
		reads = append(reads, jobLine("own-spend", "job_status", "old", ptr(20.0)))
		charges := map[string]float64{submit: 7.5, reply: 3, foreign: 2, old: 20}
		for _, id := range reads {
			charges[id] = 0
		}
		for id, want := range charges {
			var got float64
			var gaps int64
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(conn_amount,0)::float8, cost_unpriced FROM execution_spend WHERE execution_id=$1", id).Scan(&got, &gaps); err != nil || got != want || want == 0 && gaps != 0 {
				t.Errorf("job call %s: %v charged, %d gaps (%v), want %v", id, got, gaps, err, want)
			}
		}
		// The model and the tokens of a job stand with its amount on the call that started it, each kind at its own rate, and are
		// not counted again on a read. An agent's name has no price.
		lifecycleSQL(t, e, `INSERT INTO price_entry(id,subject,unit,price,currency,source,observed_at,effective_from) SELECT 'job-'||u,'invented-video',u,p,'USD','owner','2026-01-01','2026-01-01'
			FROM (VALUES ('input_tokens',0.001),('output_tokens',0.01),('video_output_tokens',0.1)) v(u,p)`)
		modelJob := func(job, model string, kinds map[string]int64) []string {
			ids := []string{newID(), newID(), newID()}
			for i, id := range ids {
				l := contract.CallLine{CallId: id, TokenSha256: ptr("own-spend"), ExecutionId: ptr(""), Connection: "jobs", Tool: "job_status", Status: 200, Outcome: contract.CallOutcomeOk, StartedAt: nowMs(), Ms: 5, UsageKey: ptr("jobs:" + job)}
				if i == 0 {
					l.Tool = "image_to_3d"
				} else {
					l.Usage, l.Model = &contract.CallUsage{Unit: "tokens", Amount: 30}, &model
					l.Tokens = &contract.CallTokens{Input: 10, Output: 20, Kinds: kinds}
				}
				if err := e.app.store.Write(e.ctx, nil, []string{"usageKey:jobs:" + job}, func(q *Request) error { _, err := connRecord(q, l); return err }); err != nil {
					t.Fatal(err)
				}
			}
			return ids
		}
		for _, c := range []struct {
			job, model string
			kinds      map[string]int64
			want       string
		}{
			{"video", "invented-video", map[string]int64{"video_output_tokens": 15, "text_output_tokens": 5}, "1.56 0"}, // 10*0.001 + 15*0.1 + 5*0.01
			{"no kinds", "invented-video", nil, "0.21 1"},
			{"research", "invented-agent", nil, "0 2"},
		} {
			for i, id := range modelJob(c.job, c.model, c.kinds) {
				want := c.want + " " + c.model
				if i > 0 {
					want = "0 0 "
				}
				var got string
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(cost_value,0)::float8 || ' ' || cost_unpriced || ' ' || coalesce(model,'') FROM execution_spend WHERE execution_id='call:'||$1", id).Scan(&got); err != nil || got != want {
					t.Errorf("job %s, call %d: %q (%v), want %q", c.job, i, got, err, want)
				}
			}
		}
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			gaps, err := q.db().PaidGaps(q.ctx(), time.Now().AddDate(0, 0, -1))
			if err == nil && !slices.ContainsFunc(gaps, func(g db.PaidGapsRow) bool { return g.Subject == "invented-agent in input_tokens, output_tokens" }) {
				t.Errorf("the daily check does not name the agent: %+v", gaps)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		read = ""
		if err := jobsRead(e.ctx, e.app, time.Now()); err != nil || read != "" {
			t.Errorf("a charged job was read again: %q (%v)", read, err)
		}
		for _, tool := range []string{"interaction_create", "interaction_get"} { // a function call ends an interaction: the work goes on under a new id
			if when := gatewayProviders["google-ai"].Tools[tool].UsageWhen; !slices.Contains(when.Or, "requires_action") || slices.Contains(when.Or, "in_progress") {
				t.Errorf("%s counts its usage at %v", tool, when.Or)
			}
		}
		for name, p := range gatewayProviders {
			for tool, def := range p.Tools {
				if def.Job == nil {
					continue
				}
				if read := p.Tools[def.Job.Read]; charge(def) != contract.GatewayChargeReported || read.UsageOnce == nil || read.UsageField == nil || read.UsageWhen == nil || def.UsageField != nil && def.UsageWhen == nil || !read.Idempotent || def.Job.KeepHours == 0 {
					t.Errorf("%s %s starts a job whose read %q cannot charge it", name, tool, def.Job.Read)
				}
			}
		}
		// The provider's own figure against Fleet's sum, per closed day: a key of Tavily (usage) and one of Meshy (balance).
		lifecycleSQL(t, e, `INSERT INTO api_connection(id,name,provider,payload) VALUES ('connection:used','used','tavily','{}'),('connection:left','left','meshy','{}')`)
		lifecycleSQL(t, e, `INSERT INTO connection_key(id,connection_id,fingerprint,state) VALUES ('key:usedkey','used','usedkey','active'),('key:leftkey','left','leftkey','active')`)
		day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -4)
		usage := ""
		report := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, usage) }))
		defer report.Close()
		t.Setenv("FLEET_GATEWAY_URL", report.URL)
		spendAt := func(hour int, connection, tool, job string, amount float64) string {
			id, key := newID(), connection+"key"
			l := contract.CallLine{CallId: id, TokenSha256: ptr("own-spend"), ExecutionId: ptr(""), Connection: connection, Tool: tool, Status: 200, Outcome: contract.CallOutcomeOk,
				StartedAt: day.Add(time.Duration(hour) * time.Hour).UnixMilli(), Ms: 5, KeyFingerprint: &key}
			locks := []string{}
			if job != "" {
				l.UsageKey = ptr(connection + ":" + job)
				locks = append(locks, "usageKey:"+*l.UsageKey)
			} else {
				l.Usage = &contract.CallUsage{Unit: "credits", Amount: amount}
			}
			if err := e.app.store.Write(e.ctx, nil, locks, func(q *Request) error { _, err := connRecord(q, l); return err }); err != nil {
				t.Fatal(err)
			}
			return "call:" + id
		}
		readings := func(what string, used, left, cycle string, want string, hours ...int) {
			t.Helper()
			for _, h := range hours {
				usage = fmt.Sprintf(`{"at":%d,"keys":[{"key":"usedkey",%s},{"key":"leftkey",%s,"cycle":%s}]}`, day.Add(time.Duration(h)*time.Hour).UnixMilli(), used, left, cycle)
				failure := "<nil>"
				if strings.Contains(used, "HTTP 401") {
					failure = "usage unavailable: used: usage HTTP 401"
				}
				if err := connReconcile(e.ctx, e.app); fmt.Sprint(err) != failure {
					t.Fatalf("%s: %v, want %s", what, err, failure)
				}
			}
			var got string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(string_agg(text,' ' ORDER BY cause DESC),'') FROM problem WHERE cause LIKE 'problem:usage:%' AND closed_at IS NULL").Scan(&got); err != nil {
				t.Fatal(err)
			}
			for _, w := range strings.Split(want, "|") {
				if want == "" && got != "" || !strings.Contains(got, w) {
					t.Errorf("%s: the Problem says %q, want %q", what, got, w)
				}
			}
		}
		readings("the baseline", `"usage":10`, `"usage":100`, "1", "", 1, 2)
		spendAt(3, "used", "web_search", "", 5)
		spendAt(3, "left", "image_to_3d", "", 20)
		readings("a day that matches", `"usage":15`, `"usage":80`, "1", "", 4, 5, 25, 26)
		spendAt(27, "used", "web_search", "", 1)
		readings("an open day", `"usage":19`, `"usage":73`, "1", "", 28, 29)
		const outside = "3 credits used outside Fleet or not counted (provider 4, Fleet 1,|7 credits used outside Fleet, expired or not counted (provider 7, Fleet 0,"
		readings("use outside Fleet", `"usage":19`, `"usage":73`, "1", outside, 49, 50)
		readings("a silent provider", `"unknown":"usage HTTP 500"`, `"unknown":"usage HTTP 500"`, "null", outside, 51)
		readings("a refused key", `"unknown":"usage HTTP 401"`, `"unknown":"usage HTTP 500"`, "null", outside, 51)
		readings("a reset and added money", `"usage":2`, `"usage":180`, "1", outside, 52, 53)
		spendAt(54, "used", "web_extract", "", 1)
		spendAt(54, "left", "image_to_3d", "", 20)
		readings("the rounding of extracts", `"usage":2`, `"usage":160`, "1", "", 55, 56, 73, 74)
		spendAt(75, "used", "web_search", "", 1)
		job := spendAt(75, "left", "image_to_3d", "running", 0)
		readings("a running job", `"usage":2`, `"usage":155`, "1", "tavily and Fleet count different usage. Key usedkey of used: 1 credits recorded by Fleet and not counted by the provider", 76, 77, 97, 98)
		var to int64
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT (payload->'reconcile'->>'to')::bigint FROM connection_key WHERE id='key:leftkey'").Scan(&to); err != nil || to != day.Add(73*time.Hour).UnixMilli() {
			t.Errorf("a day with a running job was compared: %d (%v)", to, err)
		}
		lifecycleSQL(t, e, `UPDATE execution_totals SET connection_cost='{"unit":"credits","amount":5}', connection_cost_basis='measured' WHERE execution_id=$1`, job)
		readings("the job ended, a monthly refresh took unused credits", `"usage":2`, `"usage":155`, "1", "", 99, 121, 122)
		readings("the job ended, a monthly refresh took unused credits", `"usage":2`, `"usage":50`, "2", "", 123, 145, 146)
		// A key that is used in every interval has no settled reading: it is compared once a whole day passed without one.
		for h := 147; h <= 193; h++ {
			want := ""
			if h >= 192 {
				want = "credits used outside Fleet or not counted (provider 235, Fleet 0,|up to 5 of it may belong|credits used outside Fleet, expired or not counted (provider 220, Fleet 0,"
			}
			readings("a stranger all day", fmt.Sprintf(`"usage":%d`, 2+5*(h-145)), fmt.Sprintf(`"usage":%d`, 1000-5*(h-145)), "2", want, h)
		}
		for h := 194; h <= 265; h++ { // Fleet uses the key every hour; 200 foreign credits come on the second day
			spendAt(h, "used", "web_search", "", 1)
			used, want := 242+h-193, ""
			if h >= 230 {
				used += 200
			}
			switch {
			case h < 240: // the day before ended with the stranger's last credits
				want = "credits used outside"
			case h >= 240 && h < 264:
				want = "200 credits used outside Fleet or not counted (provider 224, Fleet 24,"
			}
			readings("a busy key", fmt.Sprintf(`"usage":%d`, used), `"usage":760`, "2", want, h)
		}
		readings("a quiet day", `"usage":514`, `"usage":760`, "2", "", 266, 267, 289, 290)
		spendAt(291, "used", "web_extract", "", 1)
		readings("a second lost credit", `"usage":514`, `"usage":760`, "2", "2 credits recorded by Fleet and not counted by the provider (provider 0, Fleet 1,|1 of it from the days before", 292, 293, 313, 314)
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error { // least_used: the provider's period, or the recorded sum behind a balance
			snap, err := connSnapshot(q)
			if err != nil {
				return err
			}
			used, left := snap.Connections["used"].Keys[0].Usage, snap.Connections["left"].Keys[0].Usage
			if valueOr(used) != 514 || valueOr(left) != 45 {
				t.Errorf("the gateway ranks keys by %d and %d, want 514 and 45", valueOr(used), valueOr(left))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// Fleet takes 20 in every interval of four hours; a stranger takes 60 on three days, 50 on three days and 100 once.
		stranger, shown := map[int]int{15: 60, 16: 60, 17: 60, 19: 50, 20: 50, 21: 50, 23: 100}, map[int]string{
			13: "2 credits recorded by Fleet", 14: "2 credits recorded by Fleet", // the window of the lost credit is still the last one
			16: "Key usedkey of used: 60 credits used outside Fleet or not counted (provider 180, Fleet 120,|; up to 40 of it may belong to the hours before or after).",
			17: "Key usedkey of used: 60 credits used outside Fleet or not counted (provider 180, Fleet 120,|; up to 60 of it may belong to the hours before or after).",
			18: "Key usedkey of used: 60 credits used outside Fleet or not counted (provider 180, Fleet 120,|; up to 60 of it may belong to the hours before or after).",
			21: "Key usedkey of used: 100 credits used outside Fleet or not counted (provider 170, Fleet 120,|; up to 80 of it may belong to the hours before or after; 50 of it from the days before).",
			22: "Key usedkey of used: 50 credits used outside Fleet or not counted (provider 170, Fleet 120,|; up to 50 of it may belong to the hours before or after).",
			24: "Key usedkey of used: 100 credits used outside Fleet or not counted (provider 220, Fleet 120,|; up to 80 of it may belong to the hours before or after).",
		}
		for h, used := 316, 514; h < 26*24; h += 4 {
			spendAt(h-1, "used", "web_search", "", 20)
			if used += 20; h%24 == 12 {
				used += stranger[h/24]
			}
			readings("a stranger at a busy key", fmt.Sprintf(`"usage":%d`, used), `"usage":760`, "2", shown[h/24], h)
		}
		// The end day of a key: one Problem from 30 days before it, until the key is out of use.
		lifecycleSQL(t, e, `UPDATE api_connection SET payload='{"access":{"projects":["invented-one","invented-two"]}}' WHERE id='connection:used'`)
		numbers := strings.TrimSuffix(usage, "}")
		inDays := func(n int) string { return time.Now().UTC().AddDate(0, 0, n).Format(time.DateOnly) }
		for _, c := range []struct{ what, end, state, failure, saved, problem string }{
			{"a refused first read", `"unknown":"usage HTTP 403"`, "active", "usage unavailable: used: usage HTTP 403", "", ""},
			{"a far end", `"expiresAt":"` + inDays(60) + `"`, "active", "<nil>", inDays(60), ""},
			{"a near end", `"expiresAt":"` + inDays(20) + `"`, "active", "<nil>", inDays(20), "used ends on " + inDays(20) + ", the day that tavily names. Projects that lose the connection then: invented-one, invented-two. The owner renews it"},
			{"a silent provider", `"unknown":"usage HTTP 503"`, "active", "<nil>", inDays(20), "used ends on " + inDays(20)},
			{"a refused read", `"unknown":"usage HTTP 403"`, "active", "usage unavailable: used: usage HTTP 403", inDays(20), "used ends on " + inDays(20)},
			{"a key out of use", `"expiresAt":"` + inDays(20) + `"`, "draining", "<nil>", inDays(20), ""},
			{"a key without an end", `"usage":null`, "active", "<nil>", "never", ""},
		} {
			lifecycleSQL(t, e, "UPDATE connection_key SET state=$1 WHERE id='key:usedkey'", c.state)
			usage = numbers + `,"ends":[{"connection":"used","key":"usedkey",` + c.end + `}]}`
			if err := connReconcile(e.ctx, e.app); fmt.Sprint(err) != c.failure {
				t.Errorf("%s: %v, want %s", c.what, err, c.failure)
			}
			var saved, problem string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(payload->>'expiresAt',''), (SELECT coalesce(string_agg(text,' '),'') FROM problem WHERE cause LIKE 'problem:connection:%:key-end:%' AND closed_at IS NULL)
				FROM connection_key WHERE id='key:usedkey'`).Scan(&saved, &problem); err != nil || saved != c.saved || !strings.Contains(problem, c.problem) || c.problem == "" && problem != "" {
				t.Errorf("%s: saved %q, Problem %q (%v)", c.what, saved, problem, err)
			}
		}
		// The end of a Cloudflare token: Fleet extends those of its own store, once, and warns of every other one.
		account, private := strings.Repeat("a", 32), t.TempDir()
		browser := filepath.Join(private, "project-browser")
		if err := errors.Join(os.Mkdir(browser, 0o700), os.WriteFile(filepath.Join(private, "api"), []byte("invented-api-key"), 0o600),
			os.WriteFile(filepath.Join(browser, "site-agents.json"), []byte(`{"clientId":"invented-own","clientSecret":"invented-secret"}`), 0o600)); err != nil {
			t.Fatal(err)
		}
		ends, refused, verify, calls := map[string]int{}, "", "", []string{}
		cloudflare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path, isToken := strings.CutPrefix(r.URL.Path, "/accounts/"+account+"/access/service_tokens")
			token := func(name string) string {
				return fmt.Sprintf(`{"id":%q,"name":%q,"client_id":"invented-%s","duration":"8760h","expires_at":%q}`, name, name, name, time.Now().AddDate(0, 0, ends[name]).UTC().Format(time.RFC3339))
			}
			name, isRefresh := strings.CutSuffix(strings.TrimPrefix(path, "/"), "/refresh")
			result := ""
			switch {
			case !isToken && r.URL.Path != "/user/tokens/verify", isRefresh && refused == name:
				w.WriteHeader(403)
			case !isToken:
				result = `{"status":"active"` + verify + `}`
			case isRefresh && r.Method == "POST":
				calls, ends[name] = append(calls, name), 365
				result = token(name)
			default:
				all := []string{}
				for name := range ends {
					all = append(all, token(name))
				}
				result = "[" + strings.Join(all, ",") + "]"
			}
			fmt.Fprintf(w, `{"success":%t,"result":%s}`, result != "", firstString(result, "null"))
		}))
		defer cloudflare.Close()
		before := os.Getenv("FLEET_SECRET_DIR")
		for name, value := range map[string]string{"FLEET_SECRET_DIR": private, "FLEET_CLOUDFLARE_API_BASE": cloudflare.URL,
			"FLEET_CLOUDFLARE_ACCESS_ACCOUNT_ID": account, "FLEET_CLOUDFLARE_ACCESS_API_TOKEN_FILE": filepath.Join(private, "api")} {
			t.Setenv(name, value)
		}
		for _, c := range []struct {
			what            string
			ends            map[string]int
			refused, verify string
			extended        string
			problems        []string
		}{
			{"far ends", map[string]int{"own": 60, "other": 60, "past": -60}, "", "", "[]", nil},
			{"near ends", map[string]int{"own": 20, fleetMachinesToken: 20, "other": 20, "fleet-machine-invented": 20}, "", "", "[fleet-machines own]", []string{"token other ends on " + inDays(20) + ". Fleet has not extended it",
				"token fleet-machine-invented ends on " + inDays(20) + ". It belongs to a machine grant"}},
			{"a refusal and an ended token", map[string]int{"own": 20, fleetMachinesToken: -1}, "own", `,"expires_on":"` + inDays(20) + `T00:00:00Z"`, "[]",
				[]string{"Fleet uses it and could not extend it: Cloudflare refused service token refresh", "token fleet-machines ends on " + inDays(-1), "own Cloudflare API token ends on " + inDays(20)}},
			{"all renewed", map[string]int{"own": 365}, "", `,"expires_on":"` + inDays(90) + `T00:00:00Z"`, "[]", nil},
		} {
			ends, refused, verify, calls = c.ends, c.refused, c.verify, []string{}
			for range 2 { // the second pass finds the new end and extends nothing again
				if err := cloudflareTokenEnds(e.ctx, e.app); err != nil {
					t.Errorf("%s: %v", c.what, err)
				}
			}
			slices.Sort(calls)
			var found string
			var open int
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*), coalesce(string_agg(text,' '),'') FROM problem WHERE cause LIKE 'problem:cloudflare-token-end:%' AND closed_at IS NULL").Scan(&open, &found); err != nil ||
				open != len(c.problems) || fmt.Sprint(calls) != c.extended || slices.ContainsFunc(c.problems, func(want string) bool { return !strings.Contains(found, want) }) {
				t.Errorf("%s: extended %v, %d Problems %q (%v)", c.what, calls, open, found, err)
			}
		}
		t.Setenv("FLEET_CLOUDFLARE_ACCESS_ACCOUNT_ID", "")
		t.Setenv("FLEET_CLOUDFLARE_ACCESS_API_TOKEN_FILE", "")
		t.Setenv("FLEET_SECRET_DIR", before)
		lifecycleSQL(t, e, "WITH x AS (DELETE FROM execution_totals t USING execution e WHERE e.id=t.execution_id AND e.data->>'connection' IN ('used','left')) SELECT 1")
		lifecycleSQL(t, e, "DELETE FROM execution WHERE data->>'connection' IN ('used','left')")
		lifecycleSQL(t, e, "DELETE FROM api_connection WHERE id IN ('connection:used','connection:left')")
		lifecycleSQL(t, e, "DELETE FROM api_connection WHERE id='connection:jobs'")
		lifecycleSQL(t, e, "WITH x AS (DELETE FROM execution_totals t USING execution e WHERE e.id=t.execution_id AND e.data ? 'usageKey') SELECT 1")
		lifecycleSQL(t, e, "DELETE FROM execution WHERE data ? 'usageKey'")
		// A call that failed or was lost opens no Problem, neither does a provider that never says the amount, nor a free call that
		// an earlier release counted as a gap.
		lifecycleSQL(t, e, `INSERT INTO api_connection(id,name,provider,payload) VALUES ('connection:silent','silent','huggingface','{"intake":"all","tools":["inference"]}')`)
		silent := newID()
		write(func(q *Request) error {
			_, err := connRecord(q, contract.CallLine{CallId: silent, TokenSha256: ptr("own-spend"), ExecutionId: ptr(""), Connection: "silent", Tool: "inference", Status: 200, Outcome: contract.CallOutcomeOk, StartedAt: nowMs(), Ms: 5})
			return err
		})
		lifecycleSQL(t, e, "UPDATE execution SET data=data-'billed' WHERE id=$1", gap)
		lifecycleSQL(t, e, "UPDATE execution_spend SET cost_unpriced=1 WHERE execution_id IN ($1,$2)", free, gap)
		check("no amount", "Amount not reported by the provider, 1 times: paid/web_extract (1)", 0)
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			spend, err := connectionsSpend(q)
			if err != nil {
				return err
			}
			if s := string(jsonBytes(spend("paid"))); !strings.Contains(s, `300.5`) || !strings.Contains(s, unreportedCostReason) {
				t.Errorf("the connection's spend: %s", s)
			}
			if s := string(jsonBytes(spend("silent"))); !strings.Contains(s, unreportedCostReason) {
				t.Errorf("the spend of a provider that never says the amount: %s", s)
			}
			for _, p := range []string{"huggingface", "tavily"} {
				problem, err := q.db().ProblemOpenGet(q.ctx(), paidCause+p)
				if open := err == nil; open != (p == "tavily") {
					t.Errorf("%s: open problem %v (%v)", p, problem.Text, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, `UPDATE execution_totals SET connection_cost='{"unit":"credits","amount":2}', connection_cost_basis='measured' WHERE execution_id=$1`, gap)
		check("an amount without a price", "No price, 3 times: invented-model in input_tokens, output_tokens (2), paid/web_extract in credits (1)", 0)
		lifecycleSQL(t, e, `INSERT INTO price_entry(id,subject,unit,price,currency,source,observed_at,effective_from) VALUES ('paid-extract','paid/web_extract','credits',0.01,'USD','owner','2026-01-01','2026-01-01')`)
		check("a price for one", "No price, 2 times: invented-model in input_tokens, output_tokens (2)", 0)
		check("no gap", "", 15)
		var unpriced int64
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT cost_unpriced FROM execution_spend WHERE execution_id=$1", free).Scan(&unpriced); err != nil || unpriced != 0 {
			t.Errorf("a free call keeps %d gaps after the daily check (%v)", unpriced, err)
		}
		if chargeStated(contract.GatewayTool{}) == nil {
			t.Error("a catalogue tool may keep silent about its charge")
		}
		if b := budgetView(db.Budget{Scope: "connection", Unit: "credits", Action: "stop"}); b.Action != "warn" {
			t.Errorf("a stored budget of credits shows %q", b.Action)
		}
		lifecycleSQL(t, e, "WITH x AS (DELETE FROM execution_totals WHERE execution_id='call:'||$1) SELECT 1", silent)
		lifecycleSQL(t, e, "DELETE FROM execution WHERE id='call:'||$1", silent)
		lifecycleSQL(t, e, "DELETE FROM api_connection WHERE id='connection:silent'")
		for _, c := range []struct{ scope, id, unit, action, refused string }{
			{"connection", "paid", "credits", "warn", ""},
			{"connection", "paid", "calls", "stop", ""},
			{"project", project, "wall_ms", "stop", ""},
			{"connection", "paid", "credits", "stop", "only warns"},
			{"connection", "paid", "tokens", "warn", "It measures calls, credits"},
			{"project", project, "USD", "warn", "It measures wall_ms, tokens"},
			{"experiment", "e", "credits", "warn", "on the experiment"},
		} {
			q := &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail)}
			b, err := budgetSet(q, &contract.BudgetSetRequest{Scope: c.scope, ScopeId: c.id, Unit: c.unit, Limit: 1, Action: &c.action})
			if (err == nil) != (c.refused == "") || err != nil && !strings.Contains(err.Error(), c.refused) {
				t.Errorf("a %s budget in %s that must %s: %v", c.scope, c.unit, c.action, err)
			}
			if err == nil {
				lifecycleSQL(t, e, "DELETE FROM budget WHERE id=$1", b.Id)
			}
		}
		lifecycleSQL(t, e, "WITH x AS (DELETE FROM execution_totals t USING execution e WHERE e.id=t.execution_id AND e.data->>'connection'='paid' AND (e.data->>'tool' IN ('web_extract','usage') OR e.data->'usage'->>'amount'='0.5')) SELECT 1")
		lifecycleSQL(t, e, "DELETE FROM execution WHERE data->>'connection'='paid' AND (data->>'tool' IN ('web_extract','usage') OR data->'usage'->>'amount'='0.5')")
		// Calls of the release before kept the hub's own tool: the migration gives them the provider's, and their price.
		lifecycleSQL(t, e, `UPDATE execution SET data=data-'hubTool'||'{"tool":"connection_call"}' WHERE data->>'connection'='paid'`)
		body, err := os.ReadFile("migrations/20261224T1600Z_hub_call_provider_tool.sql")
		if err != nil {
			t.Fatal(err)
		}
		repair := string(body)[strings.Index(string(body), "UPDATE execution"):]
		for _, c := range []struct {
			when, subject, sql string
			cost               float64
		}{{"before", "paid/connection_call", "SELECT 1", 0}, {"after", "paid/web_search", repair, 1.5}} {
			lifecycleSQL(t, e, c.sql)
			var calls int
			var cost float64
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), coalesce(sum(cost_value),0)::float8 FROM execution_spend WHERE connection='paid' AND conn_subject=$1 AND NOT stale`, c.subject).Scan(&calls, &cost); err != nil {
				t.Fatal(err)
			}
			if calls != 6 || cost != c.cost {
				t.Errorf("%s the migration: %d calls as %s cost %v, want 6 at %v", c.when, calls, c.subject, cost, c.cost)
			}
		}
	})

	// A run held by a paused subscription also has a route on two hosts whose quota Fleet is reading. It raises nothing
	// while either host can still answer, whichever is listed first, and counts once both answers were read.
	t.Run("awaited quota reading", func(t *testing.T) {
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,holder,harness,payload) VALUES('probed','Probed',$1,'claude','{}')`, testOwnerEmail)
		probe := func(host string) string {
			id := newID()
			lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,account_id,host_id) VALUES($1,'host_job','preparing','probed',$2)", id, host)
			lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status,payload) VALUES($1,$2,$3,'account-inspect','pending','{"payload":{"mode":"limits"}}')`, newID(), id, host)
			return id
		}
		settle := func(id string) {
			lifecycleSQL(t, e, "UPDATE execution SET state='succeeded' WHERE id=$1", id)
			lifecycleSQL(t, e, "UPDATE command SET status='completed',updated_at=now() WHERE execution_id=$1", id)
		}
		first, second := probe("probe-a"), probe("probe-b")
		settle(first)
		since := time.Now().Add(-limitRefreshInterval())
		// alerts: the pass read the quotas after the probes in answered had settled.
		alerts := func(hosts []string, answered []string) bool {
			st := &dispatchStalls{subscriptions: map[string]subscriptionStall{}}
			if err := e.app.store.Write(e.ctx, nil, []string{DISPATCH}, func(q *Request) error {
				blocked := []*candidate{{Skipped: "paused", Cause: "subscription:paused:paused", Subscription: &candidateSubscription{ID: "paused"}}}
				k := &dispatchContext{persistedSeen: map[string]float64{}, answeredProbes: answered}
				for _, host := range hosts {
					k.persistedSeen[host] = float64(nowMs())
					blocked = append(blocked, &candidate{Host: host, Skipped: "quota unknown", limitAccount: &dispatchAccountRec{ID: "probed", Harness: ptr("claude")}, probeSince: since})
				}
				err := refreshPlacementLimits(q, blocked, k)
				st.addSubscriptions(blocked, "run", 1)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return len(st.subscriptions) == 1
		}
		settled := func() []string {
			ids, err := db.New(e.ownerStore.pool).AccountLimitProbesSettled(e.ctx, tstz(since))
			if err != nil {
				t.Fatal(err)
			}
			return ids
		}
		read := settled()
		for _, hosts := range [][]string{{"probe-a", "probe-b"}, {"probe-b", "probe-a"}} {
			if alerts(hosts, read) {
				t.Errorf("hosts %v: an alert while one host still reads the quota", hosts)
			}
		}
		settle(second)
		if alerts([]string{"probe-a", "probe-b"}, read) {
			t.Error("an alert on quotas read before the last probe finished")
		}
		if !alerts([]string{"probe-a", "probe-b"}, settled()) {
			t.Error("no alert although every answer was read")
		}
	})

	// Two readings of 29 December 2026: a usage read at 10:38:00 UTC, then a run's "allowed" without a percent at 10:40:41.
	// The Access page showed "weekly-fable 87% left".
	t.Run("reading without a percent", func(t *testing.T) {
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,holder,harness,payload) VALUES('percent','Percent',$1,'claude','{}')`, testOwnerEmail)
		reset := nowMs() + 6*24*hourMs
		for _, c := range []struct {
			name, project, limit string
			readings             []doc
		}{
			{"usage read", "", "weekly 49% left", []doc{{"pct": 51, "period": "weekly", "resetsAt": reset}, {"pct": 13, "model": "fable", "period": "weekly-fable", "resetsAt": reset}}},
			{"run", "fleet", "weekly 49% left", []doc{{"period": "weekly", "status": "allowed", "resetsAt": reset + 26}}},
			{"next window", "fleet", "weekly-fable 87% left", []doc{{"period": "weekly", "status": "allowed", "resetsAt": reset + 7*24*hourMs}}},
		} {
			id := newID()
			lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,account_id) VALUES($1,'host_job','succeeded','percent')", id)
			lifecycleSQL(t, e, `INSERT INTO event(id,delta,execution_id,project_id,event_seq,type,at,payload) VALUES($1,false,$2,nullif($3,''),1,'limit_reading',now(),$4)`,
				newID(), id, c.project, string(jsonBytes(doc{"data": doc{"readings": c.readings}})))
			var access contract.AccessStatusReply
			e.opInto(t, "access_status", doc{}, e.ownerHeaders(), &access)
			for _, it := range access.Items {
				if it.Id == "account:percent" && (it.Limit == nil || it.Limit.Text != c.limit) {
					t.Errorf("%s: Access shows %s, want %s", c.name, jsonBytes(it.Limit), c.limit)
				}
			}
			var limits contract.SubscriptionLimitsReply
			e.opInto(t, "subscription_limits", doc{}, e.ownerHeaders(), &limits)
			for _, s := range limits.Subscriptions {
				if s.Id != "percent" {
					continue
				}
				for _, p := range s.Periods {
					if want := strings.HasPrefix(c.limit, "weekly "); p.Period == "weekly" && ((p.Left != nil) != want || want && *p.Left != 49) {
						t.Errorf("%s: subscription_limits weekly %s", c.name, jsonBytes(p))
					}
				}
			}
		}
		// A record joined into this account: hidden from every list, but its runs count in the account's month. The fee is in no figure.
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,holder,harness,intake,payload,quota_account_id,tombstoned_at) VALUES('percent-old','Percent old',$1,'claude','all','{"billing":"subscription"}','percent',now())`, testOwnerEmail)
		for _, account := range []string{"percent", "percent-old"} {
			lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,account_id,started_at) VALUES($1||'-month','agent_run','succeeded',$1,now())", account)
			lifecycleSQL(t, e, "INSERT INTO execution_totals(execution_id,tokens_input,tokens_output,tokens_cache_read,billing_basis) VALUES($1||'-month',30,12,500,'subscription')", account)
			lifecycleSQL(t, e, `INSERT INTO execution_spend(execution_id,started_at,kind,state,purpose,account_id,is_sub,tokens_input,tokens_output,cost_currency,cost_basis,cost_value)
				VALUES($1||'-month',now(),'agent_run','succeeded','work',$1,true,30,12,'USD','subscription',2)
				ON CONFLICT (execution_id) DO UPDATE SET stale=false,payload=NULL,cost_unpriced=0,account_id=$1,is_sub=true,tokens_input=30,tokens_output=12,cost_currency='USD',cost_basis='subscription',cost_value=2`, account)
		}
		if code, reply := e.callJSON(t, "POST", "/api/ops/account_update", doc{"accountId": "percent", "monthlyFeeUsd": 200}, e.ownerHeaders()); code != 200 || !strings.Contains(string(jsonBytes(reply)), `"monthlyFeeUsd":200`) {
			t.Errorf("the monthly fee: %d %s", code, jsonBytes(reply))
		}
		var month contract.AccountMonthReply
		e.opInto(t, "account_month", doc{"accountId": "percent"}, e.ownerHeaders(), &month)
		if month.From = 0; month != (contract.AccountMonthReply{Runs: 2, SubscriptionUsd: 4, TokensInput: 60, TokensOutput: 24, TokensCacheRead: 1000}) {
			t.Errorf("the month of an account and its old record: %+v", month)
		}
		for _, op := range []string{"account_list", "subscription_limits", "access_status"} {
			if _, reply := e.callJSON(t, "POST", "/api/ops/"+op, doc{}, e.ownerHeaders()); strings.Contains(string(jsonBytes(reply)), "percent-old") {
				t.Errorf("%s shows a joined record as an account", op)
			}
		}
	})

	t.Run("delivery check after installed repair", func(t *testing.T) {
		// Other SQL scenarios leave pending placements that reserve memory on a newly eligible host.
		checkDeliveryRepairWake(t, openTestCoordinator(t, false))
	})

	t.Run("owner Hub service audience", func(t *testing.T) {
		checkHubServiceAudience(t, openTestCoordinator(t, false))
	})

	t.Run("pipeline request recovery", func(t *testing.T) {
		checkPipelineRequestRecovery(t, openTestCoordinator(t, false))
	})

	t.Run("pipeline video-make paid cap", func(t *testing.T) {
		checkPipelineVideoMakePaidCap(t, openTestCoordinator(t, false))
	})
}

func checkPipelineVideoMakePaidCap(t *testing.T, e *testCoordEnv) {
	t.Helper()
	const project, other = "specq", "desiign"
	files, broken := shippedDefinitions()
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return reconcileDefinitions(q, files, broken, "invented video-make paid cap fixture")
	}); err != nil {
		t.Fatal(err)
	}
	// Synthetic google-ai connection with an active invented key; no real external traffic.
	lifecycleSQL(t, e, `INSERT INTO api_connection(id,name,provider,holder,payload)
		VALUES ('connection:google-ai','google-ai','google-ai',$1,
		jsonb_build_object('intake','all','tools',jsonb_build_array('interaction_create','interaction_get'),
			'access',jsonb_build_object('people',jsonb_build_array($1::text,'agents@trial.test'),'projects',jsonb_build_array($2::text))))
		ON CONFLICT (id) DO UPDATE SET payload=excluded.payload`, testOwnerEmail, project)
	lifecycleSQL(t, e, `INSERT INTO connection_key(id,connection_id,fingerprint,state,payload)
		VALUES ('key:invented-google-ai','google-ai','invented-fp','active','{"state":"active"}')
		ON CONFLICT (id) DO NOTHING`)

	e.app.agentHubOrigin = "https://invented-cap.example.test"
	lifecycleSQL(t, e, `INSERT INTO oauth_client(client_id,client_name,redirect_uris) VALUES ('cap-client','Fixture',ARRAY['http://localhost/callback']) ON CONFLICT DO NOTHING`)
	hubCall := func(conn, email string) func(string, doc) json.RawMessage {
		token := "invented-cap-" + conn
		lifecycleSQL(t, e, `INSERT INTO agent_connection(id,person_email,label,client_id,client_claim,run_token_id) VALUES ($1,$2,'Fixture','cap-client','','') ON CONFLICT DO NOTHING`, conn, email)
		lifecycleSQL(t, e, `INSERT INTO oauth_token(id,sha256,kind,agent_connection_id,client_id,person_email,expires_at)
			VALUES ('tok:'||$1,$2,'access',$1,'cap-client',$3,now()+interval '1 hour') ON CONFLICT DO NOTHING`, conn, sha256hex([]byte(token)), email)
		var session string
		rpc := func(method string, params doc) json.RawMessage {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Mcp-Session-Id", session)
			rec := httptest.NewRecorder()
			e.app.agentHubMCPPost(rec, req)
			var reply struct {
				Result json.RawMessage
				Error  *hubRPCError
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil || reply.Error != nil || rec.Code != 200 {
				t.Fatalf("hub %s: HTTP %d: %s", method, rec.Code, rec.Body.String())
			}
			session = firstString(rec.Header().Get("Mcp-Session-Id"), session)
			return reply.Result
		}
		rpc("initialize", doc{})
		return rpc
	}
	ownerHub := hubCall("owner-cap", testOwnerEmail)
	otherHub := hubCall("other-cap", "outsider@trial.test")

	// Verify Hub tools/list advertises maxPaid on pipeline_run.
	if tools := agentView[hubToolsListResult](ownerHub("tools/list", doc{})).Tools; !slices.ContainsFunc(tools, func(tool mcpserve.Tool) bool {
		return tool.Name == "pipeline_run" && recOf(recOf(tool.InputSchema)["properties"])["maxPaid"] != nil
	}) {
		t.Fatalf("Hub tools/list did not advertise maxPaid on pipeline_run")
	}

	opAs := func(email, name string, body doc, want int) json.RawMessage {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/ops/"+name, bytes.NewReader(jsonBytes(body)))
		req.Header.Set("Authorization", "Bearer "+e.browserSecret)
		req.Header.Set("X-Fleet-Person", email)
		rec := httptest.NewRecorder()
		e.app.routes().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s as %s: HTTP %d, want %d: %s", name, email, rec.Code, want, rec.Body.String())
		}
		return rec.Body.Bytes()
	}
	countCaps := func(reqID string) int {
		var n int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM pipeline_paid_cap WHERE project_id=$1 AND request_id=$2`, project, reqID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// 1. Invalid currency / precision rejected before submission.
	for _, bad := range []doc{
		{"amount": "1.00", "currency": "usd"},
		{"amount": "1.00", "currency": "US"},
		{"amount": "-0.50", "currency": "USD"},
		{"amount": "1e2", "currency": "USD"},
		{"amount": "0.1234567", "currency": "USD"},
		{"amount": "abc", "currency": "USD"},
	} {
		opAs(testOwnerEmail, "pipeline_run", doc{"projectId": project, "requestId": "invented-bad-cap", "query": "sunset", "methodId": "video-make", "wait": false, "maxPaid": bad}, 400)
	}
	if n := countCaps("invented-bad-cap"); n != 0 {
		t.Fatalf("invalid caps created %d rows, want 0", n)
	}

	// 2. Unsupported method rejected before submission.
	opAs(testOwnerEmail, "pipeline_run", doc{"projectId": project, "requestId": "invented-unsupported", "query": "fix", "methodId": "coding-task", "wait": false, "maxPaid": doc{"amount": "1.00", "currency": "USD"}}, 400)
	if n := countCaps("invented-unsupported"); n != 0 {
		t.Fatalf("unsupported method created %d rows, want 0", n)
	}

	// 3. Missing / variable token-only pricing rejected before submission.
	lifecycleSQL(t, e, `INSERT INTO price_entry(id,subject,unit,price,currency,source,observed_at,effective_from)
		SELECT 'cap-omni-'||u,'gemini-omni-1.2-flash',u,p/1000000,'USD','vendor',now()-interval '1 hour',now()-interval '1 hour'
		FROM (VALUES ('input_tokens',1.5),('output_tokens',9),('video_output_tokens',12)) v(u,p)
		ON CONFLICT (id) DO NOTHING`)
	opAs(testOwnerEmail, "pipeline_run", doc{"projectId": project, "requestId": "invented-variable", "query": "sunset", "methodId": "video-make", "wait": false, "maxPaid": doc{"amount": "10.00", "currency": "USD"}}, 409)
	if n := countCaps("invented-variable"); n != 0 {
		t.Fatalf("variable token price created %d rows, want 0", n)
	}

	// 4. Old clients (uncapped video-make) still work without max_per_call and have nil outcome.paidCap.
	rawUncapped := opAs(testOwnerEmail, "pipeline_run", doc{"projectId": project, "requestId": "invented-uncapped", "query": "sunset", "methodId": "video-make", "wait": false}, 200)
	var uncappedReply contract.PipelineRunReply
	if err := json.Unmarshal(rawUncapped, &uncappedReply); err != nil {
		t.Fatal(err)
	}
	if uncappedReply.Outcome != nil && uncappedReply.Outcome.PaidCap != nil {
		t.Fatalf("uncapped run unexpectedly carried paidCap: %+v", uncappedReply.Outcome.PaidCap)
	}
	if n := countCaps("invented-uncapped"); n != 0 {
		t.Fatalf("uncapped run created %d cap rows, want 0", n)
	}

	// 5. Add guaranteed per-call upper bound with sub-micro rounding (0.7500001 -> conservatively rounds UP to 0.750001).
	lifecycleSQL(t, e, `INSERT INTO price_entry(id,subject,unit,price,currency,source,observed_at,effective_from)
		VALUES ('cap-vm-ceil','google-ai/interaction_create','max_per_call',0.7500001,'USD','owner',now()-interval '1 minute',now()-interval '1 minute')`)
	// 0.750000 is 1 micro below conservative ceiling 0.750001 -> refused.
	opAs(testOwnerEmail, "pipeline_run", doc{"projectId": project, "requestId": "invented-overrun", "query": "sunset", "methodId": "video-make", "wait": false, "maxPaid": doc{"amount": "0.750000", "currency": "USD"}}, 409)
	if n := countCaps("invented-overrun"); n != 0 {
		t.Fatalf("overrun created %d cap rows, want 0", n)
	}
	// Currency mismatch (EUR vs USD) -> refused.
	opAs(testOwnerEmail, "pipeline_run", doc{"projectId": project, "requestId": "invented-eur", "query": "sunset", "methodId": "video-make", "wait": false, "maxPaid": doc{"amount": "5.00", "currency": "EUR"}}, 409)

	// 6. Exact cap equality (0.750001 USD) + idempotence + changed cap 409 + concurrency (no double reservation).
	const eqReq = "invented-cap-eq"
	var wg sync.WaitGroup
	ids := make([]string, 4)
	for g := range ids {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			raw := opAs(testOwnerEmail, "pipeline_run", doc{"projectId": project, "requestId": eqReq, "query": "sunset", "methodId": "video-make", "wait": false, "maxPaid": doc{"amount": "0.750001", "currency": "USD"}}, 200)
			var rep contract.PipelineRunReply
			if err := json.Unmarshal(raw, &rep); err != nil {
				t.Errorf("concurrent decode: %v", err)
				return
			}
			ids[idx] = rep.Id
		}(g)
	}
	wg.Wait()
	eqRunID := ids[0]
	if eqRunID == "" {
		t.Fatal("empty runId on cap equality")
	}
	for i, id := range ids {
		if id != eqRunID {
			t.Fatalf("concurrent request %d returned %s, want %s", i, id, eqRunID)
		}
	}
	if n := countCaps(eqReq); n != 1 {
		t.Fatalf("concurrent cap equality created %d rows, want 1", n)
	}
	// Changed cap amount, changed currency, or removed cap -> 409 Request identity conflict.
	opAs(testOwnerEmail, "pipeline_run", doc{"projectId": project, "requestId": eqReq, "query": "sunset", "methodId": "video-make", "wait": false, "maxPaid": doc{"amount": "0.750002", "currency": "USD"}}, 409)
	opAs(testOwnerEmail, "pipeline_run", doc{"projectId": project, "requestId": eqReq, "query": "sunset", "methodId": "video-make", "wait": false, "maxPaid": doc{"amount": "0.750001", "currency": "EUR"}}, 409)
	opAs(testOwnerEmail, "pipeline_run", doc{"projectId": project, "requestId": eqReq, "query": "sunset", "methodId": "video-make", "wait": false}, 409)

	// 7. Read-only recovery via pipeline_get (by runId and by projectId+requestId) + cross-project denial + Hub read.
	getCap := func(email string, body doc) contract.PipelinePaidCapView {
		t.Helper()
		raw := opAs(email, "pipeline_get", body, 200)
		var rep contract.PipelineGetReply
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.Outcome == nil || rep.Outcome.PaidCap == nil {
			t.Fatalf("pipeline_get missing outcome.paidCap: %s", raw)
		}
		return *rep.Outcome.PaidCap
	}
	vByID := getCap(testOwnerEmail, doc{"runId": eqRunID})
	vByReq := getCap(testOwnerEmail, doc{"projectId": project, "requestId": eqReq})
	if vByID.Status != contract.PipelinePaidCapStatusReserved || !vByID.Pending || vByID.ReservedAmount != "0.750001" || vByID.FinalizedAmount != nil || vByID.KnownMinAmount != nil || !reflect.DeepEqual(vByReq, vByID) {
		t.Fatalf("in-flight paidCap mismatch: byID=%+v byReq=%+v", vByID, vByReq)
	}
	// Cross-project and different-caller recovery blocked.
	opAs("outsider@trial.test", "pipeline_get", doc{"runId": eqRunID}, 404)
	opAs("outsider@trial.test", "pipeline_get", doc{"projectId": project, "requestId": eqReq}, 404)
	opAs("agents@trial.test", "pipeline_get", doc{"projectId": project, "requestId": eqReq}, 404)
	if reply := agentView[hubCallResult](otherHub("tools/call", doc{"name": "pipeline_get", "arguments": doc{"projectId": project, "requestId": eqReq}})); !reply.IsError {
		t.Fatalf("cross-project Hub recovery should fail: resp=%+v", reply)
	}

	// 8. Broker interruption after handoff: claimPipelineAPI succeeds once, second claim refuses replay, unknown stays reserved.
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		run, err := getRun(q, eqRunID)
		if err != nil {
			return err
		}
		// Select step 0 (request) as succeeded and step 1 (video) as selected+reserved.
		if err := run.selectStep(q, 0); err != nil {
			return err
		}
		now := nowMs()
		run.Steps[0].State, run.Steps[0].FinishedAt = "succeeded", &now
		if err := run.selectStep(q, 1); err != nil {
			return err
		}
		run.Steps[1].State, run.Steps[1].StartedAt = "running", &now
		if err := run.put(q); err != nil {
			return err
		}
		// First claim hands off step 1 (video); second claim MUST NOT win (no duplicate dispatch).
		_, tok, won, _, err := claimPipelineAPI(q, eqRunID, run.row(1), "google-ai", "interaction_create")
		if err != nil || !won || tok == "" {
			return fmt.Errorf("first claim failed: won=%v tok=%q err=%v", won, tok, err)
		}
		_, _, won2, _, err := claimPipelineAPI(q, eqRunID, run.row(1), "google-ai", "interaction_create")
		if err != nil || won2 {
			return fmt.Errorf("second claim should not win after handoff: won2=%v err=%v", won2, err)
		}
		// Reload and simulate broker interruption (unknown:submit-unconfirmed).
		run, err = getRun(q, eqRunID)
		if err != nil {
			return err
		}
		return run.failStep(q, 1, "unknown:submit-unconfirmed", "Coordinator interrupted during submit")
	}); err != nil {
		t.Fatal(err)
	}
	vUnknown := getCap(testOwnerEmail, doc{"projectId": project, "requestId": eqReq})
	if vUnknown.Status != contract.PipelinePaidCapStatusUnfinalized || !vUnknown.Pending || vUnknown.ReservedAmount != "0.750001" || vUnknown.FinalizedAmount != nil || deref(vUnknown.Reason) != "unknown_provider_outcome" {
		t.Fatalf("interrupted run must keep unknown reserved: %+v", vUnknown)
	}

	// 9. Late/missing receipt, estimated-only token cost, and authoritative measured receipt reconciliation.
	lifecycleSQL(t, e, `INSERT INTO price_entry(id,subject,unit,price,currency,source,observed_at,effective_from)
		VALUES ('cap-vm-75','google-ai/interaction_create','max_per_call',0.75,'USD','owner',now(),now())`)
	const recReq = "invented-cap-reconcile"
	rawRec := opAs(testOwnerEmail, "pipeline_run", doc{"projectId": project, "requestId": recReq, "query": "ocean", "methodId": "video-make", "wait": false, "maxPaid": doc{"amount": "1.00", "currency": "USD"}}, 200)
	var recReply contract.PipelineRunReply
	if err := json.Unmarshal(rawRec, &recReply); err != nil {
		t.Fatal(err)
	}
	recRunID := recReply.Id
	// Advance run to settled + succeeded WITHOUT any tool_run receipt yet -> must stay unfinalized (missing_receipt), NEVER zero or final.
	var videoStepRow, runTokenHash string
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		run, err := getRun(q, recRunID)
		if err != nil {
			return err
		}
		videoStepRow = run.row(1)
		now := nowMs()
		for idx := range run.Definition.Steps {
			if err := run.selectStep(q, idx); err != nil {
				return err
			}
			if idx == 1 {
				run.Steps[idx].State, run.Steps[idx].StartedAt = "running", &now
				if err := run.put(q); err != nil {
					return err
				}
				_, tok, won, _, err := claimPipelineAPI(q, recRunID, videoStepRow, "google-ai", "interaction_create")
				if err != nil || !won {
					return fmt.Errorf("reconcile run claim failed: won=%v err=%v", won, err)
				}
				runTokenHash = sha256hex([]byte(tok))
				run, err = getRun(q, recRunID)
				if err != nil {
					return err
				}
				run.entry(1).Dispatch.Phase = contract.PipelineDispatchPhaseSettled
				run.entry(1).Dispatch.SettledAtMs = &now
			}
			run.Steps[idx].State, run.Steps[idx].FinishedAt = "succeeded", &now
		}
		return run.finish(q, "succeeded", "")
	}); err != nil {
		t.Fatal(err)
	}
	vMissing := getCap(testOwnerEmail, doc{"projectId": project, "requestId": recReq})
	if vMissing.Status != contract.PipelinePaidCapStatusUnfinalized || !vMissing.Pending || vMissing.ReservedAmount != "0.75" || vMissing.FinalizedAmount != nil || vMissing.KnownMinAmount != nil || deref(vMissing.Reason) != "missing_receipt" {
		t.Fatalf("missing receipt must not read zero or final: %+v", vMissing)
	}
	// Late estimated-only token receipt arrives -> still unfinalized (estimated_only), knownMinAmount set, reservation kept!
	estJob := "invented-est-job"
	if err := e.app.store.Write(e.ctx, nil, []string{"usageKey:google-ai:" + estJob}, func(q *Request) error {
		_, err := connRecord(q, contract.CallLine{
			CallId: newID(), TokenSha256: &runTokenHash, ExecutionId: &videoStepRow,
			Connection: "google-ai", Tool: "interaction_create", Status: 200, Outcome: contract.CallOutcomeOk,
			StartedAt: nowMs(), Ms: 10, UsageKey: ptr("google-ai:" + estJob),
		})
		if err != nil {
			return err
		}
		_, err = connRecord(q, contract.CallLine{
			CallId: newID(), TokenSha256: &runTokenHash, ExecutionId: &videoStepRow,
			Connection: "google-ai", Tool: "interaction_get", Status: 200, Outcome: contract.CallOutcomeOk,
			StartedAt: nowMs(), Ms: 5, UsageKey: ptr("google-ai:" + estJob),
			Usage: &contract.CallUsage{Unit: "tokens", Amount: 58240}, Model: ptr("gemini-omni-1.2-flash"),
			Tokens: &contract.CallTokens{Input: 20, Output: 58220, Kinds: map[string]int64{"text_input_tokens": 20, "video_output_tokens": 57920, "text_output_tokens": 300}},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	vEst := getCap(testOwnerEmail, doc{"projectId": project, "requestId": recReq})
	if vEst.Status != contract.PipelinePaidCapStatusUnfinalized || !vEst.Pending || vEst.ReservedAmount != "0.75" || vEst.FinalizedAmount != nil || deref(vEst.KnownMinAmount) != "0.69777" || deref(vEst.Reason) != "estimated_only" {
		t.Fatalf("estimated-only token cost must stay unfinalized with knownMinAmount: %+v", vEst)
	}

	// Separate run receiving an authoritative measured monetary receipt late -> reconciles to finalized!
	const measReq = "invented-cap-measured"
	rawMeas := opAs(testOwnerEmail, "pipeline_run", doc{"projectId": project, "requestId": measReq, "query": "forest", "methodId": "video-make", "wait": false, "maxPaid": doc{"amount": "1.00", "currency": "USD"}}, 200)
	var measReply contract.PipelineRunReply
	if err := json.Unmarshal(rawMeas, &measReply); err != nil {
		t.Fatal(err)
	}
	measRunID := measReply.Id
	var measStepRow, measTokenHash string
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		run, err := getRun(q, measRunID)
		if err != nil {
			return err
		}
		measStepRow = run.row(1)
		now := nowMs()
		for idx := range run.Definition.Steps {
			if err := run.selectStep(q, idx); err != nil {
				return err
			}
			if idx == 1 {
				run.Steps[idx].State, run.Steps[idx].StartedAt = "running", &now
				if err := run.put(q); err != nil {
					return err
				}
				_, tok, won, _, err := claimPipelineAPI(q, measRunID, measStepRow, "google-ai", "interaction_create")
				if err != nil || !won {
					return fmt.Errorf("measured run claim failed: won=%v err=%v", won, err)
				}
				measTokenHash = sha256hex([]byte(tok))
				run, err = getRun(q, measRunID)
				if err != nil {
					return err
				}
				run.entry(1).Dispatch.Phase = contract.PipelineDispatchPhaseSettled
				run.entry(1).Dispatch.SettledAtMs = &now
			}
			run.Steps[idx].State, run.Steps[idx].FinishedAt = "succeeded", &now
		}
		return run.finish(q, "succeeded", "")
	}); err != nil {
		t.Fatal(err)
	}
	// Late authoritative measured receipt (unit USD, amount 0.42) arrives via connRecord.
	measJob := "invented-meas-job"
	if err := e.app.store.Write(e.ctx, nil, []string{"usageKey:google-ai:" + measJob}, func(q *Request) error {
		_, err := connRecord(q, contract.CallLine{
			CallId: newID(), TokenSha256: &measTokenHash, ExecutionId: &measStepRow,
			Connection: "google-ai", Tool: "interaction_create", Status: 200, Outcome: contract.CallOutcomeOk,
			StartedAt: nowMs(), Ms: 10, UsageKey: ptr("google-ai:" + measJob),
		})
		if err != nil {
			return err
		}
		_, err = connRecord(q, contract.CallLine{
			CallId: newID(), TokenSha256: &measTokenHash, ExecutionId: &measStepRow,
			Connection: "google-ai", Tool: "interaction_get", Status: 200, Outcome: contract.CallOutcomeOk,
			StartedAt: nowMs(), Ms: 5, UsageKey: ptr("google-ai:" + measJob),
			Usage: &contract.CallUsage{Unit: "USD", Amount: 0.42},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	vFin := getCap(testOwnerEmail, doc{"projectId": project, "requestId": measReq})
	vFinByID := getCap(testOwnerEmail, doc{"runId": measRunID})
	if vFin.Status != contract.PipelinePaidCapStatusFinalized || vFin.Pending || vFin.ReservedAmount != "0" || deref(vFin.FinalizedAmount) != "0.42" || deref(vFin.KnownMinAmount) != "0.42" || !reflect.DeepEqual(vFin, vFinByID) {
		t.Fatalf("authoritative measured receipt did not finalize: byReq=%+v byID=%+v", vFin, vFinByID)
	}

	// 10. Run cancelled before any paid step handed off -> finalized at exact 0 (no_paid_dispatch).
	const cancelReq = "invented-cap-cancel-early"
	rawCancel := opAs(testOwnerEmail, "pipeline_run", doc{"projectId": project, "requestId": cancelReq, "query": "cloud", "methodId": "video-make", "wait": false, "maxPaid": doc{"amount": "1.00", "currency": "USD"}}, 200)
	var cancelReply contract.PipelineRunReply
	if err := json.Unmarshal(rawCancel, &cancelReply); err != nil {
		t.Fatal(err)
	}
	if _, err := pipelineCancel(e.ctx, e.app, cancelReply.Id); err != nil {
		t.Fatal(err)
	}
	vCancel := getCap(testOwnerEmail, doc{"projectId": project, "requestId": cancelReq})
	if vCancel.Status != contract.PipelinePaidCapStatusFinalized || vCancel.Pending || vCancel.ReservedAmount != "0" || deref(vCancel.FinalizedAmount) != "0" || deref(vCancel.Reason) != "no_paid_dispatch" {
		t.Fatalf("early cancel without paid dispatch should finalize at 0: %+v", vCancel)
	}

	// 11. pipeline_rerun refuses capped runs (both mode all and mode failed) with 409 and creates no new run.
	for _, mode := range []string{"all", "failed"} {
		opAs(testOwnerEmail, "pipeline_rerun", doc{"runId": measRunID, "mode": mode, "requestId": "invented-rerun-" + mode}, 409)
	}
	var reruns int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE kind='pipeline_run' AND data->>'rerunOf'=$1`, measRunID).Scan(&reruns); err != nil || reruns != 0 {
		t.Fatalf("capped rerun created %d runs (err=%v), want 0", reruns, err)
	}
}

func checkPipelineRequestRecovery(t *testing.T, e *testCoordEnv) {
	t.Helper()
	const project, other = "specq", "desiign"
	const requestID, lookalike = "invented-é-回復-🧪", "invented-e\u0301-回復-🧪"
	// Keep the shipped method entry but give this isolated coordinator a
	// deterministic local pipeline. Its dispatch loop is off.
	files, broken := shippedDefinitions()
	for i := range files {
		if files[i].kind == "pipeline" && files[i].id == "coding-task" {
			files[i].raw = []byte(`{"id":"coding-task","version":2,"steps":[{"id":"implement","kind":"script","command":"true"}]}`)
		}
	}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return reconcileDefinitions(q, files, broken, "invented pipeline recovery fixture")
	}); err != nil {
		t.Fatal(err)
	}
	e.app.agentHubOrigin = "https://invented-recovery.example.test"
	lifecycleSQL(t, e, `INSERT INTO oauth_client(client_id,client_name,redirect_uris) VALUES ('recovery-client','Fixture',ARRAY['http://localhost/callback'])`)
	hub := func(conn, email string) func(string, doc) json.RawMessage {
		token := "invented-recovery-" + conn
		lifecycleSQL(t, e, `INSERT INTO agent_connection(id,person_email,label,client_id,client_claim,run_token_id) VALUES ($1,$2,'Fixture','recovery-client','','')`, conn, email)
		lifecycleSQL(t, e, `INSERT INTO oauth_token(id,sha256,kind,agent_connection_id,client_id,person_email,expires_at)
			VALUES ($1,$2,'access',$1,'recovery-client',$3,now()+interval '1 hour')`, conn, sha256hex([]byte(token)), email)
		var session string
		rpc := func(method string, params doc) json.RawMessage {
			t.Helper()
			req := httptest.NewRequest("POST", "/mcp", bytes.NewReader(jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Mcp-Session-Id", session)
			w := httptest.NewRecorder()
			e.app.agentHubMCPPost(w, req)
			var reply struct {
				Result json.RawMessage
				Error  *hubRPCError
			}
			if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || reply.Error != nil || w.Code != 200 {
				t.Fatalf("Hub %s: %d %s", method, w.Code, w.Body.String())
			}
			session = firstString(w.Header().Get("Mcp-Session-Id"), session)
			return reply.Result
		}
		rpc("initialize", doc{})
		return rpc
	}
	owner := hub("recovery-owner", testOwnerEmail)
	call := func(rpc func(string, doc) json.RawMessage, tool string, args doc, wantError string) contract.PipelineRunReply {
		t.Helper()
		reply := agentView[hubCallResult](rpc("tools/call", doc{"name": tool, "arguments": args}))
		if len(reply.Content) != 1 {
			t.Fatalf("Hub %s: %+v", tool, reply)
		}
		body := reply.Content[0].Text
		if wantError != "" {
			if !reply.IsError || body != wantError {
				t.Fatalf("Hub %s: %q, want exactly %q", tool, body, wantError)
			}
			return contract.PipelineRunReply{}
		}
		var run contract.PipelineRunReply
		if err := json.Unmarshal([]byte(body), &run); err != nil || reply.IsError || run.Id == "" {
			t.Fatalf("Hub %s: %s (%v)", tool, body, err)
		}
		return run
	}
	selector := doc{"projectId": project, "requestId": requestID}
	if tools := agentView[hubToolsListResult](owner("tools/list", doc{})).Tools; !slices.ContainsFunc(tools, func(tool mcpserve.Tool) bool {
		if tool.Name != "pipeline_get" {
			return false
		}
		schema := recOf(tool.InputSchema)
		return recOf(schema["properties"])["requestId"] != nil && string(schema["required"]) == `["projectId"]` && len(jsonList(schema["oneOf"])) == 2
	}) {
		t.Error("Hub catalogue does not advertise both pipeline_get selectors")
	}
	call(owner, "pipeline_get", selector, "Unknown pipeline run")
	op := func(name string, args doc, want int) map[string]any {
		t.Helper()
		status, reply := e.callJSON(t, "POST", "/api/ops/"+name, args, e.ownerHeaders())
		if status != want {
			t.Fatalf("HTTP %s: %d %v, want %d", name, status, reply, want)
		}
		return reply
	}
	stored := func() string {
		t.Helper()
		var state string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `
			SELECT jsonb_build_array(
			 (SELECT count(*) FROM execution WHERE kind <> 'tool_run'),
			 (SELECT count(*) FROM pipeline_work),
			 (SELECT count(*) FROM command),
			 (SELECT count(*) FROM app_callback),
			 (SELECT count(*) FROM required_reservation_intent),
			 (SELECT count(*) FROM execution_totals WHERE connection_cost IS NOT NULL)
			)::text`).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	start := doc{"projectId": project, "requestId": requestID, "methodId": "coding-task", "query": "Invented"}
	// Dispatch is deliberately off. Lose the start response and recover by its original key alone.
	_ = call(owner, "pipeline_run", start, "")
	before := stored()
	run := call(owner, "pipeline_get", selector, "")
	old := call(owner, "pipeline_get", doc{"projectId": project, "runId": run.Id}, "")
	if run.State != "running" || deref(run.RequestId) != requestID || run.Outcome == nil || run.Outcome.Cost != nil ||
		!sameJSON(jsonBytes(run), jsonBytes(old)) {
		t.Fatalf("running recovery differs from runId or invented a cost: %s vs %s", jsonBytes(run), jsonBytes(old))
	}
	member := hub("recovery-member", "agents@trial.test")
	call(member, "pipeline_get", doc{"projectId": project, "runId": run.Id}, "") // The project is visible to this person.
	call(member, "pipeline_get", selector, "Unknown pipeline run")
	call(hub("recovery-outsider", "outsider@trial.test"), "pipeline_get", selector, "Project "+project+" is not accessible to your outside agent")
	call(owner, "pipeline_get", doc{"projectId": other, "requestId": requestID}, "Unknown pipeline run")
	call(owner, "pipeline_get", doc{"projectId": project, "requestId": lookalike}, "Unknown pipeline run")
	for _, args := range []doc{{"projectId": project}, {"projectId": project, "runId": run.Id, "requestId": requestID}, {"runId": nil, "requestId": requestID}, {"requestId": requestID}} {
		op("pipeline_get", args, 400)
	}
	if full := op("pipeline_get", doc{"runId": run.Id}, 200); full["id"] != run.Id || full["plan"] == nil ||
		!sameJSON(jsonBytes(full), jsonBytes(op("pipeline_get", selector, 200))) || run.Plan != nil || run.Example != nil || run.RequestedBy != nil {
		t.Fatal("selector changed the full HTTP view or Hub redactions")
	}
	if after := stored(); before != after {
		t.Fatalf("readback changed work, reservations or cost: %s → %s", before, after)
	}
	if again := call(owner, "pipeline_run", start, ""); again.Id != run.Id || stored() != before {
		t.Fatal("explicit same-key submission changed the run identity or started more work")
	}
	otherStart := maps.Clone(start)
	otherStart["projectId"], otherStart["wait"] = other, false
	foreign := op("pipeline_run", otherStart, 200)["id"]
	if recovered := call(owner, "pipeline_get", doc{"projectId": other, "requestId": requestID}, ""); foreign == run.Id || recovered.Id != foreign {
		t.Fatal("the same requestId in two projects was resolved outside its project")
	}
	// The native route gets its project from the receipt and its caller from the bound execution.
	const host, session, execution, command = "invented-recovery-host", "recovery-session", "recovery-execution", "recovery-command"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,directed_by) VALUES($1,$2,$3)`, session, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,session_id,project_id,directed_by,host_id)
		VALUES($1,'agent_run','running',$2,$3,$4,$5)`, execution, session, project, testOwnerEmail, host)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status)
		VALUES($1,$2,$3,$4,'start','started')`, command, execution, session, host)
	native := contract.ProjectReceipt{HostId: host, CommandId: command, ExecutionId: execution, Delegation: contract.ProjectRequest{
		ProjectId: project, Operation: contract.ProjectOperationPipelineGet, RequestId: "invented-transport-id",
		Arguments: contract.ProjectArguments{"requestId": jsonBytes(requestID)},
	}}
	if code, reply := e.callJSON(t, "POST", contract.RouteProjectOperations.Path, native, headers); code != 200 || reply["id"] != run.Id {
		t.Fatalf("native recovery: %d %v", code, reply)
	}
	native.Delegation.Arguments["projectId"] = jsonBytes(other)
	if code, reply := e.callJSON(t, "POST", contract.RouteProjectOperations.Path, native, headers); code != 403 {
		t.Fatalf("native recovery accepted an unbound project: %d %v", code, reply)
	}
	// When fleetOperations also advertises pipeline_get, the executor calls agent-tools.
	for _, check := range []struct {
		args doc
		want int
	}{
		{doc{"requestId": requestID}, 200},
		{doc{"runId": run.Id}, 200},
		{doc{"projectId": other, "requestId": requestID}, 403},
	} {
		wire := contract.AgentToolsRequest{HostId: host, CommandId: command, ExecutionId: new(execution),
			Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{"name": "pipeline_get", "arguments": check.args}}),
		}
		code, reply := e.callJSON(t, "POST", contract.RouteAgentTools.Path, wire, headers)
		if code != check.want || code == 200 && !strings.Contains(string(jsonBytes(reply)), run.Id) {
			t.Fatalf("native agent-tools pipeline_get %v: %d %v, want %d", check.args, code, reply, check.want)
		}
	}
	// An app and its approver are separate callers, as are two apps of one project.
	const appID, appRequest = "invented-recovery-app", "invented-app-request"
	lifecycleSQL(t, e, `INSERT INTO project_app(id,project_id,name,state,request_id,asked_by,approved_by,payload,created_at,updated_at)
		VALUES($1,$2,'Invented','active',$1,$3,$3,'{}',now(),now())`, appID, project, testOwnerEmail)
	appOp := func(id, name string, args doc, want int) any {
		t.Helper()
		person := e.app.peopleSnapshot().person(testOwnerEmail)
		caller := &appCaller{ID: id, ProjectID: project}
		q := &Request{app: e.app, person: caller.narrow(person), caller: caller}
		res, err := e.app.runOp(q, name, jsonBytes(args), nil)
		code := 200
		if err != nil {
			code, _, _ = errorAnswer(err)
		}
		if code != want {
			t.Fatalf("app %s %s: %d %v, want %d", id, name, code, err, want)
		}
		return res
	}
	appStarted := appOp(appID, "pipeline_run", doc{"projectId": project, "requestId": appRequest, "methodId": "coding-task", "query": "Invented", "wait": false}, 200).(contract.PipelineRunReply)
	appSelector := doc{"projectId": project, "requestId": appRequest}
	if recovered := appOp(appID, "pipeline_get", appSelector, 200).(contract.PipelineGetReply); recovered.Id != appStarted.Id {
		t.Fatal("app recovery returned the wrong run")
	}
	appOp("invented-other-app", "pipeline_get", appSelector, 404)
	appOp(appID, "pipeline_get", selector, 404)
	call(owner, "pipeline_get", appSelector, "Unknown pipeline run")

	// Write through the normal runner inside the transaction used by native project submissions.
	// A separate HTTP read overlaps the uncommitted row, then sees the existing run after commit.
	const pending = "invented-concurrent-commit"
	var pendingID string
	actor := &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail)}
	if err := e.app.store.Write(e.ctx, actor, []string{GLOBAL}, func(q *Request) error {
		out, err := runPipeline(q, "pipeline", project, pending, "Invented", new("coding-task"), nil, "", nil, nil, nil, nil, false)
		if err != nil {
			return err
		}
		pendingID = rawText(out["id"])
		op("pipeline_get", doc{"projectId": project, "requestId": pending}, 404)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := call(owner, "pipeline_get", doc{"projectId": project, "requestId": pending}, ""); got.Id != pendingID {
		t.Fatalf("recovery after commit: %s, want %s", got.Id, pendingID)
	}
	if _, err := pipelineCancel(e.ctx, e.app, run.Id); err != nil {
		t.Fatal(err)
	}
	ended := call(owner, "pipeline_get", selector, "")
	byID := call(owner, "pipeline_get", doc{"projectId": project, "runId": run.Id}, "")
	if ended.State != "cancelled" || jsonPathString(ended.Result, "error.code") == "" || ended.Outcome == nil || ended.Outcome.Cost != nil ||
		!sameJSON(jsonBytes(ended), jsonBytes(byID)) {
		t.Fatalf("ended recovery changed the run result or invented cost: %s vs %s", jsonBytes(ended), jsonBytes(byID))
	}
	rerun := op("pipeline_rerun", doc{"runId": run.Id, "requestId": requestID, "mode": "all"}, 200)
	if read := call(owner, "pipeline_get", selector, ""); rerun["runId"] == run.Id || read.Id != run.Id {
		t.Fatal("recovery confused a same-project rerun with the original submission")
	}

	// Finish the other fixture through the production result writer with invented local output.
	objects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer objects.Close()
	prevSecrets := storeSecretsDir
	storeSecretsDir = t.TempDir()
	defer func() { storeSecretsDir = prevSecrets }()
	const store = "invented-recovery-store"
	if err := os.WriteFile(storeKeyFile(store), jsonBytes(storeKey{AccessKeyID: "invented", SecretAccessKey: "invented"}), 0o600); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES($1,$2,'b',$3,'reachable')`, store, defaultLocations[0], objects.URL)
	output := json.RawMessage(`{"summary":"Invented original"}`)
	var producer string
	if err := e.app.store.Write(e.ctx, actor, []string{GLOBAL}, func(q *Request) error {
		record, err := getRun(q, pendingID)
		if err != nil {
			return err
		}
		if err := record.selectStep(q, 0); err != nil {
			return err
		}
		entry := record.entry(0)
		if entry.Dispatch == nil {
			return fmt.Errorf("fixture step was not selected")
		}
		producer = refExecutionID(entry)
		pipelineHandOff(entry.Dispatch, sha256hex([]byte("invented fixture handoff")))
		record.Steps[0].State = "running"
		if err := record.put(q); err != nil {
			return err
		}
		if err := materializePipelineOutput(q.ctx(), e.app, record, 0, output); err != nil {
			return err
		}
		if err := record.completeStep(q, 0, output, nil); err != nil {
			return err
		}
		return record.finish(q, "succeeded", "")
	}); err != nil {
		t.Fatal(err)
	}
	retained := call(owner, "pipeline_get", doc{"projectId": project, "requestId": pending}, "")
	old = call(owner, "pipeline_get", doc{"projectId": project, "runId": pendingID}, "")
	if retained.State != "succeeded" || retained.CanonicalResult == nil || retained.CanonicalResult.ProducerExecutionId != producer ||
		retained.CanonicalResult.Artifact.Sha256 != sha256hex(jsonNorm(output)) ||
		jsonPathString(retained.Result, "outputs.implement.summary") != "Invented original" || !sameJSON(jsonBytes(retained), jsonBytes(old)) {
		t.Fatalf("recovery lost the original result: %s", jsonBytes(retained))
	}
	t.Logf("Recovered original run %s, producer %s, artifact %s, sha256 %s", retained.Id, producer,
		retained.CanonicalResult.Artifact.ArtifactId, retained.CanonicalResult.Artifact.Sha256)
}

// FLT-153: a Hub task can lose its experiment requirement before reporting, or
// lose the source criterion when acceptance sends unfinished work to a remainder.
func checkHubTaskAcceptance(t *testing.T, e *testCoordEnv, hub *hubFleetCall, project string) {
	t.Helper()
	hubOp := func(op string, body doc) any {
		t.Helper()
		body["projectId"] = project
		out, err := e.app.dispatchHubFleetOp(e.ctx, httptest.NewRequest("POST", "/mcp", nil), hub, op, jsonBytes(body))
		if err != nil {
			t.Fatalf("Hub %s: %v", op, err)
		}
		return out.result
	}
	call := func(op string, body doc) map[string]any {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/ops/"+op, body, e.ownerHeaders())
		if code != 200 {
			t.Fatalf("%s: HTTP %d: %v", op, code, reply)
		}
		return reply
	}
	detail := func(id string) contract.TaskDetail {
		t.Helper()
		return hubOp("task_get", doc{"taskId": id}).(contract.TaskDetail)
	}
	ordinary := hubOp("task_create", doc{"title": "Invented ordinary edit", "requestId": newID(),
		"completionRequirements": doc{"visualImpact": "nonvisual"}}).(taskCreateReply).Id
	if got := recOf(detail(ordinary).CompletionRequirements)["experiment"]; len(got) != 0 && string(got) != "false" {
		t.Fatalf("ordinary task read back with experiment=%s", got)
	}
	experiment := hubOp("task_create", doc{"title": "Invented experiment", "requestId": newID(), "holdReason": "fplan",
		"completionRequirements": doc{"experiment": true, "visualImpact": "nonvisual"}}).(taskCreateReply).Id
	if got := recOf(detail(experiment).CompletionRequirements)["experiment"]; string(got) != "true" {
		t.Fatalf("experiment task read back with experiment=%s", got)
	}

	const criterion = "Read the retained comparison for the second sample"
	const scenario = "sample-admission"
	agreement := contract.FplanAgreement{
		Goal: "Compare two invented samples", GoalCheck: criterion, Responsible: "Worker",
		GoalEvidenceRequirements: []contract.FplanEvidenceRequirement{{Scenario: scenario, Mode: "enforced"}},
		Items: []contract.FplanItem{{Id: "SAMPLE", Outcome: "Retain both samples", AcceptedOption: "Compare both",
			Check: criterion, Responsible: "Worker", Verifier: "Independent reviewer", NextStep: "Collect sample two", TaskIds: []string{experiment}}},
	}
	round := call("question_ask", doc{"projectId": project, "taskId": experiment, "requestId": newID(),
		"text": "Approve the invented comparison?", "fplanRound": true, "fplanAgreement": agreement})
	roundID, ok := round["id"].(string)
	if !ok || roundID == "" {
		t.Fatalf("agreement question missing its ID: %v", round)
	}
	call("question_answer", doc{"questionId": roundID, "answer": "Approve and implement the comparison"})
	agreement.RoundId = roundID
	call("fplan_apply", doc{"taskId": experiment, "requestId": newID(), "action": "implement", "baseRevision": 0, "agreement": agreement})

	// The fixture starts the executor itself, so settle the agreement reply first.
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		wake, err := q.db().TaskWakeGet(q.ctx(), "reply:"+roundID)
		if err != nil {
			return err
		}
		return applyTaskWake(q, wake.NextAttemptAt, &kitClaim{Key: wake.ID, Guard: []any{wake.Revision}})
	}); err != nil {
		t.Fatalf("process agreement reply: %v", err)
	}

	for _, id := range []string{experiment, ordinary} {
		if id == ordinary {
			call("task_release", doc{"taskId": ordinary})
		}
		// Stand in for an executor's start, with no result stored until worker_done.
		sid, run := newID(), newID()
		lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", sid, id, project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at)
			VALUES($1,'agent_run','running','confirmed',$2,$3,$4,$5,now())`, run, id, sid, project, testOwnerEmail)
		write := func(f func(q *Request) error) {
			t.Helper()
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, f); err != nil {
				t.Fatal(err)
			}
		}
		write(func(q *Request) error {
			_, err := taskTransition(q, id, "first_execution", "")
			return err
		})
		report := func(summary, verdict, want string, parts ...contract.WorkerRequirement) {
			t.Helper()
			write(func(q *Request) error {
				q.agent = "execution:" + run
				reply, err := workerDone(q, &contract.WorkerDoneRequest{ExecutionId: run, Outcome: jsonBytes("succeeded"),
					Summary: jsonBytes(summary), Verdict: ptr(verdict), Requirements: parts})
				if err != nil {
					return err
				}
				if want != "" && (reply.Action != "rejected" || deref(reply.Code) != want) || want == "" && reply.Action != "accepted" {
					return fmt.Errorf("worker_done for %s: %s %s %s", id, reply.Action, deref(reply.Code), deref(reply.Reason))
				}
				return nil
			})
		}
		if id == experiment {
			const incomplete = "Verdict: inconclusive on the first sample\nRecommendation: Collect sample two\nNext tasks: Collect sample two"
			report(incomplete, "pass", "experiment_verdict_missing")
			report(incomplete+"\nMissing evidence: The second sample has yet to run", "partial", "",
				contract.WorkerRequirement{Id: "sample-two", Missing: ptr("Collect sample two"), TaskId: ptr(ordinary)})
		} else {
			report("Updated the invented answer.", "pass", "")
		}
		write(func(q *Request) error {
			_, err := executionTransition(q, run, executionEvent{To: "succeeded", Observation: "confirmed"})
			return err
		})
		call("task_request_acceptance", doc{"taskId": id})
		offer := detail(id).DeliveredResult
		if offer == nil {
			t.Fatalf("task %s has no result to accept", id)
		}
		for range 2 {
			call("task_accept", doc{"taskId": id, "resultId": offer.ResultId})
		}
		if saved := detail(id); saved.State != "completed" || saved.AcceptedAt == nil {
			t.Fatalf("task %s was not accepted: %s", id, saved.State)
		}
	}
	saved := detail(experiment)
	if len(saved.Remainder) != 1 {
		t.Fatalf("expected one new remainder: %+v", saved.Remainder)
	}
	var carrierID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id FROM task WHERE project_id=$1 AND (code=$2 OR id=$2)",
		project, saved.Remainder[0].Carrier).Scan(&carrierID); err != nil {
		t.Fatal(err)
	}
	if carrierID == ordinary {
		t.Fatal("the named ordinary task could not carry the experiment requirement")
	}
	carrier := detail(carrierID)
	if len(carrier.RemainderSources) != 1 || string(recOf(carrier.CompletionRequirements)["experiment"]) != "true" {
		t.Fatalf("remainder did not retain the experiment requirement and one source: %s %s", carrier.CompletionRequirements, carrier.RemainderSources)
	}
	plans := hubOp("fplan_get", doc{"taskId": carrier.Id}).(contract.FplanGetReply).Plans
	want := fplanRemainderView{SourceTaskID: experiment, SourceTask: firstString(deref(saved.Code), experiment),
		remainderAgreement: remainderAgreement{AnchorTaskID: experiment, Revision: 1, AgreementVersion: 1,
			ItemID: "SAMPLE", ItemVersion: 1, Criterion: criterion, Disposition: "carried"}}
	if len(plans) != 1 {
		t.Fatalf("remainder can open %d plans, want one", len(plans))
	}
	var view struct {
		Remainder []fplanRemainderView
	}
	if err := json.Unmarshal(plans[0], &view); err != nil || len(view.Remainder) != 1 {
		t.Fatalf("read remainder agreement: %s (%v)", plans[0], err)
	}
	got := view.Remainder[0]
	got.Reason = ""
	if got != want {
		t.Fatalf("remainder agreement: %+v, want %+v", got, want)
	}

	// PROOF: observed and disabled scenarios cannot establish the effect of enforcement.
	const evidenceURL = "https://evidence.example.test/"
	evidence := contract.FplanCheck{AgreementVersion: 1, Outcome: "passed", Version: "invented-v1",
		Observation: "Read the result of invented sample admission", Link: evidenceURL + "effect",
		ObservedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Facts: []contract.FplanEvidenceFact{{Scenario: scenario, Version: "invented-v1", Link: evidenceURL + "effect",
			InstallationLink: ptr(evidenceURL + "install"), ActivationLink: ptr(evidenceURL + "activate")}}}
	for _, mode := range []contract.FplanEvidenceMode{"observed", "disabled", "enforced"} {
		evidence.Facts[0].Mode = mode
		want := http.StatusConflict
		if mode == "enforced" {
			want = http.StatusOK
		}
		code, reply := e.callJSON(t, "POST", "/api/ops/fplan_apply", doc{"taskId": experiment, "requestId": newID(),
			"action": "verify", "baseRevision": 1, "evidence": evidence}, e.ownerHeaders())
		if code != want {
			t.Fatalf("verify %s evidence: HTTP %d, want %d: %v", mode, code, want, reply)
		}
	}
	hubOp("fplan_apply", doc{"taskId": experiment, "requestId": newID(), "action": "report",
		"baseRevision": 2, "itemId": "SAMPLE", "version": "invented-worker-v1"})
	verify := doc{"taskId": experiment, "requestId": newID(), "action": "verify", "baseRevision": 3, "itemId": "SAMPLE", "evidence": evidence}
	if code, reply := e.callJSON(t, "POST", "/api/ops/fplan_apply", verify, e.ownerHeaders()); code != 409 || !strings.Contains(fmt.Sprint(reply), "latest item report") {
		t.Fatalf("pre-report observation: HTTP %d: %v", code, reply)
	}
	evidence.ObservedAt = time.Now().UTC().Format(time.RFC3339Nano)
	verify["evidence"] = evidence
	if item := recOf(jsonBytes(call("fplan_apply", verify)["plan"]))["items"]; !strings.Contains(string(item), `"status":"confirmed"`) {
		t.Fatalf("post-report observation on a different version: %s", item)
	}
	report := hubOp("fplan_apply", doc{"taskId": experiment, "requestId": newID(), "action": "report",
		"baseRevision": 4, "itemId": "SAMPLE", "version": evidence.Version}).(contract.FplanApplyReply)
	if !strings.Contains(string(recOf(report.Plan)["items"]), `"status":"unverified"`) {
		t.Fatalf("new report retained verification: %s", report.Plan)
	}
}

func checkHubServiceAudience(t *testing.T, e *testCoordEnv) {
	const project, closedProject, service, server = "invented-audience", "invented-closed", "invented-service", "invented-host"
	const connection, serviceToken = project + "-server", "invented-service-token-digest"
	owner := e.ownerHeaders()
	op := func(name string, body doc, headers map[string]string, want int) map[string]any {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/ops/"+name, body, headers)
		if code != want {
			t.Fatalf("%s: status %d, want %d: %v", name, code, want, reply)
		}
		return reply
	}
	for _, id := range []string{project, closedProject, "fleet"} {
		op("project_create", doc{"id": id, "requestId": id, "content": doc{
			"contextFiles": []doc{}, "settings": doc{"id": id, "name": "Invented", "contextFiles": []string{}, "outsideAgents": id != closedProject},
		}}, owner, 200)
	}
	raw, err := os.ReadFile(e.app.peopleFile)
	if err != nil {
		t.Fatal(err)
	}
	var roster []json.RawMessage
	if err = json.Unmarshal(raw, &roster); err != nil {
		t.Fatal(err)
	}
	roster = append(roster,
		json.RawMessage(`{"email":"invented-service","name":"Invented service","roles":["operator"],"grants":[{"kind":"*"}],"accessCommonName":"invented.access"}`),
		json.RawMessage(`{"email":"invented-unassigned","name":"Invented unassigned service","roles":["operator"],"accessCommonName":"unassigned.access"}`))
	if err = os.WriteFile(e.app.peopleFile, jsonBytes(roster), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = e.app.refreshPeople(e.ctx); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, "INSERT INTO access_server(id,address) VALUES ($1,'fixture.invented.test')", server)
	lifecycleSQL(t, e, `INSERT INTO oauth_client(client_id,client_name,redirect_uris) VALUES ('audience-client','Fixture',ARRAY['http://localhost/callback'])`)
	for conn, email := range map[string]string{"owner-audience": testOwnerEmail, "full-audience": "agents@trial.test", "outsider-audience": "outsider@trial.test"} {
		lifecycleSQL(t, e, `INSERT INTO agent_connection(id,person_email,label,client_id,client_claim,run_token_id) VALUES ($1,$2,'Fixture','audience-client','','')`, conn, email)
		lifecycleSQL(t, e, `INSERT INTO oauth_token(id,sha256,kind,agent_connection_id,client_id,person_email,expires_at)
			VALUES ($1,$2,'access',$1,'audience-client',$3,now()+interval '1 hour')`, conn, sha256hex([]byte("invented-oauth-"+conn)), email)
	}
	original := []string{testOwnerEmail, "agents@trial.test"}
	createGrant := func(project, request string, people []string, expiresAt *int64) string {
		body := doc{"projectId": project, "server": server, "kind": "server", "level": "read",
			"scope": doc{"services": []string{"*"}}, "people": people, "reason": "Invented fixture grant", "requestId": request,
		}
		if expiresAt != nil {
			body["expiresAt"] = *expiresAt
		}
		reply := op("access_grant_ask", body, owner, 200)
		op("question_answer", doc{"questionId": reply["questionId"], "answer": approvalYes}, owner, 200)
		id := reply["id"].(string)
		// Record a successful provision result using the same writer as the live access queue.
		err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			row, err := q.db().AccessGrantGet(q.ctx(), id)
			if err != nil {
				return err
			}
			return accessWorkRecord(q, time.Now(), accessGrantOf(row), "provision", accessOutcome{})
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	future := time.Now().Add(time.Hour).UnixMilli()
	id := createGrant(project, "named", original, nil)
	wholeProject := createGrant(project, "any-member", nil, &future)
	foreign := createGrant(closedProject, "other-grant", original, &future)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return runTokenPut(q, runToken{ID: "run-token:audience-fixture", Sha256: serviceToken, ProjectID: new(project),
			DirectedBy: new(service), Connections: []string{connection}, CreatedAt: jsonBytes(nowMs())})
	}); err != nil {
		t.Fatal(err)
	}

	auth := func(conn string) *hubAuthContext {
		t.Helper()
		r := httptest.NewRequest("POST", "/mcp", nil)
		r.Header.Set("Authorization", "Bearer invented-oauth-"+conn)
		w := httptest.NewRecorder()
		p, ok := e.app.authenticateHubBearer(w, r)
		if !ok {
			t.Fatalf("Hub bearer: %d %s", w.Code, w.Body)
		}
		return p
	}
	hub := func(caller *hubAuthContext, body doc, want int) any {
		t.Helper()
		call := &hubFleetCall{auth: caller, sessionID: "ms_audience.signature", started: time.Now()}
		out, err := e.app.dispatchHubFleetOp(e.ctx, httptest.NewRequest("POST", "/mcp", nil), call, accessGrantPeopleOp, jsonBytes(body))
		code := 200
		if err != nil {
			code, _, _ = errorAnswer(err)
		}
		if code != want {
			t.Fatalf("Hub audience: status %d, want %d: %v", code, want, err)
		}
		return out.result
	}
	caller := auth("owner-audience")
	read, err := e.app.dispatchHubTool(e.ctx, httptest.NewRequest("POST", "/mcp", nil), caller, "access_grants", jsonBytes(doc{"projectId": project}))
	if err != nil || !strings.Contains(string(jsonBytes(read.result)), id) || strings.Contains(string(jsonBytes(read.result)), foreign) {
		t.Fatalf("scoped Hub read: %s, %v", jsonBytes(read.result), err)
	}
	e.app.agentHubOrigin = "https://invented-hub.example.test"
	var mcpSession string
	rpc := func(method string, params doc) json.RawMessage {
		t.Helper()
		body := jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req := httptest.NewRequest("POST", "/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer invented-oauth-owner-audience")
		if mcpSession != "" {
			req.Header.Set("Mcp-Session-Id", mcpSession)
		}
		w := httptest.NewRecorder()
		e.app.agentHubMCPPost(w, req)
		mcpSession = w.Header().Get("Mcp-Session-Id")
		var reply struct {
			Result json.RawMessage
			Error  *hubRPCError
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || reply.Error != nil || w.Code != 200 || mcpSession == "" {
			t.Fatalf("Hub %s: %d %s", method, w.Code, w.Body.String())
		}
		return reply.Result
	}
	init := agentView[hubInitResult](rpc("initialize", doc{}))
	if strings.Count(init.Instructions, "\n# fdesign\n") != 1 || !strings.Contains(init.Instructions, "fdesign revision") ||
		strings.Contains(init.Instructions, "# Fleet fdesign workflow") {
		t.Fatal("Hub initialization did not advertise the single unbound fdesign entry")
	}
	rpc("tools/list", doc{})
	// Repeat the same read in the existing MCP session after exercising both
	// project scopes and the outside-agent refusal.
	for _, id := range []string{project, closedProject, "fleet", project} {
		reply := agentView[hubCallResult](rpc("tools/call", doc{"name": "project_context", "arguments": doc{"projectId": id, "fdesign": true}}))
		if len(reply.Content) != 1 {
			t.Fatalf("Hub fdesign reply for %s has %d content blocks", id, len(reply.Content))
		}
		if id == closedProject {
			if !reply.IsError || !strings.Contains(reply.Content[0].Text, "not accessible to your outside agent") {
				t.Fatal("Hub loaded fdesign under a project closed to outside agents")
			}
			continue
		}
		var bundle fdesignBundle
		if err := json.Unmarshal([]byte(reply.Content[0].Text), &bundle); err != nil || reply.IsError ||
			bundle.ProjectID != id || bundle.SHA256 != sha256Text(bundle.Text) ||
			!strings.Contains(bundle.Text, "Fork the retained design") || strings.Contains(bundle.Text, "# Fleet fdesign workflow") != (id == "fleet") {
			t.Fatalf("Hub fdesign bundle for fixture project %s: %v", id, err)
		}
	}
	args := doc{"projectId": project, "grant": id, "add": []string{service}}
	hub(auth("full-audience"), args, 403)
	hub(auth("outsider-audience"), args, 403)
	hub(caller, doc{"projectId": project, "grant": foreign, "add": []string{service}}, 404)
	hub(caller, doc{"projectId": closedProject, "grant": foreign, "add": []string{service}}, 403)
	hub(caller, doc{"projectId": project, "grant": id, "add": []string{"invented-unassigned"}}, 400)
	hub(caller, doc{"projectId": project, "grant": id, "add": []string{testOwnerEmail}}, 403)
	hub(caller, doc{"projectId": project, "grant": id, "remove": []string{testOwnerEmail}}, 403)
	hub(caller, doc{"projectId": project, "grant": id, "addGroups": []string{"invented-group"}}, 403)
	hub(caller, doc{"projectId": project, "grant": wholeProject, "add": []string{service}}, 409)

	dir := t.TempDir()
	t.Setenv("FLEET_GATEWAY_DIR", dir)
	readback := func(allowed bool, people []string) {
		t.Helper()
		var grants contract.AccessGrantsReply
		e.opInto(t, "access_grants", doc{"projectId": project}, owner, &grants)
		index := slices.IndexFunc(grants.Grants, func(g contract.AccessGrantRead) bool { return g.Id == id })
		if index < 0 || !slices.Equal(grants.Grants[index].People, people) || grants.Grants[index].Level != "read" {
			t.Fatalf("owner readback: %+v", grants.Grants)
		}
		if err := writeSnapshot(e.ctx, e.app, "audience-fixture", ""); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(filepath.Join(dir, "snapshot.json"))
		if err != nil {
			t.Fatal(err)
		}
		var snap contract.GatewaySnapshot
		if err := json.Unmarshal(body, &snap); err != nil {
			t.Fatal(err)
		}
		index = slices.IndexFunc(snap.Tokens, func(token contract.GatewayRunToken) bool { return token.Sha256 == serviceToken })
		if index < 0 || slices.Contains(snap.Tokens[index].Connections, connection) != allowed {
			t.Fatalf("gateway snapshot access for the service identity does not match its audience")
		}
	}
	readback(false, original)
	for range 2 {
		view := hub(caller, args, 200).(contract.AccessGrantView)
		if !slices.Equal(view.People, []string{service}) || len(view.Effective)+len(view.Groups) != 0 ||
			view.AskedBy != "" || view.Reason != "" || view.QuestionId != nil {
			t.Fatalf("Hub exposed unexpected audience data: %+v", view)
		}
	}
	readback(true, append(slices.Clone(original), service))
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='people'
		AND actor='agent-connection:owner-audience/ms_audience' AND on_behalf_of=$2`, "access-grant:"+id, testOwnerEmail).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected one attributed change after replay, got %d: %v", count, err)
	}
	removed := hub(caller, doc{"projectId": project, "grant": id, "remove": []string{service}}, 200).(contract.AccessGrantView)
	if len(removed.People) != 0 {
		t.Fatalf("Hub readback after removing a service: %+v", removed)
	}
	readback(false, original)
	hub(caller, args, 200)
	// The existing direct API still lets the service remove its own assignment.
	serviceHeaders := maps.Clone(owner)
	serviceHeaders["X-Fleet-Person"] = "invented.access"
	op(accessGrantPeopleOp, doc{"grant": id, "remove": []string{service}}, serviceHeaders, 200)
	readback(false, original)
	op("agent_connection_disconnect", doc{"id": "owner-audience"}, owner, 200)
	hub(caller, args, 403)
	readback(false, original)

	// Age an approved and provisioned fixture grant without changing its ready state.
	lifecycleSQL(t, e, "UPDATE access_grant SET expires_at=now()-interval '1 hour' WHERE id=$1", foreign)
	readConnection := func(id string) string {
		var name string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT payload->>'connection' FROM access_grant WHERE id=$1 AND state='ready'", id).Scan(&name); err != nil {
			t.Fatal(err)
		}
		return name
	}
	valid, expired := readConnection(wholeProject), readConnection(foreign)
	asked := []string{connection, valid, expired}
	if err := e.app.store.Read(e.ctx, scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail)), func(q *Request) error {
		// The run can use the expired grant's project, so only the grant's expiry should refuse it.
		specs, err := mintSpecs(q, mintRun{ProjectID: new(closedProject), DirectedBy: new(testOwnerEmail)}, asked)
		if err != nil {
			return err
		}
		if slices.Contains(specs.names, expired) || !slices.Contains(specs.Refused, expired) {
			t.Errorf("run offered %v and refused %v, want the expired grant refused", specs.names, specs.Refused)
		}
		specs, err = mintSpecs(q, mintRun{ProjectID: new(project), DirectedBy: new(testOwnerEmail)}, asked)
		if err == nil && !slices.Equal(specs.names, asked[:2]) {
			t.Errorf("run offered %v, want current grants %v", specs.names, asked[:2])
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}

	const machine, holder = "invented-local-machine", "agents@trial.test"
	e.registerHost(t, machine)
	local := doc{"machine": machine, "harness": "codex"}
	holderHeaders := maps.Clone(owner)
	holderHeaders["X-Fleet-Person"] = holder
	var connected contract.LocalAgentConnectReply
	e.opInto(t, "local_agent_connect", local, holderHeaders, &connected)
	for _, name := range asked {
		if got, want := slices.Contains(connected.Connections, name), name != expired; got != want {
			t.Errorf("personal token offered %s: %t, want %t", name, got, want)
		}
	}
	addConnection := func(name string, people ...string) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return apiConnectionPut(q, apiConnection{ID: "connection:" + name, Name: name, Provider: "youtrack",
				Holder: testOwnerEmail, Intake: "all", Access: connAccess{People: people}})
		}); err != nil {
			t.Fatal(err)
		}
	}
	list := func(headers map[string]string, want ...string) contract.LocalAgent {
		t.Helper()
		var result contract.LocalAgentsReply
		e.opInto(t, "local_agents", doc{}, headers, &result)
		if len(result.Agents) != 1 || result.Agents[0].Name != machine+"-codex" {
			t.Fatalf("unexpected local agents: %+v", result.Agents)
		}
		agent := result.Agents[0]
		if !slices.Equal(agent.Missing, want) || (agent.State == contract.LocalAgentStateRefresh) != (len(want) > 0) {
			t.Errorf("viewer %s sees %s and missing %v, want %v", headers["X-Fleet-Person"], agent.State, agent.Missing, want)
		}
		return agent
	}
	addConnection("invented-viewer-only", testOwnerEmail)
	if agent := list(owner); deref(agent.OtherHolder) != holder {
		t.Errorf("viewer sees holder %q, want %q", deref(agent.OtherHolder), holder)
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/local_agent_connect", local, owner); code != 409 {
		t.Errorf("foreign refresh answered %d, want 409", code)
	}
	const shared = "invented-shared"
	addConnection(shared, testOwnerEmail, holder)
	list(owner, shared)
	if agent := list(holderHeaders, shared); agent.OtherHolder != nil {
		t.Error("holder cannot refresh their own token")
	}
	var refreshed contract.LocalAgentConnectReply
	e.opInto(t, "local_agent_connect", local, holderHeaders, &refreshed)
	if !slices.Contains(refreshed.Connections, shared) || slices.Contains(refreshed.Connections, expired) || isTrue(refreshed.NewToken) {
		t.Errorf("refresh reply contains %v, want readable current names and the same token", refreshed.Connections)
	}
	addConnection("invented-holder-only", holder)
	list(owner)
	list(holderHeaders, "invented-holder-only")
}

// countedTx counts the statements, and among them the reads of every subscription.
type countedTx struct {
	pgx.Tx
	statements, accounts int
}

func (c *countedTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	c.statements++
	return c.Tx.Exec(ctx, sql, args...)
}

func (c *countedTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.statements++
	return c.Tx.QueryRow(ctx, sql, args...)
}

func (c *countedTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.statements++
	if strings.HasPrefix(sql, "-- name: AccountRows ") {
		c.accounts++
	}
	return c.Tx.Query(ctx, sql, args...)
}

// A check that could not run gets one fresh retry, also after an earlier plain failure (T-FLT-1490) and when a later turn
// said nothing about it (T-FLT-1628). Then it waits, whatever the count of attempts (T-FLT-1474): only a finished repair
// admits a new check after the original deadline, tasks with the same missing item share it, and only a passing report settles.
func checkDeliveryRepairWake(t *testing.T, e *testCoordEnv) {
	t.Helper()
	const project, host, repo = "invented-proof-repair", "invented-repair-host", "taskqorg/fleet"
	const check, missing = "Read the probe", "page-zoom-runtime-unsupported"
	const installedVersion = "1.261227.1"
	call := func(op string, body doc, want int) map[string]any {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/ops/"+op, body, e.ownerHeaders())
		if code != want {
			t.Fatalf("%s: HTTP %d, want %d: %v", op, code, want, reply)
		}
		return reply
	}
	call("project_create", doc{"id": project, "requestId": project, "content": doc{
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented verification fixture"}},
		"settings": doc{"id": project, "name": "Invented verification fixture", "contextFiles": []string{"rules.md"},
			"repos":        []doc{{"id": "main", "remote": "git@github.com:" + repo + ".git", "defaultBranch": "main"}},
			"environments": []doc{{"hostId": host, "repo": "main", "checkoutPath": "/invented"}},
			"integration":  doc{"mode": "pr", "autoAccept": true}},
	}}, 200)
	secret := e.registerHost(t, host)
	pollHost := func(version string) {
		t.Helper()
		status, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Version: &version, Platform: contract.PlatformLinux, ProjectRoots: []string{project},
			Load: &contract.HostLoad{MemTotal: ptr(30e9), MemFree: ptr(15e9)},
			Capabilities: []string{"codex", string(contract.CapabilityStartAccessV1), string(contract.CapabilityCheckoutOriginV1),
				string(contract.CapabilityAgentSiteAccessV1), contract.ToolCapability("browser")},
		}, map[string]string{"Authorization": "Bearer " + secret})
		if status != 200 {
			t.Fatalf("host poll: %d %v", status, reply)
		}
	}
	pollHost(installedVersion)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		VALUES ('invented-repair-account','Invented','codex',$1,'all',$2)`, testOwnerEmail,
		jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": "invented-repair-login", "readiness": "ready"}}}))

	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, fn); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	task, sid, first, repair, unrelated := newID(), newID(), newID(), newID(), newID()
	author, written := newID(), newID()
	makeProof := func(number int64, stage string, when time.Time) deliveryMergedPR {
		return deliveryMergedPR{Number: number, Repo: repo, URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, number),
			Branch: "fleet/invented", HeadSHA: strings.Repeat("a", 40), MergeSHA: strings.Repeat("b", 40), ReleaseTarget: strings.Repeat("c", 40),
			Stage: stage, Delivered: stage == "installed", Release: "v" + installedVersion, ReleaseCovered: true,
			MergedAt: when.Add(-time.Minute).Format(time.RFC3339), DeliveredAt: when.Format(time.RFC3339),
			InstalledOn: []taskDeliveryHostProof{{Target: host, Version: installedVersion}}}
	}
	target := makeProof(156300, "installed", now.Add(-time.Minute))
	key := deliveryCheckKey(task, check, target)
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,wait_reason,directed_by,completion_requirements)
		VALUES($1,$2,'Invented installed change','waiting',$3,$4,$5)`,
		task, project, awaitingLiveCheckProof, testOwnerEmail, jsonBytes(doc{"liveCheck": check}))
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,wait_reason,directed_by)
		VALUES($1,$2,'Invented repair R1','waiting',$3,$4),
		($5,$2,'Invented ordinary prerequisite','waiting',$3,$4)`, repair, project, awaitingDeliveryProof, testOwnerEmail, unrelated)
	retain := func(q *Request, id string, proof deliveryMergedPR) error {
		row, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		return retainTaskDelivery(q, row, proof)
	}
	write(func(q *Request) error {
		for id, access := range map[string]string{author: "write", sid: "read"} { // the check ran unmarked beside the author (T-FLT-1693)
			if err := sessionPut(q, &agentSession{ID: id, ProjectID: project, TaskID: task, Access: access, Branch: ptr(access == "write"),
				DirectedBy: testOwnerEmail, AgentConfig: jsonBytes(doc{"id": "codex-researcher", "model": "gpt-6.2-sol"})}); err != nil {
				return err
			}
		}
		return retain(q, task, target)
	})
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,host_id,started_at,ended_at)
		VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6,$7::timestamptz-interval '2 hours',$7::timestamptz-interval '1 hour')`, written, task, author, project, testOwnerEmail, host, now)
	lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,project_id,at,value) VALUES($1,'invented',$2,'publish_draft',$3,$4,$5)", newID(), "publishing:"+repo, project, now.Add(-time.Hour),
		jsonBytes(doc{"host": "github.com", "repo": repo, "number": target.Number, "branch": target.Branch, "headSha": target.HeadSHA, "sourceExecutionId": written}))
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,host_id,started_at)
		VALUES($1,'agent_run','running','confirmed',$2,$3,$4,$5,$6,$7)`, first, task, sid, project, testOwnerEmail, host, now)
	write(func(q *Request) error {
		return q.db().TaskDeliveryVerificationAdmit(q.ctx(), db.TaskDeliveryVerificationAdmitParams{
			VerificationKey: key, TaskID: task, ProjectID: ptr(project), ExecutionID: first, Deadline: now.Add(deliveryCheckWindow), Attempt: 1,
		})
	})
	finish := func(id, outcome, summary string, gap *contract.LiveCheckGap) {
		t.Helper()
		check := &key
		if outcome == "failed" && gap == nil {
			check = nil // a plain failure names no check
		}
		write(func(q *Request) error {
			q.agent = "execution:" + id
			report, err := workerDone(q, &contract.WorkerDoneRequest{ExecutionId: id, Outcome: jsonBytes(outcome),
				Summary: jsonBytes(summary), LiveCheck: check, LiveCheckGap: gap})
			if err != nil || report.Action != "accepted" {
				return fmt.Errorf("worker_done %s: %s, %w", id, deref(report.Reason), err)
			}
			if _, err = executionTransition(q, id, executionEvent{To: "succeeded", Observation: "confirmed"}); err != nil {
				return err
			}
			return wakeTask(q, task)
		})
	}
	wake := func(id string, at time.Time) {
		t.Helper()
		write(func(q *Request) error {
			w, err := q.db().TaskWakeGet(q.ctx(), id)
			if err != nil {
				return err
			}
			if err := applyTaskWake(q, at, &kitClaim{Key: id, Guard: []any{w.Revision}}); err != nil {
				return fmt.Errorf("wake %s at %s (due %s, %s): %w", id, at, w.NextAttemptAt, deref(w.Disposition), err)
			}
			return nil
		})
	}
	attempts := func(want int) []db.TaskDeliveryVerification {
		t.Helper()
		rows, err := db.New(e.ownerStore.pool).TaskDeliveryVerificationAttempts(e.ctx, key)
		if err != nil || len(rows) != want {
			problem, _ := db.New(e.ownerStore.pool).ProblemOpenGet(e.ctx, taskRecoveryCause(task, "delivery"))
			t.Fatalf("verification attempts = %+v (%v), want %d. Recovery: %s", rows, err, want, problem.Text)
		}
		return rows
	}

	finish(first, "failed", "Invented wrong result", nil)
	if action, _ := call("task_get", doc{"taskId": task}, 200)["nextAction"].(map[string]any); action["owner"] != "session:"+author {
		t.Errorf("delivery awaiting proof does not name its publishing conversation: %v", action)
	}
	offerUndo := errors.New("undo offer")
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		q.person = &Person{Email: testOwnerEmail, Owner: true}
		if err := retainDeliveredResult(q, task, first, "Invented result confirmed in a separate conversation.", "fleet", jsonBytes(questionData{Delivery: &target}), nil); err != nil {
			return err
		}
		d, err := taskDetail(q, task)
		if err != nil || d.NextAction == nil || d.NextAction.Kind != contract.TaskNextActionKindAcceptance ||
			d.NextAction.Owner != "session:"+author || d.DeliveredResult == nil || deref(d.DeliveredResult.ExecutionId) != first {
			t.Errorf("merged result offered by a separate conversation: action %+v, result %+v (%v)", d.NextAction, d.DeliveredResult, err)
		}
		return offerUndo
	}); !errors.Is(err, offerUndo) {
		t.Fatal(err)
	}
	// decided reads what one decision after change does, and undoes both.
	decided := func(name, change string, args []any, query string, want string, then ...func(*Request) error) {
		t.Helper()
		undo := errors.New("undo")
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			for range 2 { // the second decision repeats nothing
				if _, err := q.tx.Exec(q.ctx(), change, args...); err != nil {
					return err
				}
				if _, _, err := decideTaskAction(q, time.Now(), db.TaskWake{SourceID: task}); err != nil {
					return err
				}
			}
			var got string
			if err := q.tx.QueryRow(q.ctx(), query, task).Scan(&got); err != nil || got != want {
				return fmt.Errorf("%s: got %q, want %q (%w)", name, got, want, err)
			}
			for _, f := range then {
				if err := f(q); err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
			}
			return undo
		}); !errors.Is(err, undo) {
			t.Fatal(err)
		}
	}
	const turns = `SELECT concat_ws(' ',count(*),max(s.payload->>'access'),bool_or(s.id='%s')) FROM execution e JOIN session s ON s.id=e.session_id
		WHERE e.task_id=$1 AND e.id NOT IN ('%s','%s')`
	repairs := fmt.Sprintf(turns, author, first, written)
	decided("archived author", "UPDATE session SET archived_at=now() WHERE id=$1", []any{author}, repairs, "1 write f")
	// The new conversation keeps the site target of the old one, except an operator target in a read-only one.
	sites := fmt.Sprintf(`SELECT concat_ws(' ',count(*),max(s.payload->>'access'),max(s.payload->>'siteTargetId')) FROM execution e JOIN session s ON s.id=e.session_id
		WHERE e.task_id=$1 AND e.id NOT IN ('%s','%s')`, first, written)
	for _, c := range []struct{ access, scope, want string }{
		{"read", "operator", "1 read"}, {"write", "operator", "1 write invented-site"}, {"read", "verify_read_only", "1 read invented-site"},
	} {
		decided(c.access+" conversation with "+c.scope+" site", `WITH archived AS (UPDATE session SET archived_at=now(),payload=payload||jsonb_build_object('access',$2::text,'branch',false,'siteTargetId','invented-site') WHERE id=$1)
			UPDATE definition_revision r SET content=jsonb_set(r.content::jsonb,'{settings,agentSiteAccess}',$3::jsonb)::text FROM definition d
			WHERE d.kind='project' AND d.id=$4 AND r.kind=d.kind AND r.id=d.id AND r.revision=d.head`,
			[]any{author, c.access, string(jsonBytes(doc{"mode": "web", "targets": []doc{{"id": "invented-site", "origin": "https://site.example.invalid", "scope": c.scope,
				"authKind": "none", "roles": []string{"worker"}, "probe": doc{"path": "/", "method": "GET", "expectedStatus": 200}}}})), project}, sites, c.want)
	}
	decided("archived author whose end is unproven", `WITH archived AS (UPDATE session SET archived_at=now() WHERE id=$1)
		UPDATE execution SET observation='unconfirmed' WHERE id=$2`, []any{author, written}, repairs, "0")
	decided("repair turn withdrawn before its start", "UPDATE execution SET state='cancelled',ended_at=now() WHERE task_id=$1 AND state='preparing'", []any{task}, repairs, "1 write t")
	// An armed watch keeps the task waiting. Its own plain failure ends the wait and goes to the author; one from before its last run does not.
	watch, watched := newID(), newID()
	for name, c := range map[string]struct{ fired, want string }{"watch failed": {"1 minute", author}, "watch has not run since the failure": {"-1 minute", ""}} {
		decided(name, `WITH armed AS (INSERT INTO trigger(id,session_id,project_id,revision,name,text,when_kind,daily_time,daily_zone,enabled,last_fire_at)
				SELECT $2,$3,$4,1,'Invented watch','Observe '||code||': PR #156300 after installation','daily','03:00','UTC',true,now()-$5::text::interval FROM task WHERE id=$1 ON CONFLICT DO NOTHING)
			INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,host_id,started_at,ended_at,data)
			VALUES($6,'agent_run','succeeded','confirmed',$1,$3,$4,$7,$8,now(),now(),jsonb_build_object('createdAt',(extract(epoch FROM now())*1000)::bigint,
				'launchTriggerId',$2::text,'report',jsonb_build_object('outcome','failed','summary','Invented rare event went wrong'))) ON CONFLICT DO NOTHING`,
			[]any{task, watch, author, project, c.fired, watched, testOwnerEmail, host},
			fmt.Sprintf("SELECT coalesce(string_agg(session_id,','),'') FROM execution WHERE task_id=$1 AND id NOT IN ('%s','%s','%s')", first, written, watched), c.want)
	}
	wake("task:"+task, time.Now().Add(time.Second))
	// The failure goes back to the conversation that published the change.
	var refused, session string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id,session_id FROM execution WHERE task_id=$1 AND id NOT IN ($2,$3)", task, first, written).Scan(&refused, &session); err != nil || session != author {
		t.Fatalf("the failed check went to conversation %q, want %s (%v)", session, author, err)
	}
	if err := e.app.dispatchPass(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	quiet := newID()
	turn := func(id, state string) {
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,host_id,started_at,ended_at)
			VALUES($1,'agent_run',$2::text::execution_state,'confirmed',$3,$4,$5,$6,$7,now(),CASE WHEN $2::text='succeeded' THEN now() END)`, id, state, task, sid, project, testOwnerEmail, host)
	}
	finish(refused, "failed", missing, ptr(contract.LiveCheckGapUnavailableEvidence))
	turn(quiet, "succeeded")
	// A check that lacks only a picture of the site is finished at once by a read-only run that names the site target. Later
	// work never continues in that run's conversation. Any other gap, also beside the picture, keeps the ordinary retry.
	lifecycleSQL(t, e, `INSERT INTO person(email,name,roles) VALUES ('limited@trial.test','Limited','{operator}') ON CONFLICT DO NOTHING`)
	lifecycleSQL(t, e, `INSERT INTO person_grant(email,object_kind,object_id) VALUES ('limited@trial.test','project',$1)`, project)
	const picture = "Pin and Unpin work on v1. The screenshot answered capture-denied.\nMissing capability: tool:project-browser-site-screenshot (invented site)"
	for _, c := range []struct {
		name, summary string
		capture       bool
		director      string
		want          string
	}{
		{"only the picture is missing", picture, true, testOwnerEmail, "read f invented-site " + author + " t"},
		{"another gap beside the picture", picture + "\nMissing capability: " + missing, true, testOwnerEmail, ""},
		{"no permission to take a picture", picture, false, testOwnerEmail, ""},
		{"a director who may take none", picture, true, "limited@trial.test", ""},
	} {
		decided(c.name, `WITH said AS (UPDATE execution SET data=jsonb_set(data,'{report,summary}',to_jsonb($2::text)) WHERE id=$1),
			led AS (UPDATE task SET directed_by=$5 WHERE id=(SELECT task_id FROM execution WHERE id=$1))
			UPDATE definition_revision r SET content=jsonb_set(jsonb_set(r.content::jsonb,'{settings,execution}','{"tools":["browser"]}'),'{settings,agentSiteAccess}',$3::jsonb)::text FROM definition d
			WHERE d.kind='project' AND d.id=$4 AND r.kind=d.kind AND r.id=d.id AND r.revision=d.head`,
			[]any{refused, c.summary, string(jsonBytes(doc{"mode": "web", "screenshots": doc{"targetId": "invented-site", "capture": c.capture, "storage": "task", "read": "project"},
				"targets": []doc{{"id": "invented-site", "origin": "https://site.example.invalid", "scope": "verify_read_only", "explicitSessionOnly": true,
					"authKind": "none", "roles": []string{"worker"}, "probe": doc{"path": "/", "method": "GET", "expectedStatus": 200}}}})), project, c.director},
			fmt.Sprintf(`SELECT coalesce(string_agg(concat_ws(' ',s.payload->>'access',(s.payload->>'branch')::boolean,s.payload->>'siteTargetId',s.payload->'deliveryCheck'->>'source',
				m.text LIKE '%%take from run %s%%Pin and Unpin work on v1.%%'),','),'') FROM execution e JOIN session s ON s.id=e.session_id JOIN message m ON m.execution_id=e.id
				WHERE e.task_id=$1 AND e.id NOT IN ('%s','%s','%s','%s')`, refused, first, written, refused, quiet), c.want, func(q *Request) error {
				if c.want == "" {
					return nil
				}
				var id string
				if err := q.tx.QueryRow(q.ctx(), "SELECT id FROM execution WHERE task_id=$1 AND id NOT IN ($2,$3,$4,$5)", task, first, written, refused, quiet).Scan(&id); err != nil {
					return err
				}
				row, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				run, err := getExecution(q, id)
				if err != nil {
					return err
				}
				if refusal, err := deliveryCheckWriteRefusal(q, id, key, "Seen."); err != nil || refusal != "" {
					return fmt.Errorf("its result is refused: %q (%w)", refusal, err)
				}
				run.State, run.Observation = "succeeded", "confirmed"
				for _, run.Report = range []*contract.WorkerReport{nil, {Outcome: "succeeded"}, {Outcome: "failed"}} {
					if s, err := checkTaskContinuationSession(q, row, &run, false, false); err != nil || s.ID != author {
						return fmt.Errorf("after the report %+v later work continues in %+v, want conversation %s (%w)", run.Report, s, author, err)
					}
				}
				return nil
			})
	}
	wake("task:"+task, time.Now().Add(time.Second))
	attempts(1)
	wake("task:"+task, time.Now().Add(6*time.Minute))
	retried := attempts(2)[1].ExecutionID
	if err := e.app.dispatchPass(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	decided("retry crashed without a report", "UPDATE execution SET state='failed',ended_at=now() WHERE id=$1", []any{retried},
		"SELECT coalesce(max(data->>'refusedRun'),'') FROM problem WHERE state='open' AND data->>'taskId'=$1", refused)
	finish(retried, "failed", missing, ptr(contract.LiveCheckGapUnavailableEvidence))
	wake("task:"+task, time.Now().Add(time.Hour))
	attempts(2)
	problem := call("problem_get", doc{"cause": taskRecoveryCause(task, "delivery")}, 200)
	var read contract.ProblemGetReply
	if err := json.Unmarshal(jsonBytes(problem), &read); err != nil || read.Recovery == nil ||
		!slices.ContainsFunc(read.Recovery.Actions, func(a contract.ProblemRecoveryAction) bool {
			return a.Action == "retry" && a.Status == "needs_repair" && strings.Contains(deref(a.Reason), missing)
		}) {
		t.Fatalf("retry eligibility did not name the missing capability: %v (%v)", problem, err)
	}
	call("problem_recover", doc{"id": read.Problem.Id, "action": "retry", "reason": "Invented recovery request"}, 409)
	if action, _ := call("task_get", doc{"taskId": task}, 200)["nextAction"].(map[string]any); action["owner"] != "session:"+author {
		t.Fatalf("the task does not name the responsible conversation: %v", action)
	}
	var stored string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT concat_ws('|',data->>'missingItem',data->>'refusedRun',data->>'remover',data->>'resumes') FROM problem WHERE id=$1", read.Problem.Id).Scan(&stored); err != nil ||
		!strings.HasPrefix(stored, missing+"|"+retried+"|Problems duty|The check starts again when") {
		t.Fatalf("the Problem does not say what is missing: %q (%v)", stored, err)
	}
	// Where Fleet sees no installation, the merge is the last stage. The blocked check keeps that task from failing too (T-LA-6).
	undo := errors.New("undo")
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		merged := target
		merged.Stage = "merged"
		mergedKey := deliveryCheckKey(task, check, merged)
		for _, change := range []string{
			`UPDATE task_delivery_result SET verification_key=$2,proof=jsonb_set(proof,'{stage}','"merged"') WHERE task_id=$1`,
			`UPDATE task_delivery_verification SET verification_key=$2 WHERE task_id=$1`,
			`UPDATE execution SET data=jsonb_set(data,'{report,liveCheck}',to_jsonb($2::text)) WHERE task_id=$1 AND data->'report'->>'liveCheckGap' IS NOT NULL`,
		} {
			if err := exec(q, change, task, mergedKey); err != nil {
				return err
			}
		}
		for _, admitted := range []bool{true, false} { // the report counts also from a run that Fleet did not start as a check
			var refusal *HTTPError
			if _, err := taskTransition(q, task, "recovery_fail", "Invented reason"); !errors.As(err, &refusal) || refusal.Code != 409 || !strings.Contains(refusal.Msg, missing) {
				return fmt.Errorf("a merged change with a blocked check failed (admitted %t): %w", admitted, err)
			}
			if err := exec(q, "DELETE FROM task_delivery_verification WHERE task_id=$1", task); err != nil {
				return err
			}
		}
		return undo
	}); !errors.Is(err, undo) {
		t.Fatal(err)
	}
	completion := now.Add(3 * time.Hour)
	publication := now.Add(-30 * time.Second)
	call("task_dependency_set", doc{"taskId": task, "dependsOn": unrelated, "action": "add"}, 200)
	write(func(q *Request) error {
		if err := retain(q, unrelated, makeProof(156302, "installed", now.Add(time.Minute))); err != nil {
			return err
		}
		return acceptTaskResult(q, unrelated, testOwnerEmail, nil, acceptanceBasis{policy: "invented fixture"})
	})
	wake("blocker:"+unrelated, completion.Add(-2*time.Minute))
	wake("task:"+task, completion.Add(-time.Minute))
	attempts(2)

	cancelled := call("task_create", doc{"projectId": project, "title": "Invented cancelled repair",
		"blocksTaskId": task, "deliveryRepair": true, "held": true}, 200)["id"].(string)
	write(func(q *Request) error {
		if err := q.db().ProblemQuietWake(q.ctx(), []string{read.Problem.Id}); err != nil {
			return err
		}
		return cancelTask(q, cancelled, "")
	})
	wake("blocker:"+cancelled, completion.Add(-time.Minute))
	wake("task:"+task, completion.Add(-time.Minute))
	attempts(2)
	failed, err := db.New(e.ownerStore.pool).ProblemGet(e.ctx, read.Problem.Id)
	if err != nil || deref(failed.WakeReason) != "changed" || !strings.Contains(failed.Text, "cancelled") {
		t.Fatalf("the original delivery Problem was not woken on repair cancellation: %+v (%v)", failed, err)
	}

	call("task_dependency_set", doc{"taskId": task, "dependsOn": cancelled, "action": "remove"}, 200)
	twin := newID() // another task already waits for the repair of the same item
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state) VALUES($1,$2,'Invented twin','waiting')`, twin, project)
	lifecycleSQL(t, e, `INSERT INTO task_delivery_check_breaker(task_id,project_id,signature,verification_key,execution_id,repair_task_id)
		SELECT $1,project_id,signature,'invented',execution_id,$3 FROM task_delivery_check_breaker WHERE task_id=$2`, twin, task, repair)
	wake("task:"+task, completion.Add(-time.Minute))
	var shared bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS(SELECT 1 FROM task_dependency WHERE task_id=$1 AND depends_on_task_id=$2)`, task, repair).Scan(&shared); err != nil || !shared {
		t.Fatalf("the task does not share the open repair (%v)", err)
	}
	write(func(q *Request) error {
		return retain(q, repair, makeProof(156301, "merged", publication))
	})
	write(func(q *Request) error {
		_, _, err := decideTaskAction(q, completion, db.TaskWake{SourceID: task})
		return err
	})
	attempts(2)
	write(func(q *Request) error {
		if err := retain(q, repair, makeProof(156301, "installed", publication)); err != nil {
			return err
		}
		return acceptTaskResult(q, repair, testOwnerEmail, nil, acceptanceBasis{policy: "invented fixture"})
	})
	// Only this task's answered engineering decisions reach the check, and none older than its current requirement.
	foreign := unrelated
	for i, d := range []struct{ task, state, blocker, answer string }{
		{task, "answered", "technical", "stale-decision"},
		{task, "answered", "technical", "current-decision ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{task, "answered", "access", "access-decision"},
		{task, "withdrawn", "technical", "withdrawn-decision"},
		{foreign, "answered", "technical", "foreign-decision"},
	} {
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,execution_id,text,asked_by,answer,answered_at,state,data,code)
			VALUES($1,'operator_decision',$2,$3,$4,'Invented blocker','execution:'||$4,$5,$6,$7,$8,$9)`,
			newID(), project, d.task, first, d.answer, now.Add(time.Duration(i)*time.Second), d.state,
			jsonBytes(doc{"blocker": d.blocker}), fmt.Sprintf("Q-INVENTED-%d", i))
	}
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,value,actor,project_id,at) VALUES($1,'task:'||$2,'edited','["liveCheck"]',$3,$4,$5)`,
		newID(), task, testOwnerEmail, project, now.Add(500*time.Millisecond))
	// The repair ended while the retry ran: its report is later, its start is not.
	lifecycleSQL(t, e, "UPDATE execution SET data=jsonb_set(data,'{report,at}',to_jsonb($2::bigint)) WHERE id=$1", retried, now.Add(time.Hour).UnixMilli())
	wake("blocker:"+repair, completion)
	scheduled, err := db.New(e.ownerStore.pool).TaskWakeGet(e.ctx, "task:"+task)
	if err != nil || !scheduled.NextAttemptAt.After(completion) || scheduled.NextAttemptAt.After(completion.Add(30*time.Second)) {
		t.Fatalf("repair completion did not stagger the dependent wake: %+v, %v", scheduled, err)
	}
	pollHost("1.261227.0")
	wake("task:"+task, scheduled.NextAttemptAt)
	attempts(2)
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(data->>'resumes','') FROM problem WHERE id=$1", read.Problem.Id).Scan(&stored); err != nil || !strings.Contains(stored, "when an eligible host can run it") {
		t.Fatalf("without an eligible host the Problem does not say what resumes the task: %q (%v)", stored, err)
	}
	pollHost(installedVersion)
	eligibleAt := scheduled.NextAttemptAt.Add(time.Hour)
	wake("task:"+task, eligibleAt)
	second := attempts(3)[2]
	if second.ExecutionID == first || !second.Deadline.Equal(eligibleAt.Add(deliveryCheckWindow)) {
		t.Fatalf("corrected check lacks a fresh window: %+v", second)
	}
	if err := e.app.dispatchPass(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	var placed *string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT host_id FROM execution WHERE id=$1", second.ExecutionID).Scan(&placed); err != nil || deref(placed) != host {
		t.Fatalf("corrected execution host %q, want %q (%v)", deref(placed), host, err)
	}
	var input string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT string_agg(text,'') FROM message WHERE execution_id=$1", second.ExecutionID).Scan(&input); err != nil ||
		!strings.Contains(input, "answer: current-decision [redacted]") || !strings.Contains(input, key) {
		t.Fatalf("corrected check lacks the current decision: %q (%v)", input, err)
	}
	for _, left := range []string{"stale-decision", "access-decision", "withdrawn-decision", "foreign-decision", "ghp_"} {
		if strings.Contains(input, left) {
			t.Fatalf("corrected check received %s: %q", left, input)
		}
	}
	finish(second.ExecutionID, "succeeded", "Invented probe readback succeeded", nil)
	wake("task:"+task, eligibleAt.Add(time.Minute))
	attempts(3)
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT concat_ws(': ',state::text,CASE WHEN state<>'completed' THEN wait_reason END,(SELECT string_agg(text,'; ') FROM problem WHERE state='open' AND data->>'taskId'=task.id)) FROM task WHERE id=$1", task).Scan(&state); err != nil || state != "completed" {
		t.Fatalf("successful corrected check did not settle the task: %q (%v)", state, err)
	}
}
