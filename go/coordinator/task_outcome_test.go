package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func TestTaskOutcome(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		state                   db.TaskState
		delivery                string
		accepted, verified, ask bool
		gap                     string
		active                  int64
		wantState, wantProof    string
	}{
		{name: "working", state: "in_progress", delivery: "not_delivered", active: 1, wantState: "moving", wantProof: "not_yet_proven"},
		{name: "dependency", state: "waiting", delivery: "not_delivered", wantState: "moving", wantProof: "not_yet_proven"},
		{name: "human question", state: "waiting", delivery: "not_delivered", ask: true, wantState: "waiting_for_you", wantProof: "not_yet_proven"},
		{name: "paused with active run", state: "paused", delivery: "not_delivered", active: 1, wantState: "waiting_for_you", wantProof: "not_yet_proven"},
		{name: "failed without change", state: "failed", delivery: "not_delivered", wantState: "lost", wantProof: "not_yet_proven"},
		{name: "merged before failure", state: "failed", delivery: "merged", wantState: "delivered", wantProof: "not_yet_proven"},
		{name: "accepted without forge", state: "completed", delivery: "not_delivered", accepted: true, wantState: "delivered", wantProof: "proven"},
		{name: "installed with gap", state: "completed", delivery: "installed", accepted: true, gap: "fixture missing", wantState: "delivered", wantProof: "cannot_be_proven"},
		{name: "later check pays debt", state: "completed", delivery: "installed", accepted: true, gap: "fixture missing", verified: true, wantState: "delivered", wantProof: "proven"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := taskOutcome(tc.state, tc.delivery, tc.accepted, tc.verified, tc.ask, tc.gap, tc.active)
			if got.State != tc.wantState || got.Proof != tc.wantProof || got.ActiveRuns != tc.active || got.Delivery != tc.delivery {
				t.Fatalf("unexpected outcome facts: %+v", got)
			}
			if (got.ProofReason != nil) != (tc.wantProof == "cannot_be_proven") ||
				got.ProofReason != nil && *got.ProofReason != tc.gap {
				t.Fatalf("unexpected proof reason: %q", deref(got.ProofReason))
			}
		})
	}
}

func TestHistoricalDeliveryTransition(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Invented historical delivery"}, e.ownerHeaders(), &task)
	pr := installedRecoveryTestPR("invented-session", time.Now().UTC().Truncate(time.Second).Add(-time.Hour))
	lifecycleSQL(t, e, `UPDATE task SET state='failed',result_destination=$2 WHERE id=$1`, task.Id, pr.URL)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		row, err := taskLoad(q, task.Id)
		if err != nil {
			return err
		}
		if err := q.db().DeliveryReleasePut(q.ctx(), db.DeliveryReleasePutParams{
			ID: pr.Release, ProjectID: project, Tag: pr.Release,
			Payload: jsonBytes(contract.DeliveryRelease{Tag: pr.Release, Target: pr.ReleaseTarget,
				Installed: map[string]string{"coordinator": pr.DeliveredAt}}),
		}); err != nil {
			return err
		}
		return retainTaskDelivery(q, row, pr)
	}); err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &task)
	if task.State != "failed" || task.OutcomeFacts.State != "delivered" {
		t.Fatalf("retaining proof changed the lifecycle or lost delivery: %+v", task.OutcomeFacts)
	}
	if status, reply := e.callJSON(t, "POST", "/api/ops/problem_recover", doc{
		"id": deref(task.Code), "action": "complete_with_gap", "reason": "Invented recent failure.",
	}, e.ownerHeaders()); status != 409 {
		t.Fatalf("a newer failure should use current recovery, got %d %v", status, reply)
	}
	lifecycleSQL(t, e, `UPDATE task SET state_at=$2 WHERE id=$1`, task.Id, historicalDeliverySnapshot.Add(-time.Second))
	var result contract.ProblemRecoverReply
	e.opInto(t, "problem_recover", doc{
		"id": deref(task.Code), "action": "complete_with_gap", "reason": "Invented historical observations are unavailable.",
	}, e.ownerHeaders(), &result)
	e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &task)
	if task.State != "completed" || task.OutcomeFacts.Proof != "cannot_be_proven" || task.OutcomeFacts.ProofReason == nil {
		t.Fatalf("gap was not recorded: %+v", task.OutcomeFacts)
	}
	key := taskDeliveryCheckKey(db.Task{ID: task.Id}, historicalDeliveryCriterion, pr)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,project_id,ended_at,data)
		VALUES($1,'agent_run','succeeded','confirmed',$2,$3,now(),jsonb_build_object('report',
		jsonb_build_object('outcome','succeeded','liveCheck',$4::text)))`, newID(), task.Id, project, key)
	var verified contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &verified)
	if verified.OutcomeFacts.Proof != "proven" || verified.OutcomeFacts.ProofReason != nil {
		t.Fatalf("matching later evidence did not pay the debt: %+v", verified.OutcomeFacts)
	}
}

func TestTaskStopRequiresMatchingPauseScope(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	const operator = "member@trial.test"
	lifecycleSQL(t, e, "INSERT INTO person_grant (email, object_kind, object_id) VALUES ($1, 'project', $2)", operator, project)
	scoped := e.ownerHeaders()
	scoped["X-Fleet-Person"] = operator
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Invented paused task"}, scoped, &task)
	lifecycleSQL(t, e, `INSERT INTO execution (id, kind, state, observation, task_id, project_id)
		VALUES ($1, 'agent_run', 'running', 'confirmed', $2, $3),
		       ($4, 'host_job', 'running', 'confirmed', $2, NULL)`, newID(), task.Id, project, newID())
	e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "pause"}, scoped, &task)
	if task.State != "paused" || task.OutcomeFacts == nil || task.OutcomeFacts.ActiveRuns != 2 || len(task.Executions) != 1 {
		t.Fatalf("scope should expose the stop count for both runs and the detail of one: %s %+v %+v", task.State, task.OutcomeFacts, task.Executions)
	}
	status, reply := e.callJSON(t, "POST", "/api/ops/task_update", doc{
		"taskId": task.Id, "action": "cancel", "expectedPausedRuns": 1,
	}, scoped)
	if status != 409 {
		t.Fatalf("stale confirmation should be rejected, got %d %v", status, reply)
	}
	e.opInto(t, "task_get", doc{"taskId": task.Id}, scoped, &task)
	if task.State != "paused" || task.OutcomeFacts.ActiveRuns != 2 {
		t.Fatalf("stale confirmation changed task or work: %s %+v", task.State, task.OutcomeFacts)
	}
	e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "cancel", "expectedPausedRuns": 2}, scoped, &task)
	if task.State != "cancelled" || len(task.Executions) != 1 {
		t.Fatalf("Stop should cancel the task and retain visible work: %s, %d executions", task.State, len(task.Executions))
	}
}

func TestHistoricalDeliveryTransitionFromSession(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Invented session-linked delivery"}, e.ownerHeaders(), &task)
	sessionID := newID()
	merged := historicalDeliverySnapshot.Truncate(time.Second).Add(-time.Hour)
	pr := installedRecoveryTestPR(sessionID, merged)
	pr.Number = 4321834
	pr.URL = "https://github.com/taskqorg/fleet/pull/4321834"
	lifecycleSQL(t, e, `UPDATE task SET state='failed', created_at=$2 WHERE id=$1`, task.Id, merged.Add(-time.Hour))
	lifecycleSQL(t, e, `UPDATE task SET state_at=$2 WHERE id=$1`, task.Id, historicalDeliverySnapshot.Add(-time.Second))
	lifecycleSQL(t, e, "INSERT INTO session(id,project_id) VALUES($1,$2)", sessionID, project)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,ended_at)
		VALUES($1,'agent_run','failed','confirmed',$2,$3,$4,$5)`, newID(), task.Id, sessionID, project, merged.Add(-time.Minute))
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := q.db().DeliveryPrPut(q.ctx(), db.DeliveryPrPutParams{
			ID: "delivery-pr:4321834", ProjectID: project, Number: pr.Number,
			Payload: jsonBytes(contract.DeliveryPr{Number: pr.Number, MergeSha: pr.MergeSHA, Merged: pr.MergedAt, Url: pr.URL, Release: &pr.Release}),
		}); err != nil {
			return err
		}
		return q.db().DeliveryReleasePut(q.ctx(), db.DeliveryReleasePutParams{
			ID: pr.Release, ProjectID: project, Tag: pr.Release,
			Payload: jsonBytes(contract.DeliveryRelease{Tag: pr.Release, Target: pr.ReleaseTarget,
				Installed: map[string]string{"coordinator": pr.DeliveredAt}}),
		})
	}); err != nil {
		t.Fatal(err)
	}
	pull := ghPull{Number: pr.Number, MergedAt: &pr.MergedAt, MergeSHA: pr.MergeSHA, URL: pr.URL}
	pull.Head.Ref, pull.Head.SHA, pull.Base.Ref, pull.Base.Repo.FullName = pr.Branch, pr.HeadSHA, "main", githubPublicRepo
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/taskqorg/fleet/pulls/4321834" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(jsonBytes(pull))
	}))
	t.Cleanup(forge.Close)
	previous := githubPublicBase.Swap(&forge.URL)
	t.Cleanup(func() { githubPublicBase.Store(previous) })

	input := doc{"id": deref(task.Code), "action": "complete_with_gap", "reason": "Invented historic check was unavailable."}
	if status, reply := e.callJSON(t, "POST", "/api/ops/problem_recover", input, e.ownerHeaders()); status != 409 {
		t.Fatalf("missing proof should be refused, got %d %v", status, reply)
	}
	input["prUrl"] = pr.URL
	var recovered contract.ProblemRecoverReply
	e.opInto(t, "problem_recover", input, e.ownerHeaders(), &recovered)
	e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &task)
	if task.State != "completed" || task.OutcomeFacts.Delivery != "installed" || task.OutcomeFacts.Proof != "cannot_be_proven" {
		t.Fatalf("session-linked delivery was not recovered: %s %+v", task.State, task.OutcomeFacts)
	}
}

func TestLateDeliveryObservedAfterFailedHelpers(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	merged := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	session, primary, helper, decision := newID(), newID(), newID(), newID()
	pr := installedRecoveryTestPR(session, merged)
	pr.Delivered, pr.Stage = false, "installing"
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Invented delivery with helper"}, e.ownerHeaders(), &task)
	lifecycleSQL(t, e, `UPDATE task SET state='failed', created_at=$2, result_destination=$3 WHERE id=$1`, task.Id, merged.Add(-time.Hour), pr.URL)
	lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id) VALUES($1,$2,$3)`, session, task.Id, project)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,session_id,problem,ended_at)
		VALUES($1,'agent_run','failed','confirmed',$2,$3,$4,'request failed',$5)`, primary, project, task.Id, session, merged.Add(-time.Second))
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,parent_execution_id,problem,ended_at,data)
		VALUES($1,'agent_run','failed','confirmed',$2,$3,'cleanup failed',$4,'{"lateDeliveryDiagnostic":true}')`,
		helper, project, primary, merged.Add(time.Second))
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,execution_id,state,asked_by,text,data)
		VALUES($1,'operator_decision',$2,$3,$4,'open','fleet','Invented late triage','{"taskFailureTriage":{}}')`, decision, project, task.Id, helper)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return observeTaskDeliveries(q, map[string]*deliveryRepo{githubPublicRepo: {projects: []string{project}, delivered: []deliveryMergedPR{pr}}})
	}); err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &task)
	if task.State != "failed" || task.OutcomeFacts.State != "delivered" || task.OutcomeFacts.Delivery != "merged" {
		t.Fatalf("merge before rollout was not retained: %s %+v", task.State, task.OutcomeFacts)
	}
	if len(task.Executions) != 2 || slices.ContainsFunc(task.Executions, func(r contract.ExecutionRow) bool {
		return r.Id == primary && isTrue(r.LateDeliveryFailure)
	}) || !slices.ContainsFunc(task.Executions, func(r contract.ExecutionRow) bool {
		if r.Id != helper || r.State != "failed" || !isTrue(r.LateDeliveryFailure) || r.Failure == nil {
			return false
		}
		path, ok := strings.CutPrefix(deref(r.Failure.BugsinkUrl), bugsinkURL()+"/issues/event/")
		issue := strings.TrimSuffix(path, "/")
		return ok && bugsinkIssueID.MatchString(issue) && strings.ReplaceAll(issue, "-", "") == lateDeliveryEventID(helper)
	}) {
		t.Fatalf("incorrect execution records: %+v", task.Executions)
	}
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		_, err := q.db().ExecutionWatchState(q.ctx(), db.ExecutionWatchStateParams{ID: helper})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("late helper emitted execution watch signal: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(task.Questions, func(q contract.QuestionRow) bool { return q.Id == decision && q.State == "withdrawn" }) {
		t.Fatalf("late helper triage was not withdrawn: %+v", task.Questions)
	}
}
