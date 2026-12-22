package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

func runLifecycleWake(t *testing.T, e *testCoordEnv, id string, now time.Time) {
	t.Helper()
	k := newWorkKit(e.app, func() time.Time { return now }, 1)
	var found *kitClaim
	if err := k.read(e.ctx, func(q *Request) error {
		claims, err := taskWakesDue(q, now, 100)
		for _, claim := range claims {
			if claim.Key == id {
				found = claim
				break
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if found == nil {
		t.Fatalf("missing due wake %s", id)
	}
	if err := k.runOne(e.ctx, taskWakeQueue, found); err != nil {
		t.Fatal(err)
	}
}

func lifecycleSQL(t *testing.T, e *testCoordEnv, sql string, args ...any) {
	t.Helper()
	if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}

func lifecycleTask(t *testing.T, e *testCoordEnv, taskID, sid, run, state string) {
	t.Helper()
	lifecycleSQL(t, e, "INSERT INTO task(id,title,state,directed_by) VALUES($1,$1,'in_progress',$2)", taskID, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO session(id,task_id,directed_by) VALUES($1,$2,$3)", sid, taskID, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,ended_at)
		VALUES($1,'agent_run',$2::execution_state,'confirmed',$3,$4,$5,now()-interval '2400.530 seconds',
		CASE WHEN $2::execution_state='succeeded' THEN now() ELSE NULL END)`, run, state, taskID, sid, testOwnerEmail)
}

func TestAcceptanceWaitsForProofOrPolicyCorrection(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name, requirements, destination, wait string
	}{
		{"missing delivery and live check", `{"liveCheck":"Verify the installed result","acceptance":"human"}`, "", awaitingDeliveryProof},
		{"missing PR delivery", "{}", "The reviewed pull request", awaitingDeliveryProof},
		{"invalid policy", `{"acceptance":true}`, "", awaitingAcceptancePolicy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, session, run, "succeeded")
			lifecycleSQL(t, e, `UPDATE task SET completion_requirements=$2,result_destination=$3 WHERE id=$1`,
				task, tc.requirements, tc.destination)
			lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run)
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				return wakeTask(q, task)
			}); err != nil {
				t.Fatal(err)
			}
			runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
			var detail contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &detail)
			if detail.State != "waiting" || deref(detail.WaitReason) != tc.wait || len(detail.Questions) != 0 {
				t.Fatalf("task = %s (%q), %d questions; want waiting (%q), zero questions",
					detail.State, deref(detail.WaitReason), len(detail.Questions), tc.wait)
			}
			code, body := e.callJSON(t, "POST", "/api/ops/task_request_acceptance", doc{"taskId": task}, e.ownerHeaders())
			if code != 409 || body["message"] != tc.wait {
				t.Fatalf("explicit offer returned %d %v; want 409 with %q", code, body, tc.wait)
			}
		})
	}
}

func TestTaskLifecycleRepairsStaleInProgress(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name, state, change, wantState, wantReason string
	}{
		{"abandoned", "failed", "observation='unconfirmed',problem='unknown:abandoned'", "waiting", "awaiting recovery"},
		{"reported incomplete", "succeeded", `data='{"report":{"outcome":"failed"}}'`, "waiting", "awaiting recovery"},
		{"awaiting result", "succeeded", `data='{"report":{"outcome":"succeeded"}}'`, "waiting", "awaiting result"},
		{"awaiting implementation", "succeeded", "project_id='fleet',profile_id='codex-designer'", "waiting", "awaiting implementation"},
		{"missing primary execution", "succeeded", "task_id=NULL", "waiting", "awaiting recovery"},
		{"active execution", "running", "", "in_progress", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskID, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, taskID, sid, run, tc.state)
			if tc.change != "" {
				lifecycleSQL(t, e, "UPDATE execution SET "+tc.change+" WHERE id=$1", run)
			}
			if tc.name == "abandoned" {
				// A known Problem and a previously settled wake must not hide the stale state.
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					task, err := taskLoad(q, taskID)
					if err != nil {
						return err
					}
					return taskRecoveryProblem(q, task, run, sid, "The last run was abandoned", "abandoned")
				}); err != nil {
					t.Fatal(err)
				}
				lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,disposition)
					VALUES('task:'||$1,'task',$1,$1,'result or decision offered')`, taskID)
			} else if tc.name == "missing primary execution" {
				lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,disposition)
					VALUES('task:'||$1,'task',$1,$1,'existing task lifecycle')`, taskID)
			}
			if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
				t.Fatal(err)
			}
			var gotState, gotReason string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state,coalesce(wait_reason,'') FROM task WHERE id=$1", taskID).Scan(&gotState, &gotReason); err != nil {
				t.Fatal(err)
			}
			if gotState != tc.wantState || gotReason != tc.wantReason {
				t.Fatalf("task = %q / %q, want %q / %q", gotState, gotReason, tc.wantState, tc.wantReason)
			}
			if tc.name == "missing primary execution" {
				runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
				problem := assertTaskRecoveryProblem(t, e, taskID, "missing_result", "no retained primary execution")
				if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
					t.Fatal(err)
				}
				var disposition string
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1", "task:"+taskID).Scan(&disposition); err != nil || disposition != "recovery problem" {
					t.Fatalf("repaired task wake = %q, %v, want a settled recovery Problem", disposition, err)
				}
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,profile_id,started_at,ended_at)
					VALUES($1,'agent_run','succeeded','confirmed',$2,$3,'fleet','codex-designer',now(),now())`, newID(), taskID, sid)
				// A restart can settle the wait reason before the audit finds the stale Problem.
				settleStartupTasks(e.ctx, e.app)
				if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
					t.Fatal(err)
				}
				runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
				var problemState, newReason string
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.state,t.wait_reason FROM problem p JOIN task t ON t.id=$2 WHERE p.id=$1`, problem, taskID).Scan(&problemState, &newReason)
				if err != nil || problemState != "closed" || newReason != awaitingImplementation {
					t.Fatalf("after design result: Problem = %q, task wait = %q, err = %v", problemState, newReason, err)
				}
			}
		})
	}
}

const siteAgentsTestActor = "site-agents"

func siteAgentsTestHeaders(t *testing.T, e *testCoordEnv) map[string]string {
	t.Helper()
	const machine = siteAgentsTestActor
	const client = "invented-agent-client-id"
	raw, err := os.ReadFile(e.app.peopleFile)
	if err != nil {
		t.Fatal(err)
	}
	roster := agentView[[]doc](json.RawMessage(raw))
	roster = append(roster,
		doc{"email": machine, "accessCommonName": client, "roles": []string{"operator"}, "grants": []doc{{"kind": "*", "id": "*"}}},
		doc{"email": "legacy-credential@trial.test", "accessCommonName": "invented-legacy-client-id", "roles": []string{"operator"}, "grants": []doc{{"kind": "*", "id": "*"}}},
	)
	if err := os.WriteFile(e.app.peopleFile, jsonBytes(roster), 0600); err != nil {
		t.Fatal(err)
	}
	machineHeaders := e.ownerHeaders()
	machineHeaders["X-Fleet-Person"] = client
	return machineHeaders
}

func TestHumanOnlyQuestionAnswerAuthority(t *testing.T) {
	e := openTestCoordinator(t, false)
	machineHeaders := siteAgentsTestHeaders(t, e)
	const refusal = "The asking execution cannot answer its own question"
	for _, tc := range []struct{ ingress, kind, answer string }{
		{"question_answer", "operator_decision", "Use the existing target"},
		{"questions_answer", "operator_decision", "Use the existing target"},
		{"reply", "agent_question", "Use the existing target"},
		{"question_answer", "acceptance", "accepted"},
	} {
		t.Run(tc.ingress+"/"+tc.kind, func(t *testing.T) {
			taskID, sid, run, qid := newID(), newID(), newID(), newID()
			lifecycleTask(t, e, taskID, sid, run, "succeeded")
			if tc.kind == "acceptance" {
				lifecycleSQL(t, e, "UPDATE task SET state='waiting',wait_reason='awaiting result' WHERE id=$1", taskID)
			}
			ask := func(id string) {
				t.Helper()
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					_, err := askQuestionAs(q, questionAsk{ID: id, Kind: tc.kind, Text: "Fixture question", TaskID: taskID,
						SessionID: &sid, ExecutionID: &run, AskedBy: ptr("execution:" + run), Data: jsonBytes(doc{"humanOnly": true})})
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			observed := func() string {
				t.Helper()
				var snapshot, state string
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT task.state, jsonb_build_array(to_jsonb(question), to_jsonb(task),
					(SELECT jsonb_agg(audit_log ORDER BY seq) FROM audit_log WHERE target IN ('task:' || $2, 'question:' || $1)),
					(SELECT jsonb_agg(task_wake ORDER BY id) FROM task_wake WHERE id IN ('task:' || $2, 'reply:' || $1)))::text
					FROM question, task WHERE question.id=$1 AND task.id=$2`, qid, taskID).Scan(&state, &snapshot)
				if err != nil || state != "waiting" {
					t.Fatalf("waiting fixture state = %q, %v", state, err)
				}
				return snapshot
			}
			checkAnswer := func(id, by string) {
				t.Helper()
				var got, who string
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT answer, answered_by FROM question WHERE id=$1 AND state='answered'`, id).Scan(&got, &who)
				if err != nil || got != tc.answer || who != by {
					t.Fatalf("answer = %q by %q, want %q by %q, %v", got, who, tc.answer, by, err)
				}
			}
			ask(qid)
			before := observed()
			args := doc{"questionId": qid, "answer": tc.answer}
			delegated := scopedRequest(e.ctx, e.app, &Person{Email: testOwnerEmail, Owner: true})
			delegated.agent = "execution:" + run
			_, err := e.app.runOp(delegated, tc.ingress, jsonBytes(args), nil)
			if he, ok := errors.AsType[*HTTPError](err); !ok || he.Code != 403 || he.Msg != refusal {
				t.Fatalf("agent with owner authority answered: %v", err)
			}
			if observed() != before {
				t.Fatal("refusal changed the question, its waiting task, audit history or wakes")
			}
			if tc.kind == "acceptance" {
				lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"acceptance":"human"}' WHERE id=$1`, taskID)
				legacy := e.ownerHeaders()
				legacy["X-Fleet-Person"] = "invented-legacy-client-id"
				for _, credential := range []map[string]string{machineHeaders, legacy} {
					if status, got := e.callJSON(t, "POST", "/api/ops/"+tc.ingress, args, credential); status != 403 || got["message"] != "This result requires human acceptance" {
						t.Fatalf("machine answered a result subject to human acceptance: %d, %v", status, got)
					}
				}
				lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{}' WHERE id=$1`, taskID)
			}
			for range 2 {
				e.opInto(t, tc.ingress, args, machineHeaders, &map[string]any{})
			}
			checkAnswer(qid, siteAgentsTestActor)
			var count int
			err = e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target='question:'||$1
				AND field='state' AND actor=$2 AND on_behalf_of IS NULL AND value='"answered"'`, qid, siteAgentsTestActor).Scan(&count)
			if err != nil || count != 1 {
				t.Fatalf("answer audit count = %d, %v", count, err)
			}
		})
	}
	t.Run("key request", func(t *testing.T) {
		id := newID()
		lifecycleSQL(t, e, `INSERT INTO question (id, kind, project_id, text, options)
			VALUES ($1,'secret','hello-world','An invented key request','{"connection":"invented"}')`, id)
		args := doc{"questionId": id, "answer": "decline"}
		delegated := scopedRequest(e.ctx, e.app, &Person{Email: testOwnerEmail, Owner: true})
		delegated.agent = "execution:" + newID()
		_, err := e.app.runOp(delegated, "question_answer", jsonBytes(args), nil)
		if denied, ok := errors.AsType[*HTTPError](err); !ok || denied.Code != 403 || denied.Msg != "Only the owner answers a key request" {
			t.Fatalf("agent key answer = %v", err)
		}
		args["answer"] = "invented-value-not-a-key"
		if status, _ := e.callJSON(t, "POST", "/api/ops/question_answer", args, machineHeaders); status != 400 {
			t.Fatalf("ordinary answer bypassed the dedicated key entry: %d", status)
		}
	})

}

func TestTaskQuestionWakeReplay(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		kind, ingress string
		busy, read    bool
	}{
		{kind: "agent_question", ingress: "question_answer"},
		{kind: "agent_question", ingress: "reply", busy: true},
		{kind: "agent_question", ingress: "question_answer", busy: true, read: true},
		{kind: "operator_decision", ingress: "question_answer", busy: true},
	} {
		t.Run(fmt.Sprintf("%s/%s/busy=%t/read=%t", tc.kind, tc.ingress, tc.busy, tc.read), func(t *testing.T) {
			taskID, sid, run, qid := newID(), newID(), newID(), newID()
			state := "succeeded"
			if tc.busy {
				state = "running"
			}
			lifecycleTask(t, e, taskID, sid, run, state)
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				_, err := askQuestionAs(q, questionAsk{ID: qid, Kind: tc.kind, Text: "Which target?", TaskID: taskID, SessionID: &sid, ExecutionID: &run, AskedBy: ptr("execution:" + run)})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			answer := func() {
				e.opInto(t, tc.ingress, doc{"questionId": qid, "answer": "Use the existing target"}, e.ownerHeaders(), &map[string]any{})
			}
			check := func(receipts int, disposition *string) {
				t.Helper()
				var count int
				var got *string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT disposition,(SELECT count(*) FROM message WHERE request_id=$1) FROM task_wake WHERE id=$1`, "reply:"+qid).Scan(&got, &count); err != nil {
					t.Fatal(err)
				}
				if count != receipts || (got == nil) != (disposition == nil) || deref(got) != deref(disposition) {
					t.Fatalf("receipt count %d, disposition %q, want %d, %q", count, deref(got), receipts, deref(disposition))
				}
			}
			answer()
			answer()
			check(0, nil)
			now := time.Now().Add(time.Second)
			if tc.busy {
				steer := newID()
				lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,task_id,request_id,text,state,execution_id)
					VALUES($1,$2,$3,$1,'existing steer','steering',$4)`, steer, sid, taskID, run)
				runLifecycleWake(t, e, "reply:"+qid, now)
				check(0, ptr("ordinary message recorded"))
				if tc.read {
					e.opInto(t, "ask", doc{"executionId": run, "resume": qid}, e.ownerHeaders(), &map[string]any{})
					check(0, ptr("read by asking session"))
					var view struct {
						Queued []struct{ RequestID string }
					}
					e.opInto(t, "session_get", doc{"sessionId": sid}, e.ownerHeaders(), &view)
					for _, message := range view.Queued {
						if message.RequestID == "reply:"+qid {
							t.Fatal("The answer read by the asking session still appears in its queue")
						}
					}
					answer()
					check(0, ptr("read by asking session"))
					return
				}
				lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',ended_at=now() WHERE id=$1", run)
				lifecycleSQL(t, e, "UPDATE queued_message SET state='cancelled' WHERE id=$1", steer)
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					return agentPromoteOnly(q, sid)
				}); err != nil {
					t.Fatal(err)
				}
				check(1, ptr("ordinary message recorded"))
				answer()
				check(1, ptr("ordinary message recorded"))
			} else {
				runLifecycleWake(t, e, "reply:"+qid, now)
				check(1, ptr("ordinary message admitted"))
				answer()
				check(1, ptr("ordinary message admitted"))
			}
			if !tc.busy {
				// A legacy receipt remains proof even after the asking session is archived.
				lifecycleSQL(t, e, "UPDATE session SET archived_at=now() WHERE id=$1", sid)
				lifecycleSQL(t, e, "DELETE FROM task_wake WHERE id=$1", "reply:"+qid)
				answer()
				runLifecycleWake(t, e, "reply:"+qid, time.Now().Add(time.Second))
				check(1, ptr("ordinary message admitted"))
			}
		})
	}
}

func TestTaskQuestionWakeWithoutAsker(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		kind, role      string
		busy, preDesign bool
	}{
		{kind: "operator_decision", role: "worker"},
		{kind: "agent_question", role: "pm", busy: true},
		{kind: "operator_decision", role: "pm", preDesign: true},
	} {
		t.Run(fmt.Sprintf("%s/%s/pre-design=%t", tc.kind, tc.role, tc.preDesign), func(t *testing.T) {
			taskID, oldSession, oldRun, qid := newID(), newID(), newID(), newID()
			lifecycleTask(t, e, taskID, oldSession, oldRun, "succeeded")
			lifecycleSQL(t, e, `UPDATE session SET payload='{"role":"worker"}' WHERE id=$1`, oldSession)
			sid, run := newID(), newID()
			lifecycleSQL(t, e, `INSERT INTO session(id,task_id,directed_by,payload)
				VALUES($1,$2,$3,jsonb_build_object('role',$4::text))`, sid, taskID, testOwnerEmail, tc.role)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,task_id,directed_by,ended_at)
				VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now())`, run, sid, taskID, testOwnerEmail)
			if tc.preDesign {
				e.opInto(t, "project_create", doc{"id": "fleet", "requestId": "reply-design-fixture", "content": doc{
					"settings":     doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"}},
					"contextFiles": []doc{{"path": "rules.md", "text": "Invented design reply fixture."}},
				}}, e.ownerHeaders(), &doc{})
				lifecycleSQL(t, e, `UPDATE task SET project_id='fleet',completion_requirements='{"visualImpact":"visual"}' WHERE id=$1`, taskID)
				lifecycleSQL(t, e, `UPDATE session SET project_id='fleet' WHERE task_id=$1`, taskID)
				lifecycleSQL(t, e, `UPDATE session SET payload=payload||'{"access":"read"}' WHERE id=$1`, sid)
				lifecycleSQL(t, e, `UPDATE execution SET project_id='fleet' WHERE task_id=$1`, taskID)
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,task_id,directed_by,project_id,ended_at)
					VALUES($1,'agent_run','cancelled','confirmed',$2,$3,$4,'fleet',now())`, newID(), oldSession, taskID, testOwnerEmail)
			}
			if tc.busy {
				lifecycleSQL(t, e, "UPDATE execution SET state='running',ended_at=NULL WHERE id=$1", oldRun)
			}
			const question, answerText = "Which release policy?", "two-signed-releases"
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				_, err := askQuestionAs(q, questionAsk{ID: qid, Kind: tc.kind, Text: question, TaskID: taskID, AskedBy: ptr("operator")})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			answer := func() {
				e.opInto(t, "question_answer", doc{"questionId": qid, "answer": answerText}, e.ownerHeaders(), &map[string]any{})
			}
			answer()
			if tc.busy {
				// The auditor can reconstruct a missing wake for a task-only question.
				lifecycleSQL(t, e, "DELETE FROM task_wake WHERE id=$1", "reply:"+qid)
				if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().Add(time.Second)
			runLifecycleWake(t, e, "reply:"+qid, now)
			if tc.busy {
				var count int
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM message WHERE request_id=$1", "reply:"+qid).Scan(&count); err != nil || count != 0 {
					t.Fatalf("busy task received %d answer messages, err %v", count, err)
				}
				lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',ended_at=now() WHERE id=$1", oldRun)
				runLifecycleWake(t, e, "reply:"+qid, now.Add(6*time.Second))
			}
			// Replay a lost wake after another worker has run. The original receipt still owns delivery.
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,task_id,directed_by,started_at,ended_at)
				VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now(),now())`, newID(), oldSession, taskID, testOwnerEmail)
			lifecycleSQL(t, e, "DELETE FROM task_wake WHERE id=$1", "reply:"+qid)
			answer()
			runLifecycleWake(t, e, "reply:"+qid, time.Now().Add(time.Second))
			var count int
			var gotSession, gotText string
			err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*),coalesce(max(session_id),''),coalesce(max(text),'')
				FROM message WHERE request_id=$1`, "reply:"+qid).Scan(&count, &gotSession, &gotText)
			if err != nil || count != 1 || gotSession != sid || !strings.Contains(gotText, answerText) {
				var disposition, problem string
				_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,''),coalesce(
					(SELECT text FROM problem WHERE cause=$2 AND state='open' LIMIT 1),'')
					FROM task_wake WHERE id=$1`, "reply:"+qid, taskRecoveryCause(taskID, "reply")).Scan(&disposition, &problem)
				t.Fatalf("answer messages %d, session %q, text %q, err %v; wake %q, problem %q", count, gotSession, gotText, err, disposition, problem)
			}
		})
	}
}

func TestTaskMissingResultRecovery(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "running")
	lifecycleSQL(t, e, "UPDATE task SET project_id='hello-world' WHERE id=$1", taskID)
	lifecycleSQL(t, e, "UPDATE session SET project_id='hello-world' WHERE id=$1", sid)
	lifecycleSQL(t, e, "UPDATE execution SET project_id='hello-world' WHERE id=$1", run)
	// This is a confirmed completion without a result. Drive its durable wake
	// directly so admission is independent of the background pass and host poll.
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		ex, err := getExecution(q, run)
		if err != nil {
			return err
		}
		ex.State, ex.FinishedAt = "succeeded", jsonBytes(nowMs())
		return executionPut(q, &ex)
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(time.Second)
	runLifecycleWake(t, e, "task:"+taskID, now)
	var recovery db.TaskRecovery
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
		recovery, err = q.db().TaskRecoveryGet(q.ctx(), taskID)
		return err
	}); err != nil || recovery.Turns != 1 || deref(recovery.ExecutionID) == "" {
		var disposition, question string
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,''),coalesce((SELECT text FROM question WHERE task_id=$1 AND state='open' LIMIT 1),'') FROM task_wake WHERE id='task:'||$1`, taskID).Scan(&disposition, &question)
		t.Fatalf("recovery reservation: %+v, %v; disposition=%q question=%q", recovery, err, disposition, question)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		allowed, deadline, err := taskAutomaticStartAllowed(q, *recovery.ExecutionID)
		if err != nil || !allowed || !deadline.Equal(recovery.Deadline) {
			return fmt.Errorf("automatic turn fence: allowed=%t deadline=%s error=%v", allowed, deadline, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// An owned running recovery keeps custody of its stop deadline even while paused.
	lifecycleSQL(t, e, "UPDATE execution SET state='running' WHERE id=$1", *recovery.ExecutionID)
	e.opInto(t, "task_update", doc{"taskId": taskID, "action": "pause"}, e.ownerHeaders(), &contract.TaskDetail{})
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	var next time.Time
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT next_attempt_at FROM task_wake WHERE id=$1 AND disposition IS NULL", "task:"+taskID).Scan(&next); err != nil || !next.Equal(recovery.Deadline) {
		t.Fatalf("paused recovery deadline custody %s, %v", next, err)
	}
	e.opInto(t, "task_update", doc{"taskId": taskID, "action": "resume"}, e.ownerHeaders(), &contract.TaskDetail{})
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		ex, err := getExecution(q, *recovery.ExecutionID)
		if err != nil {
			return err
		}
		link, err := q.db().TaskExecutionLink(q.ctx(), ex.ID)
		if err != nil {
			return err
		}
		if deref(link.SessionID) != sid || deref(link.TaskID) != taskID {
			return fmt.Errorf("wrong continuation lineage: %s %s", deref(link.SessionID), deref(link.TaskID))
		}
		ex.State, ex.Observation, ex.FinishedAt = "succeeded", "confirmed", jsonBytes(nowMs())
		return executionPut(q, &ex)
	}); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO artifact(id,scope,content_hash,size,media_type,name,execution_id,task_id,state,required)
		VALUES($1,'prod',$2,5,'text/plain','Invented policy blocker report',$3,$4,'stored',false)`,
		newID(), sha256hex([]byte("block")), *recovery.ExecutionID, taskID)
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	problemID := assertTaskRecoveryProblem(t, e, taskID, "missing_result", "without new verified progress")
	var detail contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": taskID}, e.ownerHeaders(), &detail)
	if detail.NextAction == nil || detail.NextAction.Kind != "reconcile" || !strings.HasPrefix(detail.NextAction.Reference, "P-") {
		t.Fatalf("exhausted recovery did not point to its Problem: %+v", detail.NextAction)
	}
	if deref(detail.DirectedBy) != testOwnerEmail || len(detail.Executions) != 2 || len(detail.Questions) != 0 {
		t.Fatalf("exhausted recovery changed task authority or work: director=%v, executions=%d, questions=%d",
			deref(detail.DirectedBy), len(detail.Executions), len(detail.Questions))
	}
	var problem contract.ProblemGetReply
	e.opInto(t, "problem_get", doc{"id": detail.NextAction.Reference}, e.ownerHeaders(), &problem)
	var problemData rawObject
	if err := json.Unmarshal(problem.Problem.Data, &problemData); err != nil {
		t.Fatal(err)
	}
	if problem.Problem.Id != problemID || problemData.text("taskId") != taskID {
		t.Fatalf("task points to the wrong recovery Problem: %+v", problem.Problem)
	}
	if problem.Recovery == nil || problem.Recovery.State != "current" ||
		!slices.ContainsFunc(problem.Recovery.Actions, func(a contract.ProblemRecoveryAction) bool {
			return a.Action == "fail" && a.Status == "eligible"
		}) {
		t.Fatalf("operator cannot settle the current recovery Problem: %+v", problem.Recovery)
	}
	// SSE's committed change source contains the insertion for this exact Problem.
	var insertions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM change WHERE kind='problem' AND id=$1 AND op='I'", problemID).
		Scan(&insertions); err != nil || insertions != 1 {
		t.Fatalf("Problem insert changes=%d, want 1, err=%v", insertions, err)
	}
	var original contract.SessionGetReply
	e.opInto(t, "session_get", doc{"sessionId": sid}, e.ownerHeaders(), &original)
	if deref(original.DirectedBy) != testOwnerEmail || len(original.Executions) != len(detail.Executions) {
		t.Fatalf("recovery changed original session authority or work: director=%v, executions=%d",
			deref(original.DirectedBy), len(original.Executions))
	}
	var recovered contract.ProblemRecoverReply
	e.opInto(t, "problem_recover", doc{
		"id": problem.Problem.Code, "action": "fail", "reason": "The recovery episode exhausted the available work.",
	}, e.ownerHeaders(), &recovered)
	var settled contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": taskID}, e.ownerHeaders(), &settled)
	if recovered.Problem.State != "closed" || settled.State != "failed" ||
		deref(settled.DirectedBy) != testOwnerEmail || len(settled.Executions) != len(detail.Executions) {
		t.Fatalf("operator settlement: problem=%s task=%s director=%v executions=%d",
			recovered.Problem.State, settled.State, deref(settled.DirectedBy), len(settled.Executions))
	}

	deliverable := newID()
	lifecycleSQL(t, e, `INSERT INTO artifact(id,scope,content_hash,size,media_type,name,execution_id,task_id,state,required)
		VALUES($1,'prod',$2,6,'text/plain','Invented deliverable',$3,$4,'stored',true)`,
		deliverable, sha256hex([]byte("result")), *recovery.ExecutionID, taskID)
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		progress, err := q.db().TaskRecoveryProgress(q.ctx(), &taskID)
		if err == nil && !slices.Equal(progress, []string{"artifact:" + deliverable}) {
			t.Errorf("recovery progress = %v, want only the stored required deliverable", progress)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// A missed historic answer is repaired by the independent source scan.
	taskID, sid, run = newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "succeeded")
	qid := newID()
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,task_id,session_id,execution_id,asked_by,text,answer,answered_at)
		VALUES($1,'agent_question','answered',$2,$3,$4,'execution:'||$4,'Where?','Here',now())`, qid, taskID, sid, run)
	var audit contract.TaskLifecycleCheckReply
	e.opInto(t, "task_lifecycle_check", doc{}, e.ownerHeaders(), &audit)
	if audit.MissingReplyWakes != 1 || audit.SampleLimit != taskWakeCohort {
		t.Fatalf("auditor missed the orphan answer: %+v", audit)
	}
	if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "reply:"+qid, time.Now().Add(time.Second))
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM message WHERE request_id=$1", "reply:"+qid).Scan(&count); err != nil || count != 1 {
		t.Fatalf("auditor repair delivered %d messages, err %v", count, err)
	}
}

func TestTaskRecoveryLimits(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name      string
		turns     int32
		progress  []string
		age       time.Duration
		automatic bool
		explicit  bool
	}{
		{name: "first", automatic: true, explicit: true},
		{name: "same evidence", turns: 1, progress: []string{"artifact:a"}},
		{name: "missing evidence", turns: 1},
		{name: "verified milestone", turns: 1, progress: []string{"artifact:a", "review:b"}, automatic: true, explicit: true},
		{name: "hard ceiling", turns: 2, progress: []string{"artifact:a", "review:b"}},
		{name: "deadline stops automatic admission", turns: 1, progress: []string{"artifact:a", "review:b"}, age: recoveryWindow, explicit: true},
		{name: "deadline does not restore missing progress", turns: 1, age: recoveryWindow},
		{name: "deadline does not restore spent turns", turns: 2, progress: []string{"review:b"}, age: recoveryWindow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := db.TaskRecovery{Turns: tc.turns, Deadline: now.Add(recoveryWindow), Progress: []string{"artifact:a"}}
			if got := recoveryStopReason(now.Add(tc.age), r, tc.progress); (got == "") != tc.automatic {
				t.Errorf("automatic disposition = %q, allowed=%t", got, tc.automatic)
			}
			if got := recoveryBudgetStopReason(r, tc.progress); (got == "") != tc.explicit {
				t.Errorf("explicit disposition = %q, allowed=%t", got, tc.explicit)
			}
		})
	}
}

func TestLegacyTaskResultRetry(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "hello-world"
	for _, tc := range []struct {
		name    string
		archive bool
	}{
		{name: "archived session", archive: true},
		{name: "eligible same session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskID, sid, run, questionID := newID(), newID(), newID(), newID()
			lifecycleTask(t, e, taskID, sid, run, "succeeded")
			lifecycleSQL(t, e, "UPDATE task SET project_id=$2 WHERE id=$1", taskID, project)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2,
				payload='{"workspaceKey":"invented-recovery-worktree"}' WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,deadline,turns,execution_id,project_id)
				VALUES($1,now()-interval '1 minute',1,$2,$3)`, taskID, run, project)
			lifecycleSQL(t, e, `UPDATE execution SET state='cancelled',data='{"automaticStop":"deadline"}',project_id=$2 WHERE id=$1`, run, project)
			if tc.archive {
				lifecycleSQL(t, e, "UPDATE session SET archived_at=now() WHERE id=$1", sid)
			}
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,task_id,session_id,execution_id,asked_by,text,options,data,project_id)
				VALUES($1,'operator_decision','open',$2,$3,$4,'fleet','The recovery window ended.',
				'["fail task","retry result"]','{"idle":true,"taskRecovery":"missing_result"}',$5)`, questionID, taskID, sid, run, project)

			h := e.ownerHeaders()
			for range 2 {
				var answer contract.QuestionRow
				e.opInto(t, "question_answer", doc{"questionId": questionID, "answer": idleRetryResult}, h, &answer)
				if answer.Id != questionID || answer.State != "answered" {
					t.Fatalf("retry answer = %+v", answer)
				}
			}
			wantExecutions, wantGeneration := 2, 2
			if tc.archive {
				wantExecutions, wantGeneration = 1, 1
			}
			check := func() {
				t.Helper()
				var questions, executions, matching, generation, turns int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
					(SELECT count(*) FROM question WHERE task_id=r.task_id AND options ? 'retry result'),
					(SELECT count(*) FROM execution WHERE task_id=r.task_id),
					(SELECT count(*) FROM execution WHERE id=r.execution_id AND session_id=$2 AND directed_by=$3 AND project_id=$4
					 AND (id=$5 OR data->'dispatch'->>'workspaceKey'='invented-recovery-worktree')),
					r.generation,r.turns FROM task_recovery r WHERE r.task_id=$1`, taskID, sid, testOwnerEmail, project, run).
					Scan(&questions, &executions, &matching, &generation, &turns); err != nil {
					t.Fatal(err)
				}
				if questions != 1 || executions != wantExecutions || matching != 1 || generation != wantGeneration || turns != 1 {
					t.Fatalf("questions=%d executions=%d matching=%d generation=%d turns=%d", questions, executions, matching, generation, turns)
				}
			}
			check()
			if tc.archive {
				assertTaskRecoveryProblem(t, e, taskID, recoveryRetryRefused, "missing or archived")
				var detail contract.TaskDetail
				e.opInto(t, "task_get", doc{"taskId": taskID}, h, &detail)
				if detail.NextAction == nil || detail.NextAction.Kind != "reconcile" ||
					!strings.Contains(detail.NextAction.ReleaseCondition, "missing or archived") || len(detail.Executions) != 1 {
					t.Fatalf("missing concrete next action on the retained task: %+v", detail.NextAction)
				}
			}
			runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
			check()
			if tc.archive {
				assertTaskRecoveryProblem(t, e, taskID, recoveryRetryRefused, "An authorized task operator can cancel the idle task")
				lifecycleSQL(t, e, "UPDATE session SET archived_at=NULL WHERE id=$1", sid)
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, taskID) }); err != nil {
					t.Fatal(err)
				}
				runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
				check()
				var current contract.TaskDetail
				e.opInto(t, "task_get", doc{"taskId": taskID}, h, &current)
				if current.NextAction == nil || current.NextAction.Owner != testOwnerEmail ||
					!strings.Contains(current.NextAction.ReleaseCondition, "Problems duty has no assigned bot") {
					t.Fatalf("want a task operator action and current duty status, got %+v", current.NextAction)
				}
				bot := newID()
				e.opInto(t, "bot_settings_save", doc{"botId": bot, "projectId": project, "baseRevision": 0,
					"settings": doc{"name": "Fixture duty", "purpose": "ops", "profileId": "pm", "instructions": "fixture", "soul": "fixture",
						"duty": doc{"problems": doc{"projects": []string{project}}}}}, h, &doc{})
				e.opInto(t, "task_get", doc{"taskId": taskID}, h, &current)
				if current.NextAction == nil || current.NextAction.Owner != testOwnerEmail ||
					strings.Contains(current.NextAction.ReleaseCondition, "no assigned bot") {
					t.Fatalf("assigned duty changed the operator action or left stale status: %+v", current.NextAction)
				}
			}
		})
	}
}

func TestLegacyResultRetryWaitsForConcurrentTaskMessage(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, separateSession := range []bool{false, true} {
		t.Run(fmt.Sprintf("separate session %t", separateSession), func(t *testing.T) {
			taskID, sid, run, questionID := newID(), newID(), newID(), newID()
			lifecycleTask(t, e, taskID, sid, run, "succeeded")
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,task_id,session_id,execution_id,asked_by,text,options,data)
				VALUES($1,'operator_decision','open',$2,$3,$4,'fleet','Retry the result?',
				'["retry result","fail task"]','{"idle":true,"taskRecovery":"missing_result"}')`, questionID, taskID, sid, run)
			sending := sid
			if separateSession {
				sending = newID()
				lifecycleSQL(t, e, "INSERT INTO session(id,task_id,directed_by) VALUES($1,$2,$3)", sending, taskID, testOwnerEmail)
			}
			ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
			defer cancel()
			operator := e.app.peopleSnapshot().person(testOwnerEmail)
			answerDone := make(chan error, 1)
			if err := e.appStore.Write(ctx, nil, []string{"session:" + sending}, func(q *Request) error {
				if _, err := sessionLocked(q, sending); err != nil {
					return err
				}
				if err := taskAllowsWork(q, taskID); err != nil {
					return err
				}
				var pid int
				if err := q.tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
					return err
				}
				go func() {
					err := e.appStore.Write(ctx, &Request{app: e.app, person: operator}, []string{GLOBAL}, func(q *Request) error {
						_, err := answerQuestion(q, questionID, idleRetryResult, testOwnerEmail, nil)
						return err
					})
					answerDone <- err
				}()
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				for {
					var blocked bool
					if err := e.ownerStore.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
						WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked); err != nil {
						return err
					}
					if blocked {
						break
					}
					select {
					case <-ticker.C:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				var locked string
				if err := q.tx.QueryRow(ctx, "SELECT id FROM question WHERE id=$1 FOR UPDATE NOWAIT", questionID).Scan(&locked); err != nil {
					return fmt.Errorf("the retry locked the question before waiting for the send: %w", err)
				}
				_, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &sending, RequestId: ptr("concurrent-message"), Text: ptr("Existing task work")}, "")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := <-answerDone; err != nil {
				var conflict *HTTPError
				if !errors.As(err, &conflict) || conflict.Code != 409 || conflict.Msg != "Question withdrawn" {
					t.Fatal(err)
				}
			}
			var runs, retries int
			if err := e.ownerStore.pool.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM execution WHERE task_id=$1),
				(SELECT count(*) FROM task_recovery WHERE task_id=$1)`, taskID).Scan(&runs, &retries); err != nil || runs != 2 || retries != 0 {
				t.Fatalf("concurrent send: runs=%d retry budgets=%d error=%v", runs, retries, err)
			}
		})
	}
}

func TestLegacyResultRetryPreservesExistingDecisions(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct{ name, cause, reason string }{
		{"rejected result", recoveryRetryRefused, "latest result was rejected"},
		{"design handoff missing", recoveryRetryRefused, "Ask the designer to supply a proposal"},
		{"pending session transition", recoveryRetryRefused, "A session transition is pending"},
		{"stale retry decision", recoveryRetryRefused, "no longer matches the task's latest execution"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskID, sid, run, questionID := newID(), newID(), newID(), newID()
			lifecycleTask(t, e, taskID, sid, run, "succeeded")
			var project *string
			wantExecutions := 1
			switch tc.name {
			case "rejected result":
				lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run)
				lifecycleSQL(t, e, `INSERT INTO artifact(id,scope,content_hash,size,media_type,name,execution_id,task_id,state)
					VALUES($1,'prod',$2,5,'text/plain','retained-result.txt',$3,$4,'stored')`, newID(), sha256hex([]byte("bytes")), run, taskID)
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,task_id,session_id,execution_id,asked_by,text,answer,answered_at)
					VALUES($1,'acceptance','answered',$2,$3,$4,'fleet','Offer the result','rejected',now())`, newID(), taskID, sid, run)
			case "design handoff missing":
				project = ptr("fleet")
				lifecycleSQL(t, e, "UPDATE task SET project_id=$2 WHERE id=$1", taskID, project)
				lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
				lifecycleSQL(t, e, "UPDATE execution SET project_id=$2,profile_id='codex-designer' WHERE id=$1", run, project)
			case "pending session transition":
				lifecycleSQL(t, e, `UPDATE session SET payload=jsonb_build_object('pendingTransition',
					jsonb_build_object('sessionId',id,'workingDirectory','invented-other-worktree')) WHERE id=$1`, sid)
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					now := time.Now()
					id, err := problemRaiseID(q, "task-recovery", Problem{
						Cause: taskRecoveryCause(taskID, "run_failed"), Text: "Fixture stall", Unowned: true,
						Data: workStallEvidence{TaskID: taskID, ExecutionID: run, Kind: "blocked", Blocker: "failed", OwnerOnlyReason: ownerOnlyDutyEscalation},
					})
					if err != nil {
						return err
					}
					return q.db().WorkStallStage(q.ctx(), db.WorkStallStageParams{
						ID: id, Stage: "owner", Since: tsOf(new(now.Add(-time.Minute))),
					})
				}); err != nil {
					t.Fatal(err)
				}
			case "stale retry decision":
				newSession := newID()
				lifecycleSQL(t, e, "INSERT INTO session(id,task_id,directed_by) VALUES($1,$2,$3)", newSession, taskID, testOwnerEmail)
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,ended_at)
					VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now()-interval '1 minute',now())`, newID(), taskID, newSession, testOwnerEmail)
				wantExecutions = 2
			}
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,task_id,session_id,execution_id,asked_by,text,options,data,project_id)
				VALUES($1,'operator_decision','open',$2,$3,$4,'fleet','Retry the result?',
				'["retry result","fail task"]','{"idle":true,"taskRecovery":"missing_result"}',$5)`, questionID, taskID, sid, run, project)
			e.opInto(t, "question_answer", doc{"questionId": questionID, "answer": idleRetryResult}, e.ownerHeaders(), &contract.QuestionRow{})
			runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
			if tc.name == "pending session transition" {
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					task, err := taskLoad(q, taskID)
					if err != nil {
						return err
					}
					x, err := getExecution(q, run)
					if err != nil {
						return err
					}
					now := time.Now()
					disposition, _, err := reconcileDeliveryCheck(q, now, task, &x, db.TaskDeliveryResult{}, deliveryMergedPR{}, "fixture")
					if err != nil || disposition != "retry prerequisite" {
						return fmt.Errorf("delivery recovery: %s, %v", disposition, err)
					}
					p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(taskID, recoveryRetryRefused))
					if err != nil {
						return err
					}
					w := db.TaskWake{ID: fmt.Sprintf("problem-task:%s:%d:%s", p.ID, p.Reopened, taskID), SourceID: p.ID, TaskID: &taskID}
					disposition, _, err = deliverProblemWake(q, now, w)
					if err != nil || disposition != "retry prerequisite" {
						return fmt.Errorf("Problem wake: %s, %v", disposition, err)
					}
					stalls, err := q.db().OpenWorkStalls(q.ctx())
					if err != nil {
						return err
					}
					for _, stall := range stalls {
						if stall.TaskID == taskID {
							if err := advanceWorkStall(q, now, stall, true, false); err != nil {
								return err
							}
							item, err := q.db().ProblemGet(q.ctx(), stall.ID)
							if err != nil || item.State != "open" || item.QuestionID == nil {
								return fmt.Errorf("refused retry without duty should reach the owner: state=%s question=%v error=%v", item.State, item.QuestionID, err)
							}
							card, err := q.db().TaskQuestion(q.ctx(), *item.QuestionID)
							if err != nil || card.State != db.QuestionStateOpen || len(tgChoices(card.Options)) != 0 || jsonPathString(card.Data, "escalation") != "only-you" {
								return fmt.Errorf("owner card should ask for direction without a Cancel-only choice: state=%s options=%s error=%v", card.State, card.Options, err)
							}
							var evidence workStallEvidence
							if err := lenientDecode(item.Data, &evidence); err != nil {
								return err
							}
							evidence.RecoveryKind, evidence.Reason = "run_failed", "The same stall has updated evidence."
							if err := recordWorkStall(q, now, *item.StallSince, "", "", evidence); err != nil {
								return err
							}
							item, err = q.db().ProblemGet(q.ctx(), stall.ID)
							if err != nil || deref(item.QuestionID) != card.ID {
								return fmt.Errorf("refresh lost the same stall's owner card: %v (%v)", item.QuestionID, err)
							}
							if err := advanceWorkStall(q, now, stall, false, false); err != nil {
								return err
							}
							item, err = q.db().ProblemGet(q.ctx(), stall.ID)
							if err != nil || item.State != "closed" {
								return fmt.Errorf("obsolete stall cleanup was skipped: state=%s error=%v", item.State, err)
							}
							return nil
						}
					}
					return errors.New("missing seeded stall")
				}); err != nil {
					t.Fatal(err)
				}
				// The stall auditor also sees this execution after its transition prerequisite clears.
				lifecycleSQL(t, e, "UPDATE session SET payload='{}' WHERE id=$1", sid)
				lifecycleSQL(t, e, "UPDATE execution SET state='failed' WHERE id=$1", run)
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					if err := recordTaskStallSignal(q, taskID, time.Now(), true); err != nil {
						return err
					}
					p, err := q.db().TaskWorkStallProblem(q.ctx(), taskID)
					if err != nil || p.StallStage == nil || jsonPathString(p.Data, "executionId") != run {
						return fmt.Errorf("refused retry hid the blocked run: %s (%v)", p.Data, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			var detail contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": taskID}, e.ownerHeaders(), &detail)
			if len(detail.Executions) != wantExecutions || detail.NextAction == nil ||
				!strings.Contains(detail.NextAction.ReleaseCondition, tc.reason) {
				t.Fatalf("retry did not preserve the original execution and reason: %+v", detail.NextAction)
			}
			assertTaskRecoveryProblem(t, e, taskID, tc.cause, tc.reason)
			if tc.name == "rejected result" && strings.Contains(detail.NextAction.ReleaseCondition, "retained result is eligible") {
				t.Fatalf("rejected result shown as eligible: %+v", detail.NextAction)
			}
		})
	}
}

func TestTaskRetryWithRevokedSessionDirector(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sid, run, artifactID := newID(), newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "succeeded")
	lifecycleSQL(t, e, "UPDATE session SET director_access_revoked_at=now() WHERE id=$1", sid)
	lifecycleSQL(t, e, `INSERT INTO artifact(id,scope,content_hash,size,media_type,name,execution_id,task_id,state)
		VALUES($1,'prod',$2,5,'text/plain','result.txt',$3,$4,'stored')`, artifactID, sha256hex([]byte("bytes")), run, taskID)

	// Reproduce a legacy retry card already awaiting the owner when the new reducer starts.
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		if err := q.db().TaskRecoveryStart(q.ctx(), db.TaskRecoveryStartParams{TaskID: taskID, Deadline: time.Now().Add(recoveryWindow)}); err != nil {
			return err
		}
		_, err = askQuestionAs(q, questionAsk{Kind: "operator_decision", TaskID: task.ID, ExecutionID: &run, SessionID: &sid,
			AskedBy: ptr("fleet"), Text: "The previous session is unavailable.", Options: jsonBytes([]string{idleFail, idleRetryResult}),
			Data: jsonBytes(questionData{Idle: true, TaskRecovery: "missing_result"})})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	h := e.ownerHeaders()
	openQuestion := func(kind string) contract.QuestionRow {
		t.Helper()
		var result contract.QuestionsListReply
		e.opInto(t, "questions_list", doc{"taskId": taskID, "state": "open", "kind": kind}, h, &result)
		if len(result.Questions) != 1 {
			t.Fatalf("want one open %s, got %+v", kind, result.Questions)
		}
		return result.Questions[0]
	}
	answer := func(id, option string) {
		t.Helper()
		e.opInto(t, "question_answer", doc{"questionId": id, "answer": option}, h, &contract.QuestionRow{})
	}
	reconcile := func() {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, taskID) }); err != nil {
			t.Fatal(err)
		}
		runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	}
	retry := openQuestion("operator_decision")
	answer(retry.Id, idleRetryResult)
	reconcile()
	// A blocked continuation is one Problem per task: replays update it and ask the owner nothing.
	problem := assertTaskRecoveryProblem(t, e, taskID, recoveryRetryRefused, "director access is unavailable or revoked")
	reconcile()
	if got := assertTaskRecoveryProblem(t, e, taskID, recoveryRetryRefused, "retained result is eligible"); got != problem {
		t.Fatalf("replay replaced Problem %s with %s", problem, got)
	}
	var asked int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND data->>'taskRecovery'=$2`,
		taskID, recoveryRetryRefused).Scan(&asked); err != nil || asked != 0 {
		t.Fatalf("blocked continuation asked %d owner questions, %v", asked, err)
	}
	// The refusal retains the original reason after another session change. A later run supersedes it.
	lifecycleSQL(t, e, "UPDATE session SET archived_at=now() WHERE id=$1", sid)
	reconcile()
	if got := assertTaskRecoveryProblem(t, e, taskID, recoveryRetryRefused, "director access is unavailable or revoked"); got != problem {
		t.Fatalf("a later wake replaced the refusal %s with %s", problem, got)
	}
	lifecycleSQL(t, e, "UPDATE session SET archived_at=NULL WHERE id=$1", sid)
	later := newID()
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at)
		VALUES($1,'agent_run','running','confirmed',$2,$3,$4,now())`, later, taskID, sid, testOwnerEmail)
	lifecycleSQL(t, e, `UPDATE execution SET state='failed',ended_at=now(),data='{"report":{"outcome":"failed"}}' WHERE id=$1`, later)
	reconcile()
	var open int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`,
		taskRecoveryCause(taskID, recoveryRetryRefused)).Scan(&open); err != nil || open != 0 {
		t.Fatalf("a Problem about an earlier run stayed open: %d, %v", open, err)
	}
	lifecycleSQL(t, e, "DELETE FROM execution WHERE id=$1", later)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return withdrawIdleDecision(q, taskID) }); err != nil {
		t.Fatal(err)
	}
	// A card asked before this routing keeps its retained-result answer until reconciliation withdraws it.
	legacyOffer := func() contract.QuestionRow {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			_, err := askQuestionAs(q, questionAsk{Kind: "operator_decision", TaskID: taskID, ExecutionID: &run, AskedBy: ptr("fleet"),
				Options: jsonBytes([]string{idleFail, idleOfferRetainedResult}), Text: "The previous run and session have different directing actors.",
				Data: jsonBytes(questionData{Idle: true, TaskRecovery: recoveryContinuationBlocked})})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return openQuestion("operator_decision")
	}
	blocked := legacyOffer()

	assertOfferBlocked := func() {
		t.Helper()
		code, got := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": blocked.Id, "answer": idleOfferRetainedResult}, h)
		if code != 409 {
			t.Fatalf("want result offer refused, got %d %v", code, got)
		}
		if got := openQuestion("operator_decision"); got.Id != blocked.Id {
			t.Fatalf("refused offer replaced the prerequisite: %s -> %s", blocked.Id, got.Id)
		}
	}
	e.opInto(t, "task_update", doc{"taskId": taskID, "action": "pause"}, h, &contract.TaskDetail{})
	assertOfferBlocked()
	e.opInto(t, "task_update", doc{"taskId": taskID, "action": "resume"}, h, &contract.TaskDetail{})
	blocked = legacyOffer()
	lifecycleSQL(t, e, "UPDATE task SET expected_outcome='Landing: wait — live check: verify production' WHERE id=$1", taskID)
	assertOfferBlocked()
	lifecycleSQL(t, e, "UPDATE task SET expected_outcome=NULL WHERE id=$1", taskID)

	answer(blocked.Id, idleOfferRetainedResult)
	answer(blocked.Id, idleOfferRetainedResult)
	reconcile()
	offer := deliveredResultFixture(t, e, taskID)
	if offer == nil || deref(offer.ExecutionId) != run || !slices.Equal(offer.ArtifactIds, []string{artifactID}) {
		t.Fatalf("offer must identify the exact retained result: %+v", offer)
	}
	var generation, turns, runs, decisions int
	var acceptedAt *time.Time
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT generation,turns,
		(SELECT count(*) FROM execution WHERE task_id=$1 AND kind='agent_run'),
		(SELECT count(*) FROM question WHERE task_id=$1 AND kind='operator_decision'),
		(SELECT accepted_at FROM task WHERE id=$1)
		FROM task_recovery WHERE task_id=$1`, taskID).Scan(&generation, &turns, &runs, &decisions, &acceptedAt); err != nil {
		t.Fatal(err)
	}
	// Only the three seeded compatibility cards were created.
	if generation != 1 || turns != 0 || runs != 1 || decisions != 3 || acceptedAt != nil {
		t.Fatalf("want the original budget, no new work, one prerequisite, and an unaccepted offer, got generation=%d turns=%d runs=%d decisions=%d accepted=%v",
			generation, turns, runs, decisions, acceptedAt)
	}
}

// Subscription changes preserve the task, session and run director.
// Upgraded coordinators still wake idle tasks stranded by legacy takes.
func TestMachineSubscriptionTaskContinuation(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, original, machine, host = "desiign", "agents@trial.test", "fleet-machine-tight", "windows"
	const client = "invented-worker.access"
	hostHeaders := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	lifecycleSQL(t, e, `INSERT INTO person(email,name,roles,owner,loaded_at) VALUES($1,$1,ARRAY['operator'],false,now())`, machine)
	lifecycleSQL(t, e, `INSERT INTO service_grant(name,project_id,request_id,asked_by,role,project_ids,approved_at,adopted_at,expires_at,provider_check,binding_check,client_id)
		VALUES($1,$2,'invented-grant',$3,'operator',ARRAY[$2],now(),now(),now()+interval '1 hour','','',$4)`, machine, project, original, client)
	if err := e.app.loadMachinePeople(e.ctx); err != nil {
		t.Fatal(err)
	}

	taskID := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,directed_by,requested_by)
		VALUES($1,'Subscription take',$2,'queued',$3,$3)`, taskID, project, original)
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, fn); err != nil {
			t.Fatal(err)
		}
	}
	for _, sequence := range []struct {
		name    string
		holders [2]string
	}{
		{"owner then machine", [2]string{testOwnerEmail, machine}},
		{"machine then owner", [2]string{machine, testOwnerEmail}},
	} {
		t.Run(sequence.name, func(t *testing.T) {
			taskID := newID()
			lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,directed_by,requested_by)
				VALUES($1,'Consecutive subscription takes',$2,'queued',$3,$3)`, taskID, project, original)
			var runID, sessionID string
			if err := e.app.taskAutoStart(e.ctx); err != nil {
				t.Fatal(err)
			}
			write(func(q *Request) error {
				first, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &taskID})
				runID, sessionID = first.ID, deref(first.SessionID)
				return err
			})
			for i, holder := range sequence.holders {
				write(func(q *Request) error {
					run, err := executionGetAs[dispatchExecution](q, runID)
					if err != nil {
						return err
					}
					_, err = e.app.startCommand(q, &run, host, &resolvedAccount{
						AccountID: "invented-account-" + holder, Holder: holder, Taken: true, Binding: ptr("invented-binding"),
					})
					return err
				})
				lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',started_at=now(),ended_at=now() WHERE id=$1`, runID)
				write(func(q *Request) error {
					task, err := taskLoad(q, taskID)
					if err != nil {
						return err
					}
					run, err := getExecution(q, runID)
					if err != nil {
						return err
					}
					session, err := taskContinuationSession(q, task, &run)
					if err != nil {
						return err
					}
					next, err := submitTaskContinuation(q, session, fmt.Sprintf("invented-switch-%d", i), "Continue work")
					if err != nil {
						return err
					}
					if next == nil || next.SessionID != sessionID || next.DirectedBy != original {
						t.Fatalf("after switch %d to %s, continuation = %+v", i+1, holder, next)
					}
					runID = next.ID
					return nil
				})
			}
			var questions int
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM question WHERE task_id=$1", taskID).Scan(&questions); err != nil || questions != 0 {
				t.Fatalf("subscription switches created %d questions, error = %v", questions, err)
			}
		})
	}

	var sid, eid string
	toolCall := func(execution, command, operation string, arguments doc) (int, doc) {
		return e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{
			HostId: host, CommandId: command, ExecutionId: &execution,
			Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{
				"name": operation, "arguments": arguments,
			}}),
		}, hostHeaders)
	}
	var takenCommand dispatchStartCommand
	if err := e.app.taskAutoStart(e.ctx); err != nil {
		t.Fatal(err)
	}
	write(func(q *Request) error {
		latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &taskID})
		if err != nil {
			return err
		}
		sid, eid = deref(latest.SessionID), latest.ID
		if got := deref(latest.DirectedBy); got != original {
			t.Fatalf("autostart queued the run under %q, want %q", got, original)
		}
		run, err := executionGetAs[dispatchExecution](q, eid)
		if err != nil {
			return err
		}
		takenCommand, err = e.app.startCommand(q, &run, host, &resolvedAccount{
			AccountID: "invented-machine-account", Holder: machine, Taken: true, Binding: ptr("invented-machine-binding"),
		})
		return err
	})
	var takenStart contract.StartPayload
	if err := json.Unmarshal(takenCommand.Payload, &takenStart); err != nil || takenStart.HideQueueList != nil {
		t.Fatalf("a machine-held subscription must keep the person's queue discovery: %v", err)
	}
	t.Run("task reassignment preserves the conversation director during dispatch", func(t *testing.T) {
		task := newID()
		lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,directed_by,requested_by)
			VALUES($1,'Reassigned before dispatch',$2,'queued',$3,$3)`, task, project, original)
		if err := e.app.taskAutoStart(e.ctx); err != nil {
			t.Fatal(err)
		}
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &task})
			if err != nil {
				return err
			}
			// A task's take history can differ from the queued run's and the session's.
			if err := q.db().TaskSetDirector(q.ctx(), db.TaskSetDirectorParams{
				ID: task, DirectedBy: ptr(testOwnerEmail), TakenFrom: ptr(original),
			}); err != nil {
				return err
			}
			run, err := executionGetAs[dispatchExecution](q, latest.ID)
			if err != nil {
				return err
			}
			command, err := e.app.startCommand(q, &run, host, &resolvedAccount{
				AccountID: "invented-machine-account", Holder: machine, Taken: true, Binding: ptr("invented-machine-binding"),
			})
			if err != nil {
				return err
			}
			session, err := dispatchSessionByID(q, command.SessionID)
			if err != nil {
				return err
			}
			if command.ID == "" || deref(session.row.DirectedBy) != original || len(session.WorkspaceSnapshots) == 0 {
				t.Fatalf("start %q, director %q, workspace snapshots %d", command.ID, deref(session.row.DirectedBy), len(session.WorkspaceSnapshots))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	otherSession := newID()
	lifecycleSQL(t, e, `INSERT INTO session (id,project_id,directed_by) VALUES ($1,$2,$3)`, otherSession, project, original)
	for _, session := range []string{sid, otherSession} {
		lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,project_id,request_id,text,state)
			VALUES ($1,$2,$3,$2,$2,'queued')`, newID(), session, project)
	}
	if status, reply := toolCall(eid, takenCommand.ID, "queue_list", doc{}); status != 200 ||
		!strings.Contains(string(jsonBytes(reply)), sid) || strings.Contains(string(jsonBytes(reply)), otherSession) {
		t.Fatalf("person-directed self queue: %d %v", status, reply)
	}
	if status, reply := toolCall(eid, takenCommand.ID, "queue_list", doc{"sessionId": otherSession}); status != 403 || reply["message"] != "Session belongs to another agent" {
		t.Fatalf("visible cross-owner queue: %d %v", status, reply)
	}
	lifecycleSQL(t, e, `DELETE FROM queued_message WHERE session_id IN ($1,$2)`, sid, otherSession)
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',started_at=now(),ended_at=now() WHERE id=$1`, eid)
	write(func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		session, err := sessionByID(q, sid)
		if err != nil {
			return err
		}
		run, err := getExecution(q, eid)
		if err != nil {
			return err
		}
		if deref(task.DirectedBy) != original || run.DirectedBy != original || session.DirectedBy != original || task.TakenFrom != nil {
			t.Fatalf("director after dispatch: task=%q run=%q session=%q, want %q and no task take",
				deref(task.DirectedBy), run.DirectedBy, session.DirectedBy, original)
		}
		onSubscriptionHost := *q
		onSubscriptionHost.host = &authHost{HostID: host, Holder: machine}
		person, err := hostAgentPerson(&onSubscriptionHost, run.DirectedBy, run.TakenFrom, run.EffectiveAccount)
		if err != nil || person.Email != original {
			t.Fatalf("subscription host did not keep the run director's tool rights: %v", err)
		}
		_, err = taskContinuationSession(q, task, &run)
		return err
	})

	lifecycleSQL(t, e, `INSERT INTO execution_totals(execution_id,project_id,directed_by,billing_basis,wall_ms,tokens_input,tokens_output)
		VALUES($1,$2,$3,'subscription',37,11,2) ON CONFLICT(execution_id) DO UPDATE
		SET wall_ms=37,tokens_input=11,tokens_output=2`, eid, project, original)
	write(func(q *Request) error {
		for _, check := range []struct {
			person string
			tokens float64
		}{{machine, 13}, {original, 0}} {
			spend, err := q.db().BudgetSpendPerson(q.ctx(), db.BudgetSpendPersonParams{Person: check.person})
			if err != nil || spend.Tokens != check.tokens {
				t.Fatalf("budget tokens for %s = %v, want %v: %v", check.person, spend.Tokens, check.tokens, err)
			}
		}
		return nil
	})

	// Seed retained rows with either the original or the taken conversation director.
	retainedTask := func(director string) (string, string, string) {
		t.Helper()
		task, session, run := newID(), newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by,requested_by,taken_from)
			SELECT $1,title,project_id,'waiting','awaiting result',$3,requested_by,$4 FROM task WHERE id=$2`, task, taskID, machine, original)
		lifecycleSQL(t, e, `INSERT INTO session(id,project_id,task_id,directed_by,payload)
			SELECT $1,project_id,$2,$3,payload-'startRequest' FROM session WHERE id=$4`, session, task, director, sid)
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,session_id,directed_by,account_id,started_at,ended_at,data)
			SELECT $1,kind,state,observation,project_id,$2,$3,$5,account_id,started_at,ended_at,
			data || jsonb_build_object('directedBy',$5::text,'takenFrom',$6::text) FROM execution WHERE id=$4`,
			run, task, session, eid, machine, original)
		return task, session, run
	}
	legacyTask, legacySession, legacyRun := retainedTask(original)
	lifecycleSQL(t, e, `UPDATE execution SET data=data-'effectiveAccount' WHERE id=$1`, legacyRun)
	if _, err := e.ownerStore.pool.Exec(e.ctx, "UPDATE session SET directed_by=$2 WHERE id=$1", legacySession, machine); err == nil ||
		!strings.Contains(err.Error(), "session director is immutable") {
		t.Fatalf("database accepted a director change without recorded placement: %v", err)
	}
	write(func(q *Request) error {
		task, err := taskLoad(q, legacyTask)
		if err != nil {
			return err
		}
		if err := taskRecoveryProblem(q, task, legacyRun, "", "The previous run and session have different directing actors.", recoveryContinuationBlocked); err != nil {
			return err
		}
		if err := wakeTask(q, legacyTask); err != nil {
			return err
		}
		return q.db().TaskWakeFinish(q.ctx(), db.TaskWakeFinishParams{ID: "task:" + legacyTask, Disposition: ptr("continuation prerequisite")})
	})
	settleStartupTasks(e.ctx, e.app)
	runLifecycleWake(t, e, "task:"+legacyTask, time.Now().Add(time.Second))
	var continued, blocked bool
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (
		SELECT 1 FROM execution WHERE task_id=$1 AND session_id=$2 AND directed_by=$3 AND id<>$4
	), EXISTS (SELECT 1 FROM problem WHERE cause=$5 AND state='open')`, legacyTask, legacySession, original, legacyRun,
		taskRecoveryCause(legacyTask, recoveryContinuationBlocked)).Scan(&continued, &blocked)
	if err != nil || !continued || blocked {
		t.Fatalf("legacy recovery: continued=%t blocked=%t err=%v", continued, blocked, err)
	}
	// The hosted tool checks exercise a turn that starts under a machine
	// director. The legacy continuation above starts under its original director.
	workerTask, workerSession, workerPreviousRun := retainedTask(machine)
	write(func(q *Request) error { return wakeTask(q, workerTask) })
	runLifecycleWake(t, e, "task:"+workerTask, time.Now().Add(time.Second))
	var continuation db.TaskAcceptanceExecutionRow
	var command dispatchStartCommand
	write(func(q *Request) error {
		var err error
		continuation, err = q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &workerTask})
		if err != nil {
			return err
		}
		run, err := executionGetAs[dispatchExecution](q, continuation.ID)
		if err != nil {
			return err
		}
		command, err = e.app.startCommand(q, &run, host, &resolvedAccount{
			AccountID: "invented-machine-account", Holder: machine, Binding: ptr("invented-machine-binding"),
		})
		return err
	})
	replayLaunchReceipt(t, e, hostHeaders, host, command.ID, continuation.ID, contract.ReceiptStatusAccepted, "")
	replayLaunchReceipt(t, e, hostHeaders, host, command.ID, continuation.ID, contract.ReceiptStatusStarted, "")
	var start contract.StartPayload
	if err := json.Unmarshal(command.Payload, &start); err != nil || isTrue(start.HideQueueList) || isTrue(start.HideSessionHandoffs) {
		t.Fatalf("machine-directed continuation hid standard worker tools: %v", err)
	}
	if !slices.ContainsFunc(start.FleetOperations, func(raw json.RawMessage) bool {
		return jsonPathString(raw, "name") == "questions_withdraw"
	}) {
		t.Fatal("task continuation has no withdrawal tool")
	}
	for _, operation := range []string{"execution_status", "queue_list", "session_handoffs", "publishing_capabilities", "publishing_ci_recovery"} {
		if status, reply := toolCall(continuation.ID, command.ID, operation, doc{}); status != 200 || reply["error"] != nil {
			t.Fatalf("machine-directed %s: %d %v", operation, status, reply)
		}
	}
	for _, denied := range []struct {
		operation string
		args      doc
		status    int
		message   string
	}{
		{"queue_list", doc{"sessionId": otherSession}, 403, "Session belongs to another agent"},
		{"question_ask", doc{"text": "Invented question", "requestId": "invented-other-task", "blocker": "authority", "taskId": taskID},
			400, "The blocker taskId must match the asking execution's task"},
		{"publishing_report_blocker", doc{"sourceExecutionId": eid, "operation": "status", "reason": "diagnostics_unavailable"},
			403, "A blocker report must come from its source execution"},
		{"system_purge", doc{"preview": true}, 403, "Only the owner may call system_purge"},
	} {
		if status, reply := toolCall(continuation.ID, command.ID, denied.operation, denied.args); status != denied.status ||
			!strings.Contains(fmt.Sprint(reply["message"]), denied.message) {
			t.Fatalf("machine worker fence %s: %d %v", denied.operation, status, reply)
		}
	}
	const questionText, questionRequest = "May this task continue?", "invented-machine-worker-question"
	status, nativeAsk := e.callJSON(t, "POST", contract.RouteProjectOperations.Path, contract.ProjectReceipt{
		HostId: host, ExecutionId: continuation.ID, CommandId: command.ID,
		Delegation: contract.ProjectRequest{Operation: "question_ask", RequestId: questionRequest, ProjectId: project,
			Arguments: contract.ProjectArguments{
				"text": jsonBytes(questionText), "requestId": jsonBytes(questionRequest), "blocker": jsonBytes("authority"),
			}},
	}, hostHeaders)
	if status != 200 || nativeAsk["addressedTo"] != machine {
		t.Fatalf("machine-directed native worker question: %d %v", status, nativeAsk)
	}
	if status, reply := toolCall(continuation.ID, command.ID, "question_ask", doc{
		"text": questionText, "requestId": questionRequest, "blocker": "authority",
	}); status != 200 || reply["error"] != nil || !strings.Contains(string(jsonBytes(reply)), fmt.Sprint(nativeAsk["id"])) {
		t.Fatalf("machine-directed worker question replay: %d %v", status, reply)
	}
	if status, reply := toolCall(continuation.ID, command.ID, "publishing_report_blocker", doc{
		"operation": "status", "reason": "diagnostics_unavailable",
	}); status != 200 || reply["error"] != nil {
		t.Fatalf("machine-directed publishing blocker: %d %v", status, reply)
	}
	machineHeaders := e.ownerHeaders()
	machineHeaders["X-Fleet-Person"] = client
	for op, want := range map[string]int{"queue_list": 200, "session_handoffs": 200, "system_purge": 403} {
		if status, result := e.callJSON(t, "POST", "/api/ops/"+op, doc{"sessionId": workerSession}, machineHeaders); status != want {
			t.Fatalf("direct machine credential %s: %d %v, want %d", op, status, result, want)
		}
	}
	if status, result := e.callJSON(t, "POST", "/api/ops/worker_done",
		doc{"executionId": continuation.ID, "outcome": "succeeded"}, machineHeaders); status != 403 {
		t.Fatalf("direct service credential reported as an execution: %d %v", status, result)
	}
	lifecycleSQL(t, e, `UPDATE execution SET task_id=NULL WHERE id=$1`, continuation.ID)
	if status, reply := toolCall(continuation.ID, command.ID, "queue_list", doc{}); status != 403 {
		t.Fatalf("mismatched project run binding returned %d: %v", status, reply)
	}
	lifecycleSQL(t, e, `UPDATE session SET task_id=NULL WHERE id=$1`, workerSession)
	for _, operation := range []string{"execution_status", "queue_list", "session_handoffs"} {
		if status, reply := toolCall(continuation.ID, command.ID, operation, doc{}); status != 200 || reply["error"] != nil {
			t.Fatalf("machine-directed project conversation %s: %d %v", operation, status, reply)
		}
	}
	lifecycleSQL(t, e, `UPDATE session SET task_id=$2 WHERE id=$1`, workerSession, workerTask)
	lifecycleSQL(t, e, `UPDATE execution SET task_id=$2 WHERE id=$1`, continuation.ID, workerTask)
	code, rpc := e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{
		HostId: host, CommandId: command.ID, ExecutionId: &continuation.ID, AgentToolKey: ptr("invented-worker-done"),
		Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{
			"name": "worker_done", "arguments": doc{"outcome": "succeeded", "summary": "Recovered the task."},
		}}),
	}, hostHeaders)
	if code != 200 || rpc["error"] != nil {
		t.Fatalf("machine continuation could not report its result: %d %v", code, rpc)
	}
	write(func(q *Request) error {
		run, err := getExecution(q, continuation.ID)
		if err != nil {
			return err
		}
		if run.DirectedBy != machine || run.TakenFrom != "" || run.Report == nil || run.Report.Outcome != "succeeded" {
			t.Fatal("resumed execution did not record its own result under the machine director")
		}
		return nil
	})

	replyTask, replySession, _ := retainedTask(original)
	question := newID()
	write(func(q *Request) error {
		_, err := askQuestionAs(q, questionAsk{ID: question, TaskID: replyTask, ProjectID: project, Kind: "operator_decision",
			Options: jsonBytes([]string{"Continue", "Stop"}), Text: "Should the worker continue?"})
		return err
	})
	e.opInto(t, "question_answer", doc{"questionId": question, "answer": "Continue"}, e.ownerHeaders(), &map[string]any{})
	runLifecycleWake(t, e, "reply:"+question, time.Now().Add(time.Second))
	var director string
	err = e.ownerStore.pool.QueryRow(e.ctx, `SELECT e.directed_by FROM execution e JOIN message m ON m.execution_id=e.id
		WHERE m.request_id=$1 AND e.session_id=$2`, "reply:"+question, replySession).Scan(&director)
	if err != nil || director != original {
		t.Fatalf("legacy answer delivered under %q, want %q: %v", director, original, err)
	}

	var reassigned contract.TaskDetail
	e.opInto(t, "task_take", doc{"taskId": taskID}, e.ownerHeaders(), &reassigned)
	if deref(reassigned.DirectedBy) != testOwnerEmail || deref(reassigned.TakenFrom) != original {
		t.Fatalf("explicit task take: director=%v takenFrom=%v", reassigned.DirectedBy, reassigned.TakenFrom)
	}
	write(func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		run, err := getExecution(q, eid)
		if err != nil {
			return err
		}
		session, err := taskContinuationSession(q, task, &run)
		if err != nil || session.ID != sid || session.DirectedBy != original || run.DirectedBy != original {
			t.Fatalf("continuation after task take: session=%+v error=%v", session, err)
		}
		return nil
	})
	lifecycleSQL(t, e, `UPDATE service_grant SET expires_at=now()-interval '1 minute' WHERE name=$1`, machine)
	write(func(q *Request) error {
		task, err := taskLoad(q, workerTask)
		if err != nil {
			return err
		}
		run, err := getExecution(q, workerPreviousRun)
		if err != nil {
			return err
		}
		_, err = taskContinuationSession(q, task, &run)
		var refused *HTTPError
		if !errors.As(err, &refused) || refused.Code != 409 || !strings.Contains(refused.Msg, "director access is unavailable or revoked") {
			t.Fatalf("an expired machine grant allowed continuation: %v", err)
		}
		return nil
	})
	lifecycleSQL(t, e, `UPDATE service_grant SET expires_at=now()+interval '1 hour' WHERE name=$1`, machine)

	directTask := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,directed_by,requested_by)
		VALUES($1,'Already machine-directed',$2,'queued',$3,$3)`, directTask, project, machine)
	if err := e.app.taskAutoStart(e.ctx); err != nil {
		t.Fatal(err)
	}
	write(func(q *Request) error {
		run, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &directTask})
		if err != nil {
			return err
		}
		s, err := sessionByID(q, deref(run.SessionID))
		if err != nil {
			return err
		}
		if s.DirectedBy != machine || deref(run.DirectedBy) != machine {
			t.Fatalf("machine autostart: run=%q session=%q, want %q", deref(run.DirectedBy), s.DirectedBy, machine)
		}
		return nil
	})
}

// Autostart must not run queued work under a replacement principal after revocation.
func TestTaskAutostartWaitsForProjectPermission(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := "desiign"
	lifecycleSQL(t, e, "UPDATE person SET roles=ARRAY['viewer'] WHERE email='member@trial.test'")
	for _, director := range []string{"fleet-machine-revoked", "revoked@trial.test", "outsider@trial.test", "member@trial.test"} {
		task := newID()
		lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,directed_by)
			VALUES($1,'Unavailable authority',$2,'queued',$3)`, task, project, director)
		if err := e.app.taskAutoStart(e.ctx); err != nil {
			t.Fatal(err)
		}
		var reason string
		var executions int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(wait_reason, ''),
			(SELECT count(*) FROM execution WHERE task_id=$1) FROM task WHERE id=$1`, task).Scan(&reason, &executions); err != nil {
			t.Fatal(err)
		}
		if reason != "permission" || executions != 0 {
			t.Fatalf("%s: wait = %q, started %d executions", director, reason, executions)
		}
	}
}

func assertTaskRecoveryProblem(t *testing.T, e *testCoordEnv, taskID, kind, reason string) string {
	t.Helper()
	var problemID, body string
	var questions, count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id,text,count,
		(SELECT count(*) FROM question WHERE task_id=$2 AND state='open' AND options='["fail task"]'::jsonb)
		FROM problem WHERE cause=$1 AND state='open'`, taskRecoveryCause(taskID, kind), taskID).Scan(&problemID, &body, &count, &questions); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, reason) || questions != 0 || count != 1 {
		t.Fatalf("problem=%q, occurrences=%d, fail-only questions=%d, want a single incident containing %q", body, count, questions, reason)
	}
	return problemID
}

func TestTaskTechnicalRecoveryRouting(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name, update, kind, reason string
	}{
		{"revoked director", "", recoveryContinuationBlocked, "director access is unavailable or revoked"},
		{"task guard", "", recoveryContinuationBlocked, "task or project scope"},
		{"project guard", "project_id='invented-other-project'", recoveryContinuationBlocked, "task or project scope"},
		{"unknown outcome", "state='failed',observation='unconfirmed',problem='unknown:abandoned'", "abandoned", "outcome is unknown"},
		{"confirmed work failure", `data='{"report":{"outcome":"failed"}}'`, "worker_incomplete", "reported that the task is incomplete"},
		{"failed run", "state='failed'", "run_failed", "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskID, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, taskID, sid, run, "succeeded")
			switch tc.name {
			case "revoked director":
				lifecycleSQL(t, e, "UPDATE session SET director_access_revoked_at=now() WHERE id=$1", sid)
			case "task guard":
				lifecycleSQL(t, e, "UPDATE session SET task_id=NULL WHERE id=$1", sid)
			default:
				lifecycleSQL(t, e, "UPDATE execution SET "+tc.update+" WHERE id=$1", run)
			}
			h := e.ownerHeaders()
			legacy := ""
			if tc.kind != "" {
				legacy = newID()
				data := questionData{Idle: true}
				if !slices.Contains([]string{"abandoned", "run_failed", "worker_incomplete"}, tc.kind) {
					data.TaskRecovery = tc.kind
				}
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					_, err := askQuestionAs(q, questionAsk{ID: legacy, Kind: "operator_decision", TaskID: taskID, ExecutionID: &run,
						SessionID: &sid, AskedBy: ptr("fleet"), Options: jsonBytes([]string{idleFail, idleOfferRetainedResult}), Data: jsonBytes(data), Text: tc.reason})
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "revoked director" {
				e.opInto(t, "task_update", doc{"taskId": taskID, "action": "pause"}, h, &contract.TaskDetail{})
				settleStartupTasks(e.ctx, e.app)
				runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
				var held contract.TaskDetail
				e.opInto(t, "task_get", doc{"taskId": taskID}, h, &held)
				if held.State != "paused" || len(held.Executions) != 1 {
					t.Fatalf("technical recovery disturbed an explicit hold: %+v", held.NextAction)
				}
				e.opInto(t, "task_update", doc{"taskId": taskID, "action": "resume"}, h, &contract.TaskDetail{})
			}

			var first string
			for range 2 {
				settleStartupTasks(e.ctx, e.app)
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, taskID) }); err != nil {
					t.Fatal(err)
				}
				runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
				var detail contract.TaskDetail
				e.opInto(t, "task_get", doc{"taskId": taskID}, h, &detail)
				got := assertTaskRecoveryProblem(t, e, taskID, tc.kind, tc.reason)
				if first != "" && got != first {
					t.Fatalf("restart/replay replaced Problem %s with %s", first, got)
				}
				first = got
				for _, question := range detail.Questions {
					if tc.kind == recoveryContinuationBlocked && question.State == "open" {
						t.Fatalf("blocked continuation opened a question: %+v", question)
					}
					if question.Id == legacy && question.State != "withdrawn" {
						t.Fatalf("legacy prompt has no audited replacement: %+v", question)
					}
				}
				if len(detail.Executions) != 1 {
					t.Fatalf("blocked recovery admitted another execution: %+v", detail.Executions)
				}
			}
			var audits int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log
				WHERE target=$1 AND field='state' AND payload->>'reason' LIKE 'Technical recovery moved to P-%'`,
				"question:"+legacy).Scan(&audits); err != nil || audits != 1 {
				t.Fatalf("want one audited replacement, got %d, %v", audits, err)
			}

		})
	}

	t.Run("duty controls and people inbox", func(t *testing.T) {
		const bot, dutyRun, otherRun = "recovery-duty", "duty-run", "other-run"
		lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ($1,'fleet',$2,1)`, bot, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you,duty)
			VALUES ($1,1,'Duty','Recovery','pm','','','','UTC',true,'{"problems":{"system":true}}')`, bot)
		lifecycleSQL(t, e, `INSERT INTO execution (id, kind, state, observation, bot_id, directed_by)
			VALUES ($1,'agent_run','running','confirmed',$3,$4),($2,'agent_run','running','confirmed',NULL,$4)`, dutyRun, otherRun, bot, testOwnerEmail)
		taskID, sid, run := newID(), newID(), newID()
		lifecycleTask(t, e, taskID, sid, run, "succeeded")
		acceptTaskID, acceptSession, acceptRun := newID(), newID(), newID()
		lifecycleTask(t, e, acceptTaskID, acceptSession, acceptRun, "succeeded")
		lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, acceptRun)
		h := e.ownerHeaders()
		var acceptance contract.TaskDetail
		e.opInto(t, "task_request_acceptance", doc{"taskId": acceptTaskID}, h, &acceptance)
		if acceptance.DeliveredResult == nil {
			t.Fatal("external result missing from the task")
		}
		var human []string
		for _, decision := range []string{"product", "only-you", "authority"} {
			id := newID()
			human = append(human, id)
			lifecycleSQL(t, e, `INSERT INTO question (id,kind,state,text,asked_by,data)
				VALUES($1,'operator_decision','open','Human choice','fleet',jsonb_build_object('escalation',$2::text))`, id, decision)
		}
		legacy := newID()
		lifecycleSQL(t, e, `INSERT INTO question (id,kind,state,task_id,session_id,execution_id,text,asked_by,data)
			VALUES($1,'operator_decision','open',$2,$3,$4,'Retained result needs recovery','fleet',
			'{"idle":true,"taskRecovery":"continuation_blocked"}')`, legacy, taskID, sid, run)
		inbox := func() {
			t.Helper()
			var questions contract.QuestionsListReply
			var home contract.HomeViewReply
			e.opInto(t, "questions_list", doc{"state": "open", "forPeople": true}, h, &questions)
			e.opInto(t, "home_view", doc{}, h, &home)
			for _, rows := range [][]contract.QuestionRow{questions.Questions, home.Questions} {
				for _, id := range human {
					if !slices.ContainsFunc(rows, func(row contract.QuestionRow) bool { return row.Id == id }) {
						t.Fatalf("human question %s missing from inbox", id)
					}
				}
				if slices.ContainsFunc(rows, func(row contract.QuestionRow) bool { return row.Id == legacy }) {
					t.Fatal("legacy technical card appeared in a people inbox")
				}
			}
		}
		inbox()
		lifecycleSQL(t, e, "UPDATE session SET director_access_revoked_at=now() WHERE id=$1", sid)
		settleStartupTasks(e.ctx, e.app)
		runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
		inbox()
		problem := assertTaskRecoveryProblem(t, e, taskID, recoveryContinuationBlocked, "director access is unavailable or revoked")
		recover := func(caller, id, action string, want int) contract.ProblemRecoverReply {
			t.Helper()
			var result any
			err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				q.person = &Person{Email: testOwnerEmail, Owner: true}
				if caller != "" {
					q.agent = "execution:" + caller
				}
				var err error
				result, err = e.app.runOp(q, "problem_recover", jsonBytes(doc{"id": id, "action": action, "reason": "Verified local fixture evidence"}), nil)
				return err
			})
			if want != 200 {
				var rejected *HTTPError
				if !errors.As(err, &rejected) || rejected.Code != want {
					t.Fatalf("%s by %s: want %d, got %v", action, caller, want, err)
				}
				return contract.ProblemRecoverReply{}
			}
			if err != nil {
				t.Fatalf("%s by %s: %v", action, caller, err)
			}
			return result.(contract.ProblemRecoverReply)
		}
		recover("", problem, "fail", 403)
		recover(otherRun, problem, "fail", 403)
		recover(dutyRun, problem, "retry", 409)
		e.opInto(t, "task_update", doc{"taskId": taskID, "action": "pause"}, h, &contract.TaskDetail{})
		recover(dutyRun, problem, "fail", 409)
		e.opInto(t, "task_update", doc{"taskId": taskID, "action": "resume"}, h, &contract.TaskDetail{})
		lifecycleSQL(t, e, `UPDATE task SET expected_outcome='Landing: wait — live check: verify production' WHERE id=$1`, taskID)
		recover(dutyRun, problem, "offer", 409)
		lifecycleSQL(t, e, "UPDATE task SET expected_outcome=NULL WHERE id=$1", taskID)
		offered := recover(dutyRun, problem, "offer", 200)
		if offered.QuestionId != nil || offered.Problem.State != "closed" {
			t.Fatalf("unexpected question or unsettled Problem: %+v", offered)
		}
		var delivered contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": taskID}, h, &delivered)
		if delivered.DeliveredResult == nil || deref(delivered.DeliveredResult.ExecutionId) != run || !delivered.DeliveredResult.CanSettle {
			t.Fatalf("exact retained result missing from Delivered: %+v", delivered.DeliveredResult)
		}
		var qrows contract.QuestionsListReply
		e.opInto(t, "questions_list", doc{"taskId": taskID, "state": "open", "forPeople": true}, h, &qrows)
		if len(qrows.Questions) != 0 {
			t.Fatalf("Delivered result leaked into people inbox: %+v", qrows)
		}

		taskID, sid, run = newID(), newID(), newID()
		lifecycleTask(t, e, taskID, sid, run, "failed")
		settleStartupTasks(e.ctx, e.app)
		problem = assertTaskRecoveryProblem(t, e, taskID, "run_failed", "failed")
		checkRetry := func(status, reason string) {
			t.Helper()
			var result any
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				q.person = &Person{Email: testOwnerEmail, Owner: true}
				q.agent = "execution:" + dutyRun
				var err error
				result, err = e.app.runOp(q, "problem_get", jsonBytes(doc{"id": problem}), nil)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			recovery := result.(contract.ProblemGetReply).Recovery
			if recovery == nil || !slices.ContainsFunc(recovery.Actions, func(action contract.ProblemRecoveryAction) bool {
				return action.Action == "retry" && action.Status == status && deref(action.Reason) == reason
			}) {
				t.Fatalf("want retry %s with reason %q, got %+v", status, reason, recovery)
			}
		}
		checkRetry("eligible", "")
		var budgetExists bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT EXISTS (SELECT 1 FROM task_recovery WHERE task_id=$1)", taskID).
			Scan(&budgetExists); err != nil || budgetExists {
			t.Fatalf("eligibility read must leave the unused budget intact: exists=%t, err=%v", budgetExists, err)
		}
		retried := recover(dutyRun, problem, "retry", 200)
		if retried.ExecutionId == nil {
			t.Fatal("bounded recovery did not return the new execution")
		}
		var director, session string
		var turns int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT x.directed_by,x.session_id,r.turns FROM execution x
			JOIN task_recovery r ON r.execution_id=x.id WHERE x.id=$1`, *retried.ExecutionId).Scan(&director, &session, &turns); err != nil ||
			director != testOwnerEmail || session != sid || turns != 1 {
			t.Fatalf("retry changed authority, session or budget: %s, %s, %d, %v", director, session, turns, err)
		}
		recover(dutyRun, problem, "retry", 409)
		lifecycleSQL(t, e, "UPDATE execution SET state='failed' WHERE id=$1", *retried.ExecutionId)
		settleStartupTasks(e.ctx, e.app)
		var reopened int
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT reopened FROM problem WHERE id=$1 AND state='open'", problem).Scan(&reopened); err != nil || reopened != 1 {
			t.Fatalf("the new failure did not reopen the same Problem: %d, %v", reopened, err)
		}
		checkRetry("blocked", "The recovery turn ended without new verified progress.")
		recover(dutyRun, problem, "retry", 409) // second turn needs verified progress
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', observation='confirmed', ended_at=now(),
			data='{"report":{"outcome":"failed"}}' WHERE id=$1`, *retried.ExecutionId)
		settleStartupTasks(e.ctx, e.app)
		problem = assertTaskRecoveryProblem(t, e, taskID, "worker_incomplete", "reported that the task is incomplete")
		checkRetry("blocked", "The recovery turn ended without new verified progress.")
		recover(dutyRun, problem, "offer", 409)
		stale := newID()
		lifecycleSQL(t, e, `INSERT INTO question (id,kind,project_id,text,asked_by,data)
			SELECT $1,'operator_decision',project_id,'Retry the failed turn','fleet',
			       jsonb_build_object('stallEscalation',true,'escalation','work-stall','problemId',id)
			FROM problem WHERE id=$2`, stale, problem)
		failed := recover(dutyRun, problem, "fail", 200)
		var detail contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": taskID}, h, &detail)
		if detail.State != "failed" || failed.Problem.State != "closed" || failed.Problem.Note != "Verified local fixture evidence" {
			t.Fatalf("idle failure or its reason was not retained: %s, %+v", detail.State, failed.Problem)
		}
		e.opInto(t, "questions_list", doc{"questionId": stale}, h, &qrows)
		if len(qrows.Questions) != 1 || qrows.Questions[0].State != "withdrawn" {
			t.Fatalf("duty failure left its generated recovery decision open: %+v", qrows)
		}
		if slices.ContainsFunc(detail.Questions, func(question contract.QuestionRow) bool {
			return question.State == "open"
		}) {
			t.Fatalf("blocked technical recovery created a new decision: %+v", detail.Questions)
		}
		inbox()

		for _, tc := range []struct {
			name, receipt, refusal string
		}{
			{name: "clean"},
			{"delivery proof", `INSERT INTO task_delivery_result(task_id,proof,verification_key) VALUES($1,'{}','fixture-proof')`, "scoped delivery evidence"},
			{"forge receipt", `INSERT INTO audit_log(id,target,field,actor,value)
				VALUES('fixture-review','forge:fixture','code-review','fixture',jsonb_build_object('taskId',$1::text))`, "scoped delivery evidence"},
			{"unreconciled replay", `INSERT INTO problem(id,cause,source,text)
				VALUES('fixture-replay','problem:task-recovery:'||$1||':reply','task-recovery','Unreconciled reply')`, "unreconciled receipt"},
		} {
			t.Run("abandoned "+tc.name, func(t *testing.T) {
				id, session, abandoned := newID(), newID(), newID()
				lifecycleTask(t, e, id, session, abandoned, "failed")
				lifecycleSQL(t, e, `UPDATE execution SET observation='unconfirmed',problem='unknown:abandoned',ended_at=now() WHERE id=$1`, abandoned)
				settleStartupTasks(e.ctx, e.app)
				incident := assertTaskRecoveryProblem(t, e, id, "abandoned", "outcome is unknown")
				if tc.receipt != "" {
					lifecycleSQL(t, e, tc.receipt, id)
				}
				var result any
				const retryReason = "Verified zero external side effects in retained fixture receipts"
				err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
					q.person = &Person{Email: testOwnerEmail, Owner: true}
					q.agent = "execution:" + dutyRun
					var err error
					result, err = e.app.runOp(q, "problem_recover", jsonBytes(doc{"id": incident, "action": "retry", "reason": retryReason}), nil)
					return err
				})
				var executions, audits int
				if readErr := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
					(SELECT count(*) FROM execution WHERE task_id=$1),
					(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='recovery' AND value='"retry"' AND payload->>'reason' LIKE '%'||$2||'%')`,
					id, retryReason).Scan(&executions, &audits); readErr != nil {
					t.Fatal(readErr)
				}
				if tc.refusal != "" {
					var refused *HTTPError
					if !errors.As(err, &refused) || refused.Code != 409 || !strings.Contains(refused.Msg, tc.refusal) || executions != 1 || audits != 0 {
						t.Fatalf("want 409 %q with no retry, got %v, executions=%d, audits=%d", tc.refusal, err, executions, audits)
					}
					assertTaskRecoveryProblem(t, e, id, "abandoned", "outcome is unknown")
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				retry := result.(contract.ProblemRecoverReply)
				if retry.ExecutionId == nil || retry.Problem.State != "closed" || retry.Problem.Note != retryReason || executions != 2 || audits != 1 {
					t.Fatalf("want one audited retry and closed Problem, got %+v, executions=%d, audits=%d", retry, executions, audits)
				}
				var originalObservation, retrySession, retryDirector string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT old.observation, retry.session_id, retry.directed_by
					FROM execution old CROSS JOIN execution retry WHERE old.id=$1 AND retry.id=$2`, abandoned, *retry.ExecutionId).
					Scan(&originalObservation, &retrySession, &retryDirector); err != nil ||
					originalObservation != "unconfirmed" || retrySession != session || retryDirector != testOwnerEmail {
					t.Fatalf("retry changed retained observation, session or director: %s, %s, %s (%v)", originalObservation, retrySession, retryDirector, err)
				}
			})
		}

		var prerequisite, blockedTask contract.TaskDetail
		e.opInto(t, "task_create", doc{"title": "Prerequisite"}, h, &prerequisite)
		e.opInto(t, "task_create", doc{"title": "Dependent", "dependsOn": []string{prerequisite.Id}}, h, &blockedTask)
		lifecycleSQL(t, e, "UPDATE task SET state='failed' WHERE id=$1", prerequisite.Id)
		dependencyCard := newID()
		lifecycleSQL(t, e, `INSERT INTO question (id,kind,state,task_id,text,asked_by,data)
			VALUES ($1,'operator_decision','open',$2,'Dependency needs recovery','fleet','{"idle":true,"taskRecovery":"dependency"}')`,
			dependencyCard, blockedTask.Id)
		settleStartupTasks(e.ctx, e.app)
		runLifecycleWake(t, e, "task:"+blockedTask.Id, time.Now().Add(time.Second))
		problem = assertTaskRecoveryProblem(t, e, blockedTask.Id, "dependency", "required task failed")
		recover(dutyRun, problem, "retry", 409)
		recover(dutyRun, problem, "fail", 200)
		var edge bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM task_dependency
			WHERE task_id=$1 AND depends_on_task_id=$2 AND kind='blocks')`, blockedTask.Id, prerequisite.Id).Scan(&edge); err != nil || !edge {
			t.Fatalf("recovery removed the dependency: %v, %v", edge, err)
		}
	})
}

func TestTaskReplyWithConflictingReceiptDoesNotReplay(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sid, run, qid := newID(), newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "succeeded")
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		_, err := askQuestionAs(q, questionAsk{ID: qid, Kind: "agent_question", Text: "Which target?", TaskID: taskID,
			SessionID: &sid, ExecutionID: &run, AskedBy: ptr("execution:" + run)})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	h := e.ownerHeaders()
	answer := func() {
		e.opInto(t, "question_answer", doc{"questionId": qid, "answer": "Use the existing target"}, h, &contract.QuestionRow{})
	}
	answer()
	lifecycleSQL(t, e, `INSERT INTO queued_message (id,session_id,task_id,request_id,text,state)
		VALUES ($1,$2,$3,$4,'an incompatible cancelled receipt','cancelled')`, newID(), sid, taskID, "reply:"+qid)
	runLifecycleWake(t, e, "reply:"+qid, time.Now().Add(time.Second))
	first := assertTaskRecoveryProblem(t, e, taskID, "reply", "incompatible or cancelled message")
	for pass := range 2 {
		answer()
		settleStartupTasks(e.ctx, e.app)
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, taskID) }); err != nil {
			t.Fatal(err)
		}
		runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
		if pass == 0 {
			if got := assertTaskRecoveryProblem(t, e, taskID, "reply", "incompatible or cancelled message"); got != first {
				t.Fatalf("answer replay replaced the Problem: %s -> %s", first, got)
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				return problemClose(q, taskRecoveryCause(taskID, "reply"))
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	var executions, sent int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE task_id=$1),
		(SELECT count(*) FROM message WHERE request_id=$2)`, taskID, "reply:"+qid).Scan(&executions, &sent); err != nil || executions != 1 || sent != 0 {
		t.Fatalf("conflicting receipt replay: %d runs, %d messages, err=%v", executions, sent, err)
	}
}

func TestTaskDependencyWake(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "desiign"
	h := e.ownerHeaders()
	member := e.ownerHeaders()
	member["X-Fleet-Person"] = "member@trial.test"
	var dependent, first, second contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Waiting work", "projectId": project}, h, &dependent)
	lifecycleSQL(t, e, "UPDATE task SET state='in_progress' WHERE id=$1", dependent.Id)
	e.opInto(t, "task_create", doc{"title": "First blocker", "projectId": project, "blocksTaskId": dependent.Id}, member, &first)
	e.opInto(t, "task_create", doc{"title": "Second blocker", "projectId": project, "blocksTaskId": dependent.Id}, h, &second)
	runLifecycleWake(t, e, "task:"+dependent.Id, time.Now().Add(time.Second))
	complete := func(blocker string) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			_, err := taskTransition(q, blocker, "accepted", "")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(time.Second)
		runLifecycleWake(t, e, "blocker:"+blocker, at)
		runLifecycleWake(t, e, "task:"+dependent.Id, at)
	}
	check := func(want string) {
		t.Helper()
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			task, err := taskLoad(q, dependent.Id)
			if err != nil {
				return err
			}
			if deref(task.WaitReason) != want {
				return fmt.Errorf("wait reason %q, want %q", deref(task.WaitReason), want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check("dependency")
	complete(first.Id)
	check("dependency")
	complete(second.Id)
	check("")
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		_, err := q.db().TaskRecoveryGet(q.ctx(), dependent.Id)
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("dependency completion created an unrelated recovery episode: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var waived contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Failed dependency", "projectId": project, "blocksTaskId": dependent.Id}, h, &waived)
	e.opInto(t, "task_update", doc{"taskId": waived.Id, "action": "cancel"}, h, &waived)
	at := time.Now().Add(time.Second)
	runLifecycleWake(t, e, "blocker:"+waived.Id, at)
	runLifecycleWake(t, e, "task:"+dependent.Id, at)
	cause := taskRecoveryCause(dependent.Id, "dependency")
	assertTaskRecoveryProblem(t, e, dependent.Id, "dependency", "A required task failed")
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		q.person, q.agent = q.peopleSnapshot().person("outsider@trial.test"), "execution:dependency-fixture"
		err := resolveTaskDependency(q, dependent.Id, waived.Id, "")
		var denied *HTTPError
		if !errors.As(err, &denied) || denied.Code != 403 {
			t.Fatalf("out-of-project dependency waiver returned %v", err)
		}
		q.person = q.peopleSnapshot().person(member["X-Fleet-Person"])
		return resolveTaskDependency(q, dependent.Id, waived.Id, "")
	}); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+dependent.Id, time.Now().Add(time.Second))
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		open, err := q.db().ProblemIsOpen(q.ctx(), cause)
		if err == nil && open {
			return fmt.Errorf("obsolete dependency Problem still owns the task after waiver")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// The task wake can be rebuilt after restart even when a handoff blocks progress.
// It retires the offer for the nested diagnostic and leaves the handoff for its owner.
func TestTaskAcceptanceReconcilesAncillaryOffer(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sid, worker := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, worker, "succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"failed"}}' WHERE id=$1`, worker)
	pipeline, step, diagnostic := newID(), newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,task_id,parent_execution_id,observation)
		VALUES($1,'pipeline_run','succeeded',$3,$4,'confirmed'),
		      ($2,'pipeline_step','succeeded',$3,$1,'confirmed')`, pipeline, step, taskID, worker)
	lifecycleSQL(t, e, `INSERT INTO artifact(id,scope,content_hash,size,media_type,name,task_id,execution_id,state)
		VALUES($1,'prod','baseline',1,'application/json','output.json',$2,$3,'stored')`, diagnostic, taskID, step)
	offer, handoff := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,execution_id,asked_by,text,data)
		VALUES($1,'acceptance',$2,$3,'fleet','Accept the diagnostic',jsonb_build_object('artifactIds',jsonb_build_array($4::text)))`,
		offer, taskID, step, diagnostic)

	status, _ := e.callJSON(t, "POST", "/api/ops/questions_answer", doc{"questionId": offer, "answer": "accepted"}, e.ownerHeaders())
	if status != 409 {
		t.Fatalf("stale offer accepted with status %d", status)
	}
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,execution_id,asked_by,text,data)
		VALUES($1,'agent_question',$2,$3,'execution:'||$3,'Continue in the delivery repository','{}')`, handoff, taskID, worker)
	if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	var state, handoffState string
	var wakes, auditRows, openAcceptances int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.state,h.state,
		(SELECT count(*) FROM task_wake WHERE id='task:'||q.task_id),
		(SELECT count(*) FROM audit_log WHERE target='question:'||q.id AND value='"withdrawn"'),
		(SELECT count(*) FROM question a WHERE a.task_id=q.task_id AND a.kind='acceptance' AND a.state='open')
		FROM question q JOIN question h ON h.id=$2 WHERE q.id=$1`, offer, handoff).Scan(&state, &handoffState, &wakes, &auditRows, &openAcceptances); err != nil {
		t.Fatal(err)
	}
	if state != "withdrawn" || handoffState != "open" || wakes != 1 || auditRows != 1 || openAcceptances != 0 {
		t.Fatalf("offer=%s handoff=%s wakes=%d audit=%d open offers=%d", state, handoffState, wakes, auditRows, openAcceptances)
	}

	// A new successful delivery has its own report and artifact. The diagnostic stays historical.
	lifecycleSQL(t, e, `UPDATE question SET state='answered',answer='Continue' WHERE id=$1`, handoff)
	delivery, artifact := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,task_id,session_id,observation,ended_at,data)
		VALUES($1,'agent_run','succeeded',$2,$3,'confirmed',now(),'{"report":{"outcome":"succeeded"}}')`, delivery, taskID, sid)
	lifecycleSQL(t, e, `INSERT INTO artifact(id,scope,content_hash,size,media_type,name,task_id,execution_id,state)
		VALUES($1,'prod','delivery',1,'text/plain','delivery.txt',$2,$3,'stored')`, artifact, taskID, delivery)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		_, err := settleTask(q, taskID, "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	directStale := newID()
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,execution_id,asked_by,text,data)
		VALUES($1,'acceptance',$2,$3,'fleet','Accept the diagnostic',jsonb_build_object('artifactIds',jsonb_build_array($4::text)))`,
		directStale, taskID, step, diagnostic)
	var first, repeated contract.TaskDetail
	for _, out := range []*contract.TaskDetail{&first, &repeated} {
		e.opInto(t, "task_request_acceptance", doc{"taskId": taskID}, e.ownerHeaders(), out)
	}
	if first.DeliveredResult == nil || repeated.DeliveredResult == nil || first.DeliveredResult.ResultId != repeated.DeliveredResult.ResultId {
		t.Fatalf("direct request replay changed the retained offer: %+v, %+v", first.DeliveredResult, repeated.DeliveredResult)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.state,
		(SELECT count(*) FROM audit_log WHERE target='question:'||q.id AND value='"withdrawn"')
		FROM question q WHERE q.id=$1`, directStale).Scan(&state, &auditRows); err != nil || state != "withdrawn" || auditRows != 1 {
		t.Fatalf("direct request withdrawal: state=%s audit=%d err=%v", state, auditRows, err)
	}
	if result := repeated.DeliveredResult; deref(result.ExecutionId) != delivery || !slices.Equal(result.ArtifactIds, []string{artifact}) {
		t.Fatalf("expected the delivered result, got %+v", result)
	}
}

// A worker that a director's run starts for a task from its own conversation is the task's primary work:
// its parent is not work of the task. A run that the worker itself starts inside the task stays ancillary.
func TestTaskAcceptanceOffersDirectorStartedWorker(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sid, worker := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, worker, "succeeded")
	botSession, botRun, artifact := newID(), newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO session(id,directed_by) VALUES($1,$2)", botSession, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id) VALUES($1,'agent_run','succeeded','confirmed',$2)`, botRun, botSession)
	lifecycleSQL(t, e, `UPDATE session SET created_by_execution_id=$2 WHERE id=$1`, sid, botRun)
	lifecycleSQL(t, e, `UPDATE execution SET parent_execution_id=$2,data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, worker, botRun)
	lifecycleSQL(t, e, `INSERT INTO artifact(id,scope,content_hash,size,media_type,name,task_id,execution_id,state)
		VALUES($1,'prod','delivery',1,'text/plain','delivery.txt',$2,$3,'stored')`, artifact, taskID, worker)
	offered := func() *contract.TaskDeliveredResult {
		t.Helper()
		if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
		return deliveredResultFixture(t, e, taskID)
	}
	automatic := offered()
	if automatic == nil || deref(automatic.ExecutionId) != worker {
		t.Fatalf("expected the automatic offer of the worker result, got %+v", automatic)
	}
	var direct contract.TaskDetail
	e.opInto(t, "task_request_acceptance", doc{"taskId": taskID}, e.ownerHeaders(), &direct)
	if direct.DeliveredResult == nil || direct.DeliveredResult.ResultId != automatic.ResultId {
		t.Fatalf("direct request did not return the worker offer: %+v", direct.DeliveredResult)
	}

	// The worker's own child session carries the task and a later successful report; it is not the task result.
	childSession, child, childOffer := newID(), newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO session(id,task_id,directed_by,created_by_execution_id) VALUES($1,$2,$3,$4)", childSession, taskID, testOwnerEmail, worker)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,parent_execution_id,ended_at,data)
		VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now(),'{"report":{"outcome":"succeeded"}}')`, child, taskID, childSession, worker)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,execution_id,asked_by,text,data)
		VALUES($1,'acceptance',$2,$3,'fleet','Accept the review','{}')`, childOffer, taskID, child)
	remaining := offered()
	if remaining == nil || remaining.ResultId != automatic.ResultId {
		t.Fatalf("expected only the worker offer, got %+v", remaining)
	}
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM question WHERE id=$1", childOffer).Scan(&state); err != nil || state != "withdrawn" {
		t.Fatalf("child offer: state=%s err=%v", state, err)
	}
}

// A task-owned pipeline offers the verified canonical artifact through its run.
// A successful step alone, missing copy evidence, or a changed binding is insufficient.
func TestTaskAcceptancePrimaryPipelineResult(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO store (id,host_id,bucket,endpoint,state) VALUES ('pipeline-results','fixture','fleet','http://127.0.0.1','reachable')`)
	digest := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, state, observation string
		verified, changed        bool
	}{
		{"verified result", "succeeded", "confirmed", true, false},
		{"failed run", "failed", "confirmed", true, false},
		{"unconfirmed run", "succeeded", "unconfirmed", true, false},
		{"unverified result", "succeeded", "confirmed", false, false},
		{"changed result", "succeeded", "confirmed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, pipeline, earlier, final, artifact := newID(), newID(), newID(), newID(), newID()
			lifecycleSQL(t, e, `INSERT INTO task(id,title,state,completion_requirements)
				VALUES($1,$1,'in_progress','{"artifacts":["output.json"]}')`, task)
			boundHash := digest
			if tc.changed {
				boundHash = strings.Repeat("b", 64)
			}
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,task_id,observation,ended_at,data)
				VALUES($1,'pipeline_run',$3,$2,$4,now(),jsonb_build_object('canonicalResult',jsonb_build_object(
					'stepId','result','producerExecutionId',$5::text,'artifact',jsonb_build_object('artifactId',$6::text,'sha256',$7::text))))`,
				pipeline, task, tc.state, tc.observation, final, artifact, boundHash)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,task_id,parent_execution_id,step_id,observation)
				VALUES($1,'pipeline_step','succeeded',$3,$4,'diagnostic','confirmed'),
				      ($2,'pipeline_step','succeeded',$3,$4,'result','confirmed')`, earlier, final, task, pipeline)
			lifecycleSQL(t, e, `INSERT INTO pipeline_run(run_id,definition_sha256,revision) VALUES($1,$2,1)`, pipeline, digest)
			lifecycleSQL(t, e, `INSERT INTO pipeline_step(run_id,step_index,step_id,definition_sha256,activation,ref_mode,ref_execution_id,
				ref_source_run_id,ref_source_step_id,ref_source_step_index,ref_source_definition_sha256,output_artifact_id)
				VALUES($1,0,'diagnostic',$2,'selected','fresh',$3,$1,'diagnostic',0,$2,NULL),
				      ($1,1,'result',$2,'selected','fresh',$4,$1,'result',1,$2,$5)`, pipeline, digest, earlier, final, artifact)
			lifecycleSQL(t, e, `INSERT INTO artifact(id,scope,content_hash,size,media_type,name,execution_id,state)
				VALUES($1,'prod',$4,1,'application/json','output.json',$2,'stored'),
				      ($3,'prod',$4,1,'application/json','output.json',$5,'stored')`, artifact, final, newID(), digest, earlier)
			if tc.verified {
				lifecycleSQL(t, e, `INSERT INTO artifact_copy(artifact_id,store_id,state,verified_at) VALUES($1,'pipeline-results','verified',now())`, artifact)
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, task) }); err != nil {
				t.Fatal(err)
			}
			runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
			offer := deliveredResultFixture(t, e, task)
			if tc.name != "verified result" {
				if offer != nil {
					t.Fatalf("ineligible pipeline offered: %+v", offer)
				}
				return
			}
			if offer == nil || deref(offer.ExecutionId) != pipeline || !slices.Equal(offer.ArtifactIds, []string{artifact}) {
				t.Fatalf("expected only the pipeline's canonical result, got %+v", offer)
			}
			status, _ := e.callJSON(t, "POST", "/api/ops/task_accept", doc{"taskId": task, "resultId": offer.ResultId, "artifactIds": []string{}}, e.ownerHeaders())
			if status != 409 {
				t.Fatalf("acceptance without the canonical artifact returned %d", status)
			}
			e.opInto(t, "task_accept", doc{"taskId": task, "resultId": offer.ResultId}, e.ownerHeaders(), &contract.TaskDetail{})
			var result contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &result)
			if result.State != "completed" || !slices.Equal(result.AcceptedArtifactIds, []string{artifact}) {
				t.Fatalf("pipeline result was not accepted: %+v", result)
			}
		})
	}
}

// Qualified installation replaces pre-merge failure evidence for a PR-only result.
func TestInstalledDeliverySupersedesPreMergeRecovery(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	for _, tc := range []struct {
		name, policy                                      string
		abandoned, postMerge, tail                        bool
		reportless, pendingReply, bindingFailure          bool
		refusedArtifact, changedDirector, optionalRefusal bool
		want                                              string
	}{
		{name: "pre-merge incomplete", policy: "{}", want: "complete"},
		{name: "pre-merge abandoned", policy: "{}", abandoned: true, want: "complete"},
		{name: "human acceptance", policy: `{"acceptance":"human"}`, abandoned: true, want: "offer"},
		{name: "requires artifacts", policy: `{"artifacts":["report.txt"]}`, want: "recovery"},
		{name: "installed result waits for pending owner answer", policy: "{}", pendingReply: true, want: "pending_reply"},
		{name: "later binding failure with expired lease", policy: `{"liveCheck":"Read installed status"}`, bindingFailure: true, want: "lease_gap"},
		{name: "refused mandatory artifact", policy: `{"artifacts":["report.txt"]}`, refusedArtifact: true, want: "recovery"},
		{name: "refused mandatory artifact before abandoned tail", policy: "{}", refusedArtifact: true, tail: true, abandoned: true, want: "recovery"},
		{name: "optional upload refusal", policy: "{}", optionalRefusal: true, want: "complete"},
		{name: "post-merge incomplete", policy: "{}", postMerge: true, want: "recovery"},
		{name: "post-merge incomplete before abandoned tail", policy: "{}", tail: true, abandoned: true, want: "recovery"},
		{name: "post-merge incomplete before reportless tail", policy: "{}", tail: true, reportless: true, want: "recovery"},
		{name: "verification preserves refused mandatory artifact", policy: `{"liveCheck":"Read installed status"}`, abandoned: true, refusedArtifact: true, want: "verify_recovery"},
		{name: "first live check after abandonment and takeover", policy: `{"liveCheck":"Read installed status"}`, abandoned: true, changedDirector: true, want: "verify"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			now := time.Now().UTC().Truncate(time.Second)
			merged := now.Add(-20 * time.Minute)
			ended := merged.Add(-time.Minute)
			if tc.bindingFailure {
				ended = merged.Add(2 * time.Minute)
			} else if tc.postMerge {
				ended = merged.Add(time.Minute)
			} else if tc.tail && !tc.refusedArtifact {
				ended = merged.Add(10 * time.Second)
			}
			director, account := testOwnerEmail, ""
			if tc.changedDirector {
				director, account = "invented-former-director@example.test", "invented-prior-account"
			}
			lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,completion_requirements,directed_by)
				VALUES($1,$1,$2,'waiting','awaiting recovery',$3,$4)`, id, project, tc.policy, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by,payload)
				VALUES($1,$2,$3,$4,jsonb_build_object('account',$5::text))`, sid, id, project, director, account)
			if tc.reportless {
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,ended_at,directed_by,data)
					VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6,'{"report":{"outcome":"succeeded"}}')`,
					newID(), id, sid, project, ended.Add(-time.Second), director)
			}
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,ended_at,directed_by,data)
				VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6,'{"report":{"outcome":"failed"}}')`, run, id, sid, project, ended, director)
			if tc.refusedArtifact {
				lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"requiredArtifacts":["report.txt"],"refusedArtifacts":[{"name":"report.txt","error":"Invented upload refusal"}]}' WHERE id=$1`, run)
			} else if tc.optionalRefusal {
				lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"refusedArtifacts":[{"name":"diagnostic.txt","error":"Invented optional upload refusal"}]}' WHERE id=$1`, run)
			}
			if tc.tail {
				run = newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,ended_at,directed_by)
					VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6)`, run, id, sid, project, ended.Add(time.Second), testOwnerEmail)
			}
			kind := "worker_incomplete"
			if tc.abandoned {
				kind = "abandoned"
				lifecycleSQL(t, e, `UPDATE execution SET state='failed',observation='unconfirmed',problem='unknown:abandoned',data=data-'report'
					WHERE id=$1`, run)
			}
			if tc.bindingFailure {
				lifecycleSQL(t, e, `UPDATE execution SET state='failed',started_at=NULL,problem=$2,data='{}' WHERE id=$1`, run, nativeBindingPreparationFailure)
			}
			var reply string
			if tc.pendingReply {
				reply = newID()
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,session_id,execution_id,asked_by,text,state,answer,answered_by,answered_at)
					VALUES($1,'agent_question',$2,$3,$4,$5,'execution:'||$5,'Invented retained answer','answered','Proceed',$6,now())`,
					reply, project, id, sid, run, testOwnerEmail)
				lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,project_id) VALUES('reply:'||$1,'reply',$1,$2,$3)`,
					reply, id, project)
			}
			deadline := now.Add(-time.Minute)
			if tc.want == "recovery" || tc.want == "verify_recovery" {
				deadline = now.Add(recoveryWindow)
			}
			lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,turns,execution_id)
				VALUES ($1,$2,$3,1,$4)`, id, project, deadline, run)
			legacyCard := seedLegacyRecoveryDeadline(t, e, id, project, run, deadline)
			pr := installedRecoveryTestPR(sid, merged)
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				for _, cause := range []string{kind, recoveryContinuationBlocked, "missing_result"} {
					if err := taskRecoveryProblem(q, task, run, sid, "Invented stale recovery", cause); err != nil {
						return err
					}
				}
				return retainTaskDelivery(q, task, pr)
			}); err != nil {
				t.Fatal(err)
			}
			runLifecycleWake(t, e, "task:"+id, now.Add(2*time.Second))
			assertLegacyRecoveryDeadlineClosed(t, e, legacyCard)
			assertRecoveryLeaseStall(t, e, id, "", "")
			var state string
			var oldProblems, offers, attempts int
			var checkSession string
			err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state,
				(SELECT count(*) FROM problem p WHERE p.state='open' AND p.data->>'taskId'=t.id
					AND p.cause IN ('problem:task-recovery:'||t.id||':'||$2,'problem:task-recovery:'||t.id||':continuation_blocked','problem:task-recovery:'||t.id||':missing_result')),
				(SELECT count(*) FROM question q WHERE q.task_id=t.id AND q.state='open' AND q.kind='acceptance' AND q.data->'delivery'->>'stage'='installed'),
				(SELECT count(*) FROM task_delivery_verification v WHERE v.task_id=t.id),
				coalesce((SELECT x.session_id FROM task_delivery_verification v JOIN execution x ON x.id=v.execution_id
					JOIN session s ON s.id=x.session_id WHERE v.task_id=t.id AND s.payload->>'access'='read'
					AND s.directed_by=t.directed_by AND coalesce(s.payload->>'account','')=''), '')
				FROM task t WHERE t.id=$1`, id, kind).Scan(&state, &oldProblems, &offers, &attempts, &checkSession)
			if err != nil {
				t.Fatal(err)
			}
			if (oldProblems != 0) != (tc.postMerge && tc.want == "recovery") {
				t.Fatalf("retained recovery Problems = %d, post-merge = %t", oldProblems, tc.postMerge)
			}
			switch tc.want {
			case "pending_reply":
				if state == "completed" || offers != 0 || attempts != 0 {
					t.Fatalf("state %s offers %d attempts %d before reply delivery", state, offers, attempts)
				}
				runLifecycleWake(t, e, "reply:"+reply, now.Add(3*time.Second))
				var input string
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT text FROM message WHERE session_id=$1 AND request_id=$2", sid, "reply:"+reply).Scan(&input); err != nil ||
					!strings.HasSuffix(input, "\nProceed") {
					t.Fatalf("installed task reply input %q: %v", input, err)
				}
			case "lease_gap":
				var gap string
				var accepted bool
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.data->>'gapKind',t.accepted_at IS NOT NULL
					FROM task t JOIN problem p ON p.cause=$2 AND p.state='open' WHERE t.id=$1`, id, deliveryGapCause(id)).
					Scan(&gap, &accepted)
				if err != nil || state != "completed" || accepted || gap != gapRecoveryLease || attempts != 0 {
					t.Fatalf("state %s accepted %t gap %q attempts %d, error %v", state, accepted, gap, attempts, err)
				}
			case "complete":
				if state != "completed" || offers != 0 || attempts != 0 {
					t.Fatalf("state %s offers %d attempts %d", state, offers, attempts)
				}
			case "offer":
				if state != "waiting" || offers != 0 {
					t.Fatalf("state %s open acceptance questions %d", state, offers)
				}
				var resultID string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT delivered_result->>'resultId' FROM task
					WHERE id=$1 AND delivered_result->'delivery'->>'stage'='installed'`, id).Scan(&resultID); err != nil {
					t.Fatal(err)
				}
				var answer contract.TaskDetail
				e.opInto(t, "task_accept", doc{"taskId": id, "resultId": resultID}, e.ownerHeaders(), &answer)
				if answer.State != "completed" || answer.AcceptanceEvidence == nil {
					t.Fatalf("installed result acceptance = %+v", answer)
				}
			case "verify", "verify_recovery":
				if state == "completed" || attempts != 1 || checkSession == "" || checkSession == sid {
					var problem string
					_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((SELECT text FROM problem WHERE data->>'taskId'=$1 AND state='open' ORDER BY seq DESC LIMIT 1), '')`, id).Scan(&problem)
					t.Fatalf("state %s attempts %d verification session %q, Problem %q", state, attempts, checkSession, problem)
				}
				lifecycleSQL(t, e, `UPDATE execution x SET state='succeeded',observation='confirmed',ended_at=$2,
					data=data||jsonb_build_object('report',jsonb_build_object('outcome','succeeded','liveCheck',v.verification_key))
					FROM task_delivery_verification v WHERE v.execution_id=x.id AND v.task_id=$1`, id, now)
				runLifecycleWake(t, e, "task:"+id, now.Add(time.Minute))
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM task WHERE id=$1", id).Scan(&state); err != nil || (state == "completed") != (tc.want == "verify") {
					t.Fatalf("verified task state = %q, error = %v", state, err)
				}
				if tc.want == "verify_recovery" {
					assertTaskRecoveryProblem(t, e, id, "delivery", "required implementation artifact")
				}
			case "recovery":
				if state == "completed" || offers != 0 || attempts != 0 {
					t.Fatalf("state %s offers %d attempts %d", state, offers, attempts)
				}
				assertTaskRecoveryProblem(t, e, id, "delivery", "")
			}
		})
	}
}

func installedRecoveryTestProject(t *testing.T, e *testCoordEnv, moreRepos ...doc) string {
	t.Helper()
	const project = "installed-recovery"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos": append([]doc{{"remote": "https://github.com/taskqorg/fleet.git"}}, moreRepos...), "integration": doc{"autoAccept": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented delivery fixture."}},
	}}, e.ownerHeaders(), &doc{})
	return project
}

func installedRecoveryTestPR(session string, merged time.Time) deliveryMergedPR {
	return deliveryMergedPR{
		Repo: githubPublicRepo, Number: 42, URL: "https://github.com/taskqorg/fleet/pull/42", Branch: "fleet/" + session,
		HeadSHA: strings.Repeat("a", 40), MergeSHA: strings.Repeat("b", 40), ReleaseTarget: strings.Repeat("b", 40),
		MergedAt: merged.Format(time.RFC3339), DeliveredAt: merged.Add(time.Minute).Format(time.RFC3339),
		Delivered: true, Stage: "installed", ReleaseCovered: true, Release: "v1.261207.1",
		InstalledOn: []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261207.1"}},
	}
}

func TestInstalledVerificationResumesAfterOwnerInput(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	id, sid, run := newID(), newID(), newID()
	now := time.Now().UTC()
	pr := installedRecoveryTestPR(sid, now.Add(-10*time.Minute))
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by,completion_requirements)
		VALUES($1,$1,$2,'waiting','awaiting result',$3,'{"liveCheck":"Read installed status"}')`, id, project, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", sid, id, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,ended_at)
		VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6)`, run, id, sid, project, testOwnerEmail, now.Add(-time.Minute))
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, fn); err != nil {
			t.Fatal(err)
		}
	}
	write(func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		return retainTaskDelivery(q, task, pr)
	})
	wake := "task:" + id
	runLifecycleWake(t, e, wake, now.Add(time.Second))
	var first string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT execution_id FROM task_delivery_verification WHERE task_id=$1 AND attempt=1", id).Scan(&first); err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "message_send", doc{"sessionId": sid, "requestId": "owner-before-check", "text": "Check the owner context first."}, e.ownerHeaders(), &doc{})
	write(func(q *Request) error { return e.app.dispatchOne(q, first, nil, "", &dispatchStalls{}) })
	write(func(q *Request) error { return agentPromoteOnly(q, sid) })
	lifecycleSQL(t, e, `UPDATE execution x SET state='succeeded',observation='confirmed',started_at=$2,ended_at=$2
		FROM message m WHERE m.execution_id=x.id AND m.session_id=$1 AND m.request_id='owner-before-check'`, sid, now.Add(2*time.Second))
	runLifecycleWake(t, e, wake, now.Add(15*time.Second))
	var second, oldState string
	var attempt int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT v.execution_id,v.attempt,x.state FROM task_delivery_verification v
		JOIN execution x ON x.id=$2 WHERE v.task_id=$1`, id, first).Scan(&second, &attempt, &oldState); err != nil ||
		first == second || attempt != 1 || oldState != "cancelled" {
		t.Fatalf("verification first=%q next=%q attempt=%d original state=%q (%v)", first, second, attempt, oldState, err)
	}
}

func TestInstalledLiveCheckAfterCompletedReplyFollowup(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	for _, tc := range []struct {
		name, followupState, disposition string
		ownerDecision, humanRoute        bool
		wantCheck                        bool
	}{
		{name: "stale reply and expired lease", followupState: "succeeded", disposition: "asking turn ownership requires recovery", wantCheck: true},
		{name: "active followup", followupState: "running", disposition: "asking turn ownership requires recovery"},
		{name: "genuine owner decision", followupState: "succeeded", disposition: "asking turn ownership requires recovery", ownerDecision: true},
		{name: "completed human-routed reply", followupState: "succeeded", disposition: "asking turn ownership requires recovery", humanRoute: true, wantCheck: true},
		{name: "conflicting receipt", followupState: "succeeded", disposition: "reply receipt needs recovery"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, asker, followup, question := newID(), newID(), newID(), newID(), newID()
			now := time.Now().UTC().Truncate(time.Second)
			pr := installedRecoveryTestPR(sid, now.Add(-5*time.Minute))
			answeredAt := now.Add(-2 * time.Hour)
			lease := now.Add(-time.Minute)
			lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by,expected_outcome,completion_requirements)
				VALUES($1,$1,$2,'waiting','awaiting result',$3,$4,'{"acceptance":"human"}')`,
				id, project, testOwnerEmail, "Deliver the task.\nLanding: wait — live check: Read the installed target.")
			lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)`, sid, id, project, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at,ended_at,problem)
				VALUES($1,'agent_run','failed','unconfirmed',$2,$3,$4,$5,$6::timestamptz-interval '1 minute',$6::timestamptz+interval '1 minute','unknown:abandoned'),
				($7,'agent_run',$8::execution_state,'confirmed',$2,$3,$4,$5,$6::timestamptz+interval '2 minutes',
				 CASE WHEN $8::execution_state='succeeded' THEN $6::timestamptz+interval '3 minutes' END,NULL)`,
				asker, id, sid, project, testOwnerEmail, answeredAt, followup, tc.followupState)
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,session_id,execution_id,asked_by,text,state,answered_by,answered_at,answer,data)
				VALUES($1,'operator_decision',$2,$3,$4,$5,'execution:'||$5,'Register the existing criterion?','answered',$6,$7,
				'Criterion registered',jsonb_build_object('humanOnly',$8::bool))`,
				question, project, id, sid, asker, testOwnerEmail, answeredAt, tc.humanRoute)
			lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,project_id,disposition)
				VALUES('reply:'||$1,'reply',$1,$2,$3,$4)`, question, id, project, tc.disposition)
			lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,turns,execution_id)
				VALUES($1,$2,$3,1,$4)`, id, project, lease, asker)
			if tc.ownerDecision {
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,state,asked_by,addressed_to,data)
					VALUES($1,'operator_decision',$2,$3,'Approve a scope change?','open','fleet',$4,'{"humanOnly":true,"blocker":"product","productChoice":true}')`,
					newID(), project, id, testOwnerEmail)
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				if err := taskRecoveryProblem(q, task, asker, sid, "Invented retained reply recovery", "reply"); err != nil {
					return err
				}
				return retainTaskDelivery(q, task, pr)
			}); err != nil {
				t.Fatal(err)
			}
			runAt := time.Now().UTC().Add(time.Second)
			runLifecycleWake(t, e, "task:"+id, runAt)
			var admitted, sameSession, offers, openDecisions int
			var followupState, problemState, answer, replyDisposition string
			var retainedLease time.Time
			err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
				(SELECT count(*) FROM task_delivery_verification WHERE task_id=$1),
				(SELECT count(*) FROM task_delivery_verification v JOIN execution x ON x.id=v.execution_id
				 JOIN task_delivery_result d ON d.task_id=v.task_id AND d.verification_key=v.verification_key
				 WHERE v.task_id=$1 AND v.attempt=1 AND v.deadline>$4 AND x.session_id=$2 AND x.task_id=$1),
				(SELECT count(*) FROM question WHERE task_id=$1 AND kind='acceptance'),
				(SELECT state FROM problem WHERE cause='problem:task-recovery:'||$1||':reply'),
				(SELECT answer FROM question WHERE id=$3),
				(SELECT disposition FROM task_wake WHERE id='reply:'||$3),
				(SELECT deadline FROM task_recovery WHERE task_id=$1),
				(SELECT state FROM execution WHERE id=$5),
				(SELECT count(*) FROM question WHERE task_id=$1 AND state='open' AND kind='operator_decision'
				 AND data->>'humanOnly'='true' AND text='Approve a scope change?')`, id, sid, question, runAt, followup).
				Scan(&admitted, &sameSession, &offers, &problemState, &answer, &replyDisposition, &retainedLease, &followupState, &openDecisions)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantCheck && (admitted != 1 || sameSession != 1 || problemState == "open") ||
				!tc.wantCheck && (admitted != 0 || problemState != "open") {
				t.Fatalf("verification admissions = %d (%d scoped), reply Problem = %s", admitted, sameSession, problemState)
			}
			if offers != 0 || answer != "Criterion registered" || replyDisposition != tc.disposition || !retainedLease.Equal(lease) {
				t.Fatalf("offers=%d answer=%q reply=%q recovery deadline=%s", offers, answer, replyDisposition, retainedLease)
			}
			if followupState != tc.followupState || (openDecisions == 1) != tc.ownerDecision {
				t.Fatalf("follow-up state = %q, open owner decisions = %d", followupState, openDecisions)
			}
			if tc.wantCheck {
				runLifecycleWake(t, e, "task:"+id, runAt.Add(6*time.Second))
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM task_delivery_verification WHERE task_id=$1`, id).Scan(&admitted)
				if err != nil || admitted != 1 {
					t.Fatalf("repeated wake: %d admissions (%v)", admitted, err)
				}
			}
		})
	}
}

func TestExpiredRecoveryLeaseSettlesOrFollowsBotLadder(t *testing.T) {
	e := openTestCoordinator(t, false)
	const mrHost, mrRepo = "gitlab.example.com", "invented/project"
	const mrRemote = "https://" + mrHost + "/" + mrRepo
	project := installedRecoveryTestProject(t, e, doc{"remote": mrRemote + ".git", "forge": "gitlab"})
	const manager = "d1111111-2222-4333-8444-555555555555"
	const hal0 = "d2222222-2222-4333-8444-555555555555"
	for _, id := range []string{manager, hal0} {
		settings := doc{"name": id, "purpose": "fixture", "profileId": "pm", "instructions": "fixture", "soul": "fixture"}
		if id == hal0 {
			settings["duty"] = doc{"problems": doc{"system": true}}
		}
		e.opInto(t, "bot_settings_save", doc{"botId": id, "projectId": project, "baseRevision": 0, "settings": settings}, e.ownerHeaders(), &doc{})
	}
	for _, tc := range []struct {
		name                                             string
		legacyCard, inferred, report, ci, active, openPR bool
		legacyCI                                         bool
		closedMR                                         bool
		removedRetainedRepo                              bool
		failedOpenPoll                                   bool
		wantStall                                        bool
		wantOffers                                       int
	}{
		{name: "expired lease without result", wantStall: true},
		{name: "legacy owner card withdrawn before bot intake", legacyCard: true, wantStall: true},
		{name: "legacy orphan with settled wake and no primary", inferred: true, wantStall: true},
		{name: "expired lease with eligible result", report: true, wantOffers: 1},
		{name: "active CI keeps custody", ci: true},
		{name: "CI without source observation follows bot ladder", ci: true, legacyCI: true, wantStall: true},
		{name: "active execution keeps custody", active: true},
		{name: "idle open PR after older retained failed PR", openPR: true, wantStall: true},
		{name: "idle open PR with retained active CI from removed repo", openPR: true, removedRetainedRepo: true, wantStall: true},
		{name: "failed poll takes retained active CI through idle duty", openPR: true, failedOpenPoll: true, wantStall: true},
		{name: "complete open list releases expired retained MR", closedMR: true, wantStall: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			now := time.Now().UTC().Truncate(time.Microsecond)
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting result' WHERE id=$1`, id, project)
			lifecycleSQL(t, e, `UPDATE task SET state_at=$2 WHERE id=$1`, id, now.Add(-3*time.Hour))
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,ended_at=$3 WHERE id=$1`, run, project, now.Add(-3*time.Hour))
			lifecycleSQL(t, e, `INSERT INTO bot_task(bot_id,task_id,project_id,link_kind,created_by)
				VALUES ($1,$2,$3,'managed',$4)`, manager, id, project, testOwnerEmail)
			if tc.report {
				lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run)
			}
			deadline := now.Add(-time.Minute)
			if tc.inferred {
				lifecycleSQL(t, e, `DELETE FROM execution WHERE id=$1`, run)
				run = ""
			} else {
				lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,turns,execution_id)
					VALUES ($1,$2,$3,1,$4)`, id, project, deadline, run)
			}
			if tc.active {
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id)
					VALUES($1,'agent_run','running','confirmed',$2,$3,$4)`, newID(), id, sid, project)
			}
			if tc.openPR {
				branch := "fleet/" + sid
				deliveryMu.Lock()
				previous := deliveryLast
				current := contract.DeliveryStagePrOpen
				var problem string
				if tc.failedOpenPoll {
					current, problem = contract.DeliveryStagePrCi, "invented forge error"
				}
				deliveryLast = deliveryState{repos: map[string]*deliveryRepo{
					githubPublicRepo: {projects: []string{project}, problem: problem, checkedAt: now.Add(time.Second),
						ci: deliveryEvidence{OpenListReadAt: now.Add(-time.Minute), ReadAt: now.Add(-time.Minute)}, items: []contract.DeliveryItem{
							{Repo: githubPublicRepo, Number: 41, Branch: &branch, Stage: contract.DeliveryStagePrFailed},
							{Repo: githubPublicRepo, Number: 42, Branch: &branch, Stage: current, HeadSha: ptr(strings.Repeat("a", 40))},
						}},
					"invented/removed-repo": {projects: []string{project}, items: []contract.DeliveryItem{
						{Repo: "invented/removed-repo", Number: 1, Branch: &branch, Stage: contract.DeliveryStagePrCi},
					}},
				}}
				deliveryMu.Unlock()
				t.Cleanup(func() {
					deliveryMu.Lock()
					deliveryLast = previous
					deliveryMu.Unlock()
				})
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				if err := taskRecoveryProblem(q, task, run, sid, "Invented orphaned result", "missing_result"); err != nil {
					return err
				}
				if tc.ci {
					pr := installedRecoveryTestPR(sid, now.Add(-time.Hour))
					pr.Delivered, pr.Stage = false, "pr_ci"
					if tc.legacyCI {
						return retainTaskDelivery(q, task, pr)
					}
					return retainTaskDelivery(q, task, pr, now)
				}
				if tc.openPR {
					pr := installedRecoveryTestPR(sid, now.Add(-time.Hour))
					pr.Number, pr.URL = 41, "https://github.com/taskqorg/fleet/pull/41"
					pr.Delivered, pr.Stage = false, string(contract.DeliveryStagePrFailed)
					if tc.removedRetainedRepo {
						pr.Repo, pr.URL = "invented/removed-repo", "https://github.com/invented/removed-repo/pull/41"
						pr.Stage = string(contract.DeliveryStagePrCi)
					}
					if tc.failedOpenPoll {
						pr.Number, pr.URL = 42, "https://github.com/taskqorg/fleet/pull/42"
						pr.Stage = string(contract.DeliveryStagePrCi)
					}
					return retainTaskDelivery(q, task, pr)
				}
				if tc.closedMR {
					pr := installedRecoveryTestPR(sid, now.Add(-time.Hour))
					pr.Repo, pr.URL = mrRepo, mrRemote+"/-/merge_requests/42"
					pr.MergedAt, pr.MergeSHA, pr.Delivered, pr.Stage = "", "", false, string(contract.DeliveryStagePrOpen)
					if err := retainTaskDelivery(q, task, pr); err != nil {
						return err
					}
					deliveryMu.Lock()
					previous := deliveryLast
					deliveryLast = deliveryState{repos: map[string]*deliveryRepo{
						"gitlab:" + mrHost + "/" + mrRepo: {
							projects: []string{project}, ci: deliveryEvidence{OpenListComplete: true, OpenListReadAt: time.Now()},
						},
					}}
					deliveryMu.Unlock()
					t.Cleanup(func() {
						deliveryMu.Lock()
						deliveryLast = previous
						deliveryMu.Unlock()
					})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !tc.ci {
				lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,project_id,disposition)
					VALUES('task:'||$1,'task',$1,$1,$2,'technical recovery blocked')
					ON CONFLICT (id) DO UPDATE SET disposition=excluded.disposition`, id, project)
			}
			pass := func(at time.Time) {
				t.Helper()
				if err := auditWorkStalls(e.ctx, e.app, at); err != nil {
					t.Fatal(err)
				}
			}
			if tc.legacyCard {
				card := seedLegacyRecoveryDeadline(t, e, id, project, run, deadline)
				pass(now)
				assertLegacyRecoveryDeadlineClosed(t, e, card)
			}
			if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
				t.Fatal(err)
			}
			if !tc.active {
				runLifecycleWake(t, e, "task:"+id, now.Add(time.Second))
			}
			var offers int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM task WHERE id=$1 AND wait_reason='delivered'
				AND delivered_result ? 'resultId'`, id).Scan(&offers); err != nil || offers != tc.wantOffers {
				t.Fatalf("offers = %d, want %d (%v)", offers, tc.wantOffers, err)
			}
			if !tc.wantStall {
				assertRecoveryLeaseStall(t, e, id, "", "")
				return
			}
			assertRecoveryLeaseStall(t, e, id, "manager", manager)
			if tc.openPR {
				if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
					task, err := taskLoad(q, id)
					if err != nil {
						return err
					}
					next, err := taskNextAction(q, task, contract.TaskDetail{})
					if err == nil && (next == nil || !strings.Contains(next.ReleaseCondition, "pull request is open")) {
						t.Errorf("task next action = %+v, want idle pull request explanation", next)
					}
					for _, action := range []string{"retry", "fail"} {
						if got := recoveryControlReady(q, task, db.TaskAcceptanceExecutionRow{}, recoveryExhaustedStall, action, false, false); !errors.Is(got, errRecoveryDeliveryPending) {
							t.Errorf("%s = %v, want pending delivery refusal", action, got)
						}
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			next := now.Add(workStallPassWindow + time.Minute)
			pass(next)
			assertRecoveryLeaseStall(t, e, id, "system", hal0)
			pass(next.Add(workStallPassWindow))
			assertRecoveryLeaseStall(t, e, id, "diagnosis", hal0)
			pass(next.Add(2 * workStallPassWindow))
			assertRecoveryLeaseStall(t, e, id, "diagnosis", hal0)
			var phase string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT phase FROM problem WHERE cause=$1 AND state='open'`,
				taskRecoveryCause(id, recoveryExhaustedStall)).Scan(&phase); err != nil || phase != "stuck" {
				t.Fatalf("phase = %q, want stuck (%v)", phase, err)
			}
			// Stuck has a limit too: one window later the owner rung takes it.
			pass(time.Now().Add(3*workStallPassWindow + time.Minute))
			var stage string
			var reached bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT stall_stage, question_id IS NOT NULL OR data ? 'cardFault'
				FROM problem WHERE cause=$1 AND state='open'`, taskRecoveryCause(id, recoveryExhaustedStall)).Scan(&stage, &reached); err != nil ||
				stage != "owner" || !reached {
				t.Fatalf("stuck diagnosis past its limit: stage=%q card or fault=%v (%v), want the owner rung", stage, reached, err)
			}
		})
	}
}

func TestExpiredRecoveryExplicitRetry(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	const reason = "Inspected the retained work and confirmed it can continue"
	id, sid, original := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, original, "failed")
	lifecycleSQL(t, e, "UPDATE task SET project_id=$2 WHERE id=$1", id, project)
	lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
	lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", original, project)
	deadline := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Minute)
	lifecycleSQL(t, e, "INSERT INTO task_recovery(task_id,project_id,deadline) VALUES($1,$2,$3)", id, project, deadline)
	wake := func() {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return wakeTask(q, id)
		}); err != nil {
			t.Fatal(err)
		}
		runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
	}
	wake()
	assertRuns := func(want int) {
		t.Helper()
		var count int
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM execution WHERE task_id=$1", id).
			Scan(&count); err != nil || count != want {
			t.Fatalf("task executions = %d, want %d (%v)", count, want, err)
		}
	}
	assertRuns(1)
	problem := func() string {
		t.Helper()
		var problemID string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id FROM problem WHERE cause=$1 AND state='open'",
			taskRecoveryCause(id, recoveryExhaustedStall)).Scan(&problemID); err != nil {
			t.Fatal(err)
		}
		return problemID
	}
	headers := e.ownerHeaders()
	check := func(problemID, status, refusal string) {
		t.Helper()
		var detail contract.ProblemGetReply
		e.opInto(t, "problem_get", doc{"id": problemID}, headers, &detail)
		if detail.Recovery == nil || !slices.ContainsFunc(detail.Recovery.Actions, func(action contract.ProblemRecoveryAction) bool {
			return action.Action == "retry" && action.Status == status && deref(action.Reason) == refusal
		}) {
			t.Fatalf("retry preview should be %s (%q): %+v", status, refusal, detail.Recovery)
		}
	}
	retry := func(problemID string, turn int) string {
		t.Helper()
		check(problemID, "eligible", "")
		var reply contract.ProblemRecoverReply
		e.opInto(t, "problem_recover", doc{"id": problemID, "action": "retry", "reason": reason}, headers, &reply)
		if reply.ExecutionId == nil || reply.Problem.State != "closed" || reply.Problem.Note != reason {
			t.Fatalf("retry did not retain its reason and settle the Problem: %+v", reply)
		}
		run := *reply.ExecutionId
		lifecycleSQL(t, e, `INSERT INTO question (id,project_id,task_id,kind,text,asked_at)
			VALUES ($1,$2,$3,'operator_decision','The PM confirmed the handoff.',now()-interval '1 hour')`, newID(), project, id)
		wake()
		if err := auditAutomaticDeadlines(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			allowed, cutoff, err := taskAutomaticStartAllowed(q, run)
			if err != nil || !allowed || !cutoff.IsZero() {
				t.Errorf("host handout after expiry: allowed=%v cutoff=%v (%v)", allowed, cutoff, err)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		var session, director, firstState, retryState string
		var turns, generation int
		var retained time.Time
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT x.session_id,x.directed_by,original.state,x.state,r.turns,r.generation,r.deadline
			FROM execution x JOIN task_recovery r ON r.execution_id=x.id CROSS JOIN execution original
			WHERE x.id=$1 AND original.id=$2`, run, original).
			Scan(&session, &director, &firstState, &retryState, &turns, &generation, &retained); err != nil ||
			session != sid || director != testOwnerEmail || firstState != "failed" || retryState != "preparing" ||
			turns != turn || generation != 1 || !retained.Equal(deadline) {
			t.Fatalf("retained work or budget changed: session=%s director=%s states=%s/%s turns=%d generation=%d deadline=%v (%v)",
				session, director, firstState, retryState, turns, generation, retained, err)
		}
		return run
	}
	finish := func(run string) {
		t.Helper()
		lifecycleSQL(t, e, "UPDATE execution SET state='failed',ended_at=now() WHERE id=$1", run)
		wake()
	}
	first := retry(problem(), 1)
	finish(first)
	second := retry(problem(), 2)
	finish(second)
	retry(problem(), 2)
	assertRuns(4)
	var recorded int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log
		WHERE target='task:'||$1 AND field='recovery' AND value='"retry"' AND payload->>'note'=$2
		AND position($3 IN payload->>'reason')>0`, id, recoveryExhaustedStall, reason).
		Scan(&recorded); err != nil || recorded != 3 {
		t.Fatalf("recorded retries from expired Problem = %d, want three (%v)", recorded, err)
	}
}

func TestOperatorRetryFromAwaitingRecovery(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, repo = "gitlab.example.com", "invented/project"
	project := installedRecoveryTestProject(t, e, doc{"remote": "https://" + host + "/" + repo + ".git", "forge": "gitlab"})
	for _, tc := range []struct {
		name, cause, mergeStatus, pipeline string
		installed, pending, draft          bool
		publishingDraft                    *bool
		publishingOffset                   time.Duration
	}{
		{name: "unfinished draft MR of an incomplete run", cause: "worker_incomplete", mergeStatus: "draft_status", draft: true},
		{name: "newer publishing draft allows retry", cause: "worker_incomplete", mergeStatus: "draft_status",
			publishingDraft: ptr(true), publishingOffset: time.Second},
		{name: "newer publishing ready state blocks retry", cause: "worker_incomplete", mergeStatus: "draft_status", draft: true,
			publishingDraft: ptr(false), publishingOffset: time.Second, pending: true},
		{name: "newer poll draft allows retry", cause: "worker_incomplete", mergeStatus: "draft_status", draft: true,
			publishingDraft: ptr(false), publishingOffset: -time.Second},
		{name: "newer poll ready state blocks retry", cause: "worker_incomplete", mergeStatus: "draft_status",
			publishingDraft: ptr(true), publishingOffset: -time.Second, pending: true},
		{name: "incomplete after spent budget", cause: "worker_incomplete"},
		{name: "MR needs rebase", cause: "worker_incomplete", mergeStatus: "need_rebase"},
		{name: "failed pipeline with auto-merge", cause: "delivery", pipeline: "failed"},
		{name: "installed delivery after verification window", cause: "delivery", installed: true},
		{name: "running pipeline still owns delivery", cause: "delivery", pipeline: "running", pending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, prior := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, prior, "succeeded")
			now := time.Now().UTC()
			pr := installedRecoveryTestPR(sid, now.Add(-2*time.Hour))
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, id, project, awaitingRecovery)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,data='{"report":{"outcome":"failed"}}' WHERE id=$1`, prior, project)
			lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,turns) VALUES($1,$2,$3,2)`, id, project, now.Add(-time.Minute))

			if tc.mergeStatus != "" || tc.pipeline != "" {
				mr := glMR{IID: 131, SHA: pr.HeadSHA, SourceBranch: pr.Branch, UpdatedAt: now.Format(time.RFC3339),
					Draft: tc.draft, DetailedMergeStatus: tc.mergeStatus, MergeWhenPipelineSucceeds: tc.publishingDraft == nil && !tc.draft, WebURL: "https://" + host + "/" + repo + "/-/merge_requests/131"}
				if tc.pipeline != "" {
					mr.HeadPipeline = &glMRPipeline{SHA: mr.SHA, Status: tc.pipeline}
				}
				items, _ := gitlabDeliveryStages(project, host, repo, glRepo{open: []glMR{mr}}, now)
				deliveryMu.Lock()
				previous := deliveryLast
				deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"gitlab:" + host + "/" + repo: {
					projects: []string{project}, items: items, ci: deliveryEvidence{ReadAt: now, OpenListReadAt: now},
				}}}
				deliveryMu.Unlock()
				t.Cleanup(func() {
					deliveryMu.Lock()
					deliveryLast = previous
					deliveryMu.Unlock()
				})
				pr.Repo, pr.Number, pr.URL, pr.Stage, pr.Delivered = repo, mr.IID, mr.WebURL, string(items[0].Stage), false
				pr.MergedAt, pr.MergeSHA = "", ""
				if tc.publishingDraft != nil {
					rec := contract.PublishingRecord{Provider: contract.PublishingProviderGitlab, Host: host, Repo: repo,
						ProjectId: project, Number: mr.IID, Branch: &pr.Branch, HeadSha: &pr.HeadSHA, State: ptr("OPEN"),
						Stage: string(contract.DeliveryStagePrOpen), IsDraft: tc.publishingDraft, SourceExecutionId: &prior}
					key := publishingRecordKey(project, rec)
					pubMu.Lock()
					pubRecords[key] = cachedPublishingRecord{PublishingRecord: rec, observedAt: now.Add(tc.publishingOffset)}
					pubMu.Unlock()
					t.Cleanup(func() {
						pubMu.Lock()
						delete(pubRecords, key)
						pubMu.Unlock()
					})
				}
			}

			check := ""
			if tc.installed {
				check = "Verify the installed task result"
				lifecycleSQL(t, e, `UPDATE task SET completion_requirements=$2 WHERE id=$1`, id, jsonBytes(doc{"liveCheck": check}))
			}
			key := deliveryCheckKey(id, check, pr)
			if tc.installed || tc.mergeStatus != "" || tc.pipeline != "" {
				lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
					id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: pr.Delivered}), key)
				if tc.installed {
					lifecycleSQL(t, e, `INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt)
						VALUES($1,$2,$3,$4,$5,1)`, key, id, project, prior, now.Add(-time.Hour))
				}
			}
			const detail = "Inspect the retained delivery and worker report"
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				return taskRecoveryProblem(q, task, prior, sid, detail, tc.cause)
			}); err != nil {
				t.Fatal(err)
			}
			problem := assertTaskRecoveryProblem(t, e, id, tc.cause, detail)
			headers := e.ownerHeaders()
			var read contract.ProblemGetReply
			e.opInto(t, "problem_get", doc{"id": problem}, headers, &read)
			want := "eligible"
			if tc.pending {
				want = "needs_evidence"
			}
			if read.Recovery == nil || !slices.ContainsFunc(read.Recovery.Actions, func(a contract.ProblemRecoveryAction) bool {
				return a.Action == "retry" && a.Status == want
			}) {
				t.Fatalf("want retry %s: %+v", want, read.Recovery)
			}
			const reason = "Confirmed the previous blocker requires one more turn"
			request := doc{"id": problem, "action": "retry", "reason": reason}
			if tc.pending {
				code, body := e.callJSON(t, "POST", "/api/ops/problem_recover", request, headers)
				if code != 409 || body["message"] != errRecoveryDeliveryPending.Error() {
					t.Fatalf("active delivery retry = %d %v", code, body)
				}
				return
			}
			var reply contract.ProblemRecoverReply
			e.opInto(t, "problem_recover", request, headers, &reply)
			if reply.ExecutionId == nil || reply.Problem.State != "closed" || reply.Problem.Note != reason {
				t.Fatalf("retry did not admit a turn and record its reason: %+v", reply)
			}
			run := *reply.ExecutionId
			code, _ := e.callJSON(t, "POST", "/api/ops/problem_recover", request, headers)
			if code != 409 {
				t.Fatalf("repeat retry = %d, want 409", code)
			}
			var task contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": id}, headers, &task)
			if task.State != "in_progress" {
				t.Fatalf("task state after admission = %q (%v)", task.State, task.WaitReason)
			}
			assertStart := func(want bool) {
				t.Helper()
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					allowed, _, err := taskAutomaticStartAllowed(q, run)
					if err == nil && allowed != want {
						t.Errorf("dispatch allowed = %t, want %t", allowed, want)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			assertStart(true)
			if tc.installed || tc.mergeStatus != "" || tc.pipeline != "" {
				lifecycleSQL(t, e, `UPDATE task_delivery_result SET verification_key='replacement-delivery' WHERE task_id=$1`, id)
				assertStart(false)
			}
		})
	}
}

// T-FLT-1116: a failed delivery stage (pr_failed) is a dead end for the observer, so retry starts the worker.
func TestRetryAtFailedDeliveryStage(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, repo = "gitlab.example.com", "invented/project"
	project := installedRecoveryTestProject(t, e, doc{"remote": "https://" + host + "/" + repo + ".git", "forge": "gitlab"})
	for _, tc := range []struct{ name, mergeStatus, pipeline, wantCause string }{
		{"pipeline failed", "", "failed", "pipelines/77"},
		{"MR needs rebase", "need_rebase", "", "needs a rebase onto the target (merge status need_rebase)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, prior := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, prior, "succeeded")
			now := time.Now().UTC()
			pr := installedRecoveryTestPR(sid, now.Add(-2*time.Hour))
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, id, project, awaitingDeliveryProof)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, prior, project)
			mr := glMR{IID: 131, SHA: pr.HeadSHA, SourceBranch: pr.Branch, UpdatedAt: now.Format(time.RFC3339),
				DetailedMergeStatus: tc.mergeStatus, MergeWhenPipelineSucceeds: true,
				WebURL: "https://" + host + "/" + repo + "/-/merge_requests/131"}
			if tc.pipeline != "" {
				mr.HeadPipeline = &glMRPipeline{ID: 77, SHA: mr.SHA, Status: tc.pipeline}
			}
			items, _ := gitlabDeliveryStages(project, host, repo, glRepo{open: []glMR{mr}}, now)
			if len(items) != 1 || items[0].Stage != contract.DeliveryStagePrFailed {
				t.Fatalf("fixture stage = %+v, want pr_failed", items)
			}
			deliveryMu.Lock()
			previous := deliveryLast
			deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"gitlab:" + host + "/" + repo: {
				projects: []string{project}, items: items, ci: gitLabDeliveryFacts(glRepo{open: []glMR{mr}}, now),
			}}}
			deliveryMu.Unlock()
			t.Cleanup(func() {
				deliveryMu.Lock()
				deliveryLast = previous
				deliveryMu.Unlock()
			})
			pr.Repo, pr.Number, pr.URL, pr.Stage, pr.Delivered = repo, mr.IID, mr.WebURL, string(items[0].Stage), false
			pr.MergedAt, pr.MergeSHA = "", ""
			lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
				id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: false}), deliveryCheckKey(id, "", pr))
			const detail = "The ladder of delivery recovery turns ended without a new head"
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				return taskRecoveryProblem(q, task, prior, sid, detail, deliveryRecoveryCause)
			}); err != nil {
				t.Fatal(err)
			}
			problem := assertTaskRecoveryProblem(t, e, id, deliveryRecoveryCause, detail)
			headers := e.ownerHeaders()
			var read contract.ProblemGetReply
			e.opInto(t, "problem_get", doc{"id": problem}, headers, &read)
			if read.Recovery == nil || !slices.ContainsFunc(read.Recovery.Actions, func(a contract.ProblemRecoveryAction) bool {
				return a.Action == "retry" && a.Status == "eligible"
			}) {
				t.Fatalf("retry at pr_failed is not eligible: %+v", read.Recovery)
			}
			var reply contract.ProblemRecoverReply
			e.opInto(t, "problem_recover", doc{"id": problem, "action": "retry", "reason": "Rebase or fix the failed check"}, headers, &reply)
			if reply.ExecutionId == nil {
				t.Fatalf("retry at pr_failed admitted no worker turn: %+v", reply)
			}
			var input string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM queued_message WHERE session_id=$1 AND execution_id=$2
				UNION ALL SELECT text FROM message WHERE session_id=$1 AND execution_id=$2 LIMIT 1`, sid, *reply.ExecutionId).Scan(&input); err != nil ||
				!strings.Contains(input, mr.WebURL) || !strings.Contains(input, tc.wantCause) {
				t.Fatalf("retry input lacks the observed delivery cause %q: %q, %v", tc.wantCause, input, err)
			}
		})
	}
}

// T-FLT-1116 wake order: with a retained failed stage and an expired recovery lease, the lease settles first (as
// on the path without a retained proof); the automatic wake does not start a worker turn.
func TestRetainedFailedStageExpiredLeaseSettlesFirst(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, repo = "gitlab.example.com", "invented/project"
	project := installedRecoveryTestProject(t, e, doc{"remote": "https://" + host + "/" + repo + ".git", "forge": "gitlab"})
	id, sid, prior := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, prior, "succeeded")
	now := time.Now().UTC()
	pr := installedRecoveryTestPR(sid, now.Add(-2*time.Hour))
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, id, project, awaitingDeliveryProof)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, prior, project)
	lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,turns) VALUES($1,$2,$3,0)`, id, project, now.Add(-time.Minute))
	mr := glMR{IID: 131, SHA: pr.HeadSHA, SourceBranch: pr.Branch, UpdatedAt: now.Format(time.RFC3339), MergeWhenPipelineSucceeds: true,
		WebURL: "https://" + host + "/" + repo + "/-/merge_requests/131", HeadPipeline: &glMRPipeline{ID: 77, SHA: pr.HeadSHA, Status: "failed"}}
	items, _ := gitlabDeliveryStages(project, host, repo, glRepo{open: []glMR{mr}}, now)
	deliveryMu.Lock()
	previous := deliveryLast
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"gitlab:" + host + "/" + repo: {
		projects: []string{project}, items: items, ci: gitLabDeliveryFacts(glRepo{open: []glMR{mr}}, now),
	}}}
	deliveryMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = previous
		deliveryMu.Unlock()
	})
	pr.Repo, pr.Number, pr.URL, pr.Stage, pr.Delivered = repo, mr.IID, mr.WebURL, string(contract.DeliveryStagePrFailed), false
	pr.MergedAt, pr.MergeSHA = "", ""
	lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
		id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: false}), deliveryCheckKey(id, "", pr))
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, id) }); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
	var runs, marks int
	var disposition string
	_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE task_id=$1 AND kind='agent_run' AND id<>$2`, id, prior).Scan(&runs)
	_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field=$2`, id, failedDeliveryWakeField).Scan(&marks)
	_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id='task:'||$1`, id).Scan(&disposition)
	if runs != 0 || marks != 0 || disposition != "recovery lease exhausted" {
		t.Fatalf("expired lease did not settle first: runs=%d wake marks=%d disposition=%q", runs, marks, disposition)
	}
}

// T-FLT-1116: a failed delivery stage wakes the worker on the lifecycle wake, without an operator retry, with the
// observed cause; a second wake on the same failed head starts nothing (one automatic wake per head).
func TestFailedDeliveryStageWakesWorkerOncePerHead(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, repo = "gitlab.example.com", "invented/project"
	project := installedRecoveryTestProject(t, e, doc{"remote": "https://" + host + "/" + repo + ".git", "forge": "gitlab"})
	id, sid, prior := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, prior, "succeeded")
	now := time.Now().UTC()
	pr := installedRecoveryTestPR(sid, now.Add(-2*time.Hour))
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, id, project, awaitingDeliveryProof)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, prior, project)
	mr := glMR{IID: 131, SHA: pr.HeadSHA, SourceBranch: pr.Branch, UpdatedAt: now.Format(time.RFC3339), MergeWhenPipelineSucceeds: true,
		WebURL: "https://" + host + "/" + repo + "/-/merge_requests/131", HeadPipeline: &glMRPipeline{ID: 77, SHA: pr.HeadSHA, Status: "failed"}}
	items, _ := gitlabDeliveryStages(project, host, repo, glRepo{open: []glMR{mr}}, now)
	if len(items) != 1 || items[0].Stage != contract.DeliveryStagePrFailed {
		t.Fatalf("fixture stage = %+v, want pr_failed", items)
	}
	deliveryMu.Lock()
	previous := deliveryLast
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"gitlab:" + host + "/" + repo: {
		projects: []string{project}, items: items, ci: gitLabDeliveryFacts(glRepo{open: []glMR{mr}}, now),
	}}}
	deliveryMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = previous
		deliveryMu.Unlock()
	})
	pr.Repo, pr.Number, pr.URL, pr.Stage, pr.Delivered = repo, mr.IID, mr.WebURL, string(contract.DeliveryStagePrFailed), false
	pr.MergedAt, pr.MergeSHA = "", ""
	lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
		id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: false}), deliveryCheckKey(id, "", pr))
	wake := func() {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, id) }); err != nil {
			t.Fatal(err)
		}
		runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
	}
	runs := func() (ids []string) {
		t.Helper()
		rows, err := e.ownerStore.pool.Query(e.ctx, `SELECT id FROM execution WHERE task_id=$1 AND kind='agent_run' AND id<>$2`, id, prior)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var x string
			_ = rows.Scan(&x)
			ids = append(ids, x)
		}
		return ids
	}
	wake()
	started := runs()
	if len(started) != 1 {
		var disposition string
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id='task:'||$1`, id).Scan(&disposition)
		t.Fatalf("failed stage started %d worker turns, want 1; disposition=%q", len(started), disposition)
	}
	var input string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM queued_message WHERE session_id=$1 AND execution_id=$2
		UNION ALL SELECT text FROM message WHERE session_id=$1 AND execution_id=$2 LIMIT 1`, sid, started[0]).Scan(&input); err != nil ||
		!strings.Contains(input, "pipelines/77") || !strings.Contains(input, pr.HeadSHA) {
		t.Fatalf("automatic wake input lacks the observed cause: %q, %v", input, err)
	}
	// The woken turn ends without a new head; the same failed head must not wake the worker again.
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, started[0])
	lifecycleSQL(t, e, `UPDATE queued_message SET state='delivered' WHERE execution_id=$1`, started[0])
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, id, awaitingDeliveryProof)
	wake()
	if again := runs(); len(again) != 1 {
		t.Fatalf("the same failed head woke the worker again: %d turns", len(again))
	}
}

// T-FLT-1116: the audit selects a stopped awaiting-recovery task whose cancellation wake is gone.
func TestAwaitingRecoveryAuditSelectsStoppedTask(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "succeeded")
	lifecycleSQL(t, e, "UPDATE execution SET state='cancelled',ended_at=now() WHERE id=$1", run)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, taskID, awaitingRecovery)
	lifecycleSQL(t, e, "DELETE FROM task_wake WHERE id=$1", "task:"+taskID)
	var audit contract.TaskLifecycleCheckReply
	e.opInto(t, "task_lifecycle_check", doc{}, e.ownerHeaders(), &audit)
	if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	var turns int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM task_recovery WHERE task_id=$1 AND turns=1`, taskID).Scan(&turns); err != nil || turns != 1 {
		t.Fatalf("audit did not lead to a recovery turn: turns=%d, %v", turns, err)
	}
}

// T-FLT-1116: the audit selects a stopped awaiting-recovery task whose wake was settled, unless it settled with a
// current blocker: 'technical recovery blocked', or an open task-recovery Problem of the stopped turn itself.
func TestAwaitingRecoveryAuditSettledWake(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name, disposition, problemExecution string
		problem, want                       bool
	}{
		{"settled without a blocker", "result or decision offered", "", false, true},
		{"settled as technical recovery blocked", "technical recovery blocked", "", false, false},
		{"open Problem of the stopped turn", "recovery problem", "current", true, false},
		{"open Problem of an older execution", "recovery problem", "older", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskID, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, taskID, sid, run, "succeeded")
			lifecycleSQL(t, e, "UPDATE execution SET state='cancelled',ended_at=now() WHERE id=$1", run)
			lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, taskID, awaitingRecovery)
			lifecycleSQL(t, e, "DELETE FROM task_wake WHERE id=$1", "task:"+taskID)
			lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,disposition) VALUES('task:'||$1,'task',$1,$1,$2)`, taskID, tc.disposition)
			if tc.problem {
				execution := run
				if tc.problemExecution == "older" {
					execution = newID()
				}
				lifecycleSQL(t, e, `INSERT INTO problem (id, cause, source, rule, text, data)
					VALUES ($1, 'problem:task-recovery:'||$2||':missing_result', 'task-recovery', '', 'Invented recovery Problem',
					jsonb_build_object('taskId',$2::text,'executionId',$3::text))`, newID(), taskID, execution)
			}
			var selected bool
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				ids, err := q.db().TaskWakeAuditTasks(q.ctx(), db.TaskWakeAuditTasksParams{Lim: 1000, RecoveryWindowSeconds: int32(recoveryWindow / time.Second)})
				selected = slices.Contains(ids, taskID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if selected != tc.want {
				t.Fatalf("audit selected=%t, want %t", selected, tc.want)
			}
		})
	}
}

// T-FLT-1116: a failed delivery stage wakes the worker with the cause instead of waiting on the observer.
func TestFailedStageWakesWorker(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, id, project, awaitingDeliveryProof)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run, project)
	pr := installedRecoveryTestPR(sid, time.Now().Add(-time.Hour))
	pr.Stage, pr.Delivered, pr.MergedAt, pr.MergeSHA = string(contract.DeliveryStagePrFailed), false, "", ""
	lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
		id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr}), deliveryCheckKey(id, "", pr))
	branch, now := pr.Branch, time.Now()
	deliveryMu.Lock()
	previous := deliveryLast
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{githubPublicRepo: {
		projects: []string{project},
		items:    []contract.DeliveryItem{{Repo: githubPublicRepo, Number: 42, Branch: &branch, Stage: contract.DeliveryStagePrFailed, HeadSha: &pr.HeadSHA, Url: pr.URL}},
		ci: deliveryEvidence{ReadAt: now, OpenListReadAt: now, Changes: map[int64]deliveryRevision{42: {Branch: branch, Head: pr.HeadSHA}},
			Runs: []ghRun{{ID: 901, Event: "pull_request", HeadSHA: pr.HeadSHA, Conclusion: "failure", Workflow: 1, UpdatedAt: "2026-01-01T00:00:01Z"}}},
	}}}
	deliveryMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = previous
		deliveryMu.Unlock()
	})
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, id) }); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
	var input, disposition string
	_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id='task:'||$1`, id).Scan(&disposition)
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT m.text FROM queued_message m JOIN execution x ON x.id=m.execution_id
		WHERE x.task_id=$1 AND x.id<>$2 UNION ALL SELECT m.text FROM message m JOIN execution x ON x.id=m.execution_id
		WHERE x.task_id=$1 AND x.id<>$2 LIMIT 1`, id, run).Scan(&input); err != nil {
		t.Fatalf("no worker turn after a failed stage (disposition %q): %v", disposition, err)
	}
	if !strings.Contains(input, "stage pr_failed") || !strings.Contains(input, "actions/runs/901") {
		t.Fatalf("worker turn lacks the failed stage and cause: %q", input)
	}
}

// T-FLT-1116: a GitHub cache key never stands for a GitLab merge request or a change on another host.
func TestChangeForgeKeyHost(t *testing.T) {
	const repo = "invented/project"
	for _, tc := range []struct {
		key, url string
		want     bool
	}{
		{repo, "https://github.com/invented/project/pull/1", true},
		{repo, "", true},
		{repo, "https://gitlab.example.com/invented/project/-/merge_requests/1", false},
		{repo, "https://git.example.org/invented/project/pull/1", false},
		{"gitlab:gitlab.example.com/" + repo, "https://gitlab.example.com/invented/project/-/merge_requests/1", true},
		{"gitlab:other.example.com/" + repo, "https://gitlab.example.com/invented/project/-/merge_requests/1", false},
	} {
		if got := changeForgeKey(tc.key, repo, tc.url, nil); got != tc.want {
			t.Errorf("changeForgeKey(%q, %q) = %t, want %t", tc.key, tc.url, got, tc.want)
		}
	}
}

// T-FLT-1116: a change closed without a merge does not block complete_with_gap.
func TestClosedChangeDoesNotBlockCompleteWithGap(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, id, project, awaitingDeliveryProof)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
	pr := installedRecoveryTestPR(sid, time.Now().Add(-time.Hour))
	pr.Stage, pr.Delivered, pr.MergedAt, pr.MergeSHA = "closed", false, "", ""
	lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
		id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr}), deliveryCheckKey(id, "", pr))
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		plan, err := planRecoveryDeliveredGapFor(q, task, nil)
		if err != nil || plan.kind != gapChangeClosed {
			t.Errorf("closed change plan = %+v, %v", plan, err)
			return nil
		}
		return completeDeliveredWithGap(q, task, plan)
	}); err != nil {
		t.Fatal(err)
	}
}

// T-FLT-1116: the GitHub failure of the exact head is named with its run link (the cache key is the repository).
func TestFailedDeliveryCauseGitHubRun(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, id, project, awaitingDeliveryProof)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
	pr := installedRecoveryTestPR(sid, time.Now().Add(-time.Hour))
	pr.Stage, pr.Delivered, pr.MergedAt, pr.MergeSHA = string(contract.DeliveryStagePrFailed), false, "", ""
	lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
		id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr}), deliveryCheckKey(id, "", pr))
	branch := pr.Branch
	now := time.Now()
	deliveryMu.Lock()
	previous := deliveryLast
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{githubPublicRepo: {
		projects: []string{project},
		items:    []contract.DeliveryItem{{Repo: githubPublicRepo, Number: 42, Branch: &branch, Stage: contract.DeliveryStagePrFailed, HeadSha: &pr.HeadSHA}},
		ci: deliveryEvidence{ReadAt: now, OpenListReadAt: now,
			Changes: map[int64]deliveryRevision{42: {Branch: branch, Head: pr.HeadSHA}},
			Runs: []ghRun{{ID: 555, Event: "pull_request", HeadSHA: pr.HeadSHA, Conclusion: "failure", Workflow: 1, UpdatedAt: "2026-01-01T00:00:01Z"},
				{ID: 556, Event: "pull_request", HeadSHA: strings.Repeat("c", 40), Conclusion: "failure", Workflow: 1, UpdatedAt: "2026-01-01T00:00:09Z"},
				{ID: 557, Event: "pull_request", HeadSHA: pr.HeadSHA, Conclusion: "failure", Workflow: 2, UpdatedAt: "2026-01-01T00:00:02Z"},
				{ID: 558, Event: "pull_request", HeadSHA: pr.HeadSHA, Conclusion: "success", Workflow: 2, UpdatedAt: "2026-01-01T00:00:03Z"}}},
	}}}
	deliveryMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = previous
		deliveryMu.Unlock()
	})
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		got := failedDeliveryCause(q, task)
		if !strings.Contains(got, "actions/runs/555") || strings.Contains(got, "556") || strings.Contains(got, "557") || !strings.Contains(got, pr.HeadSHA) {
			t.Errorf("cause = %q, want the failed run of the exact head", got)
		}
		// Another head observed for the branch, or another forge host, never lends its cause.
		other := strings.Repeat("d", 40)
		deliveryMu.Lock()
		deliveryLast.repos[githubPublicRepo].items[0].HeadSha = &other
		deliveryMu.Unlock()
		if got := failedDeliveryCause(q, task); strings.Contains(got, "actions/runs") || !strings.Contains(got, "stage pr_failed") {
			t.Errorf("a different observed head produced %q, want the generic cause", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// T-FLT-1116: the retry names the exact change. The forge's observed failing head wins over an older retained head,
// and another GitLab host caching the same repository path, branch and head never supplies the cause.
func TestFailedDeliveryCauseExactChange(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, other, repo = "gitlab.example.com", "gitlab.other.example", "invented/project"
	project := installedRecoveryTestProject(t, e, doc{"remote": "https://" + host + "/" + repo + ".git", "forge": "gitlab"})
	newHead := strings.Repeat("d", 40)
	for _, tc := range []struct {
		name        string
		observed    bool // the own host observes a newer failing head with pipeline 88
		otherFailed bool // the other host caches the same path, branch and head with failed pipeline 99
		want, never []string
	}{
		{"observed head wins over the retained head", true, false, []string{newHead, "pipelines/88"}, []string{strings.Repeat("a", 40)}},
		{"another host's pipeline is not this change's", false, true, []string{"needs a rebase"}, []string{"pipeline 99", other}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			now := time.Now().UTC()
			pr := installedRecoveryTestPR(sid, now.Add(-2*time.Hour))
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, id, project, awaitingDeliveryProof)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
			own := glMR{IID: 131, SHA: pr.HeadSHA, SourceBranch: pr.Branch, UpdatedAt: now.Format(time.RFC3339),
				DetailedMergeStatus: "need_rebase", MergeWhenPipelineSucceeds: true, WebURL: "https://" + host + "/" + repo + "/-/merge_requests/131"}
			if tc.observed {
				own.SHA, own.DetailedMergeStatus = newHead, ""
				own.HeadPipeline = &glMRPipeline{ID: 88, SHA: newHead, Status: "failed"}
			}
			repos := map[string]*deliveryRepo{}
			ownItems, _ := gitlabDeliveryStages(project, host, repo, glRepo{open: []glMR{own}}, now)
			repos["gitlab:"+host+"/"+repo] = &deliveryRepo{projects: []string{project}, items: ownItems, ci: gitLabDeliveryFacts(glRepo{open: []glMR{own}}, now)}
			if tc.otherFailed {
				foreign := own
				foreign.IID, foreign.DetailedMergeStatus, foreign.WebURL = 7, "", "https://"+other+"/"+repo+"/-/merge_requests/7"
				foreign.HeadPipeline = &glMRPipeline{ID: 99, SHA: own.SHA, Status: "failed"}
				items, _ := gitlabDeliveryStages(project, other, repo, glRepo{open: []glMR{foreign}}, now)
				repos["gitlab:"+other+"/"+repo] = &deliveryRepo{projects: []string{project}, items: items, ci: gitLabDeliveryFacts(glRepo{open: []glMR{foreign}}, now)}
			}
			deliveryMu.Lock()
			previous := deliveryLast
			deliveryLast = deliveryState{repos: repos}
			deliveryMu.Unlock()
			t.Cleanup(func() {
				deliveryMu.Lock()
				deliveryLast = previous
				deliveryMu.Unlock()
			})
			pr.Repo, pr.Number, pr.URL, pr.Stage, pr.Delivered = repo, 131, own.WebURL, string(contract.DeliveryStagePrFailed), false
			pr.MergedAt, pr.MergeSHA = "", ""
			lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
				id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: false}), deliveryCheckKey(id, "", pr))
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				got := failedDeliveryCause(q, task)
				for _, w := range tc.want {
					if !strings.Contains(got, w) {
						t.Errorf("cause = %q, want %q", got, w)
					}
				}
				for _, n := range tc.never {
					if strings.Contains(got, n) {
						t.Errorf("cause = %q names %q of another head or forge", got, n)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// T-FLT-1116 wake order for a stopped awaiting-recovery task with an idle open change: a pending reply and an
// expired lease keep their own settlement; only the unproven, unexpired, reply-free case surfaces the idle change.
func TestStoppedTaskIdleChangeWakeOrder(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, repo = "gitlab.example.com", "invented/project"
	project := installedRecoveryTestProject(t, e, doc{"remote": "https://" + host + "/" + repo + ".git", "forge": "gitlab"})
	for _, tc := range []struct {
		name                                           string
		expired, pend, blocked, proof                  bool
		want                                           string
		draft, failed, grant, reply                    bool
		reconcile, newerProof                          bool
		rekey, sameKey, owner                          bool
		firstProof, ready, handout                     bool
		otherChange, terminalAtPoll                    bool
		newDraftHead                                   bool
		pollFailure, receiptOnly, noBinding, mixedCase bool
	}{
		{name: "unfinished draft continues", draft: true},
		{name: "unfinished draft with retained pr_open continues", proof: true, draft: true, reconcile: true, handout: true},
		{name: "failed repository read withholds start until recovery", proof: true, draft: true, reconcile: true, handout: true, pollFailure: true},
		{name: "host publishing receipt alone waits for provider evidence", draft: true, receiptOnly: true, want: "awaiting draft observation"},
		{name: "retained draft with only host receipt waits", proof: true, draft: true, receiptOnly: true, want: "awaiting draft observation"},
		{name: "unfinished draft without exact identity does not admit", draft: true, noBinding: true, want: "awaiting draft observation"},
		{name: "mixed case configured repository binds canonical request", draft: true, mixedCase: true, reconcile: true, firstProof: true},
		{name: "first retained proof of the admitted draft preserves ownership", draft: true, reconcile: true, firstProof: true},
		{name: "first retained proof of another request supersedes", draft: true, reconcile: true, firstProof: true, otherChange: true},
		{name: "merge after placement blocks the first host poll", proof: true, draft: true, reconcile: true, handout: true, terminalAtPoll: true},
		{name: "ready replaces draft ownership at the same head and stage", proof: true, draft: true, reconcile: true, ready: true},
		{name: "draft state from a changed head cannot authorize the retained head", proof: true, draft: true, reconcile: true, newDraftHead: true},
		{name: "a proof key refresh preserves the same draft", proof: true, draft: true, reconcile: true, rekey: true, failed: true},
		{name: "new proof supersedes an admitted draft continuation", proof: true, draft: true, reconcile: true, newerProof: true},
		{name: "terminal evidence also supersedes at the old proof key", proof: true, draft: true, reconcile: true, newerProof: true, sameKey: true},
		{name: "ordinary owner input supersedes the admitted draft continuation", proof: true, draft: true, reconcile: true, owner: true},
		{name: "incomplete report with retained pr_open continues", proof: true, draft: true, failed: true},
		{name: "incomplete report on published draft continues when grant is ready", draft: true, failed: true, grant: true},
		{name: "grant reply continues the draft once provisioned", draft: true, failed: true, grant: true, reply: true},
		{name: "idle change surfaces", want: "idle pull request"},
		{name: "expired lease keeps its settlement", expired: true, want: "recovery lease exhausted"},
		{name: "pending reply keeps its wake", pend: true},
		{name: "retained pr_open keeps its own path", proof: true},
		{name: "unreconciled reply receipt blocks first", blocked: true, want: "technical recovery blocked"},
		{name: "unreconciled reply receipt blocks before an expired lease", expired: true, blocked: true, want: "technical recovery blocked"},
		{name: "unreconciled reply receipt blocks before a retained pr_open and expired lease",
			expired: true, blocked: true, proof: true, want: "technical recovery blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			lifecycleSQL(t, e, "UPDATE execution SET project_id=$2,state='cancelled',ended_at=now() WHERE id=$1", run, project)
			if tc.failed {
				lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',data='{"report":{"outcome":"failed"}}' WHERE id=$1`, run)
			}
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, id, project, awaitingRecovery)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
			deadline := time.Now().Add(time.Hour)
			if tc.expired {
				deadline = time.Now().Add(-time.Minute)
			}
			lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,turns) VALUES($1,$2,$3,0)`, id, project, deadline)
			if tc.pend {
				qid := newID()
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,task_id,session_id,execution_id,asked_by,text,answer,answered_at)
					VALUES($1,'agent_question','answered',$2,$3,$4,'execution:'||$4,'Where?','Here',now())`, qid, id, sid, run)
				lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,project_id) VALUES('reply:'||$1,'reply',$1,$2,$3)`, qid, id, project)
			}
			if tc.blocked {
				qid := newID()
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,task_id,session_id,execution_id,asked_by,text,answer,answered_at)
					VALUES($1,'agent_question','answered',$2,$3,$4,'execution:'||$4,'Where?','Here',now())`, qid, id, sid, run)
				lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,project_id,disposition) VALUES('reply:'||$1,'reply',$1,$2,$3,'reply receipt needs recovery')`, qid, id, project)
			}
			if tc.proof {
				pr := installedRecoveryTestPR(sid, time.Now().Add(-time.Hour))
				pr.Stage, pr.Delivered, pr.MergedAt, pr.MergeSHA = string(contract.DeliveryStagePrOpen), false, "", ""
				lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
					id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr}), deliveryCheckKey(id, "", pr))
			}
			branch := "fleet/" + sid
			observed := &deliveryRepo{projects: []string{project}, ci: deliveryEvidence{ReadAt: time.Now().Add(3 * time.Second), OpenListReadAt: time.Now().Add(-2 * time.Second)},
				items: []contract.DeliveryItem{{Repo: githubPublicRepo, Number: 42, Branch: &branch, Stage: contract.DeliveryStagePrOpen, HeadSha: ptr(strings.Repeat("a", 40)), IsDraft: ptr(tc.draft)}}}
			observed.items[0].ProjectId = project
			observed.ci.ReadProject = project
			observed.ci.OpenListStartedAt = observed.ci.OpenListReadAt.Add(-time.Second)
			observed.ci.OpenHeads = map[int64]string{42: strings.Repeat("a", 40)}
			if tc.noBinding {
				observed.items[0].Url = "https://unrelated.invalid/pull/42"
			}
			if tc.mixedCase {
				observed.items[0].Repo = "TaskQOrg/Fleet"
			}
			repos := map[string]*deliveryRepo{githubPublicRepo: observed}
			if tc.receiptOnly {
				delete(repos, githubPublicRepo)
				rec := contract.PublishingRecord{Provider: contract.PublishingProviderGithub, Host: "github.com",
					Repo: githubPublicRepo, ProjectId: project, Number: 42, Branch: &branch,
					HeadSha: ptr(strings.Repeat("a", 40)), SourceExecutionId: &run, State: ptr("OPEN"),
					Stage: string(contract.DeliveryStagePrOpen), IsDraft: ptr(true)}
				key := publishingRecordKey(project, rec)
				pubMu.Lock()
				pubRecords[key] = cachedPublishingRecord{PublishingRecord: rec, observedAt: time.Now()}
				pubMu.Unlock()
				t.Cleanup(func() {
					pubMu.Lock()
					delete(pubRecords, key)
					pubMu.Unlock()
				})
			}
			if tc.grant {
				delete(repos, githubPublicRepo)
				scoped := *observed
				scoped.items = slices.Clone(observed.items)
				scoped.items[0].Repo = repo
				repos["gitlab:"+host+"/"+repo] = &scoped
				rec := contract.PublishingRecord{Provider: contract.PublishingProviderGitlab, Host: host, Repo: repo,
					ProjectId: project, Number: 42, Branch: &branch, HeadSha: ptr(strings.Repeat("a", 40)),
					SourceExecutionId: &run, State: ptr("OPEN"), Stage: string(contract.DeliveryStagePrOpen), IsDraft: ptr(true)}
				key := publishingRecordKey(project, rec)
				pubMu.Lock()
				pubRecords[key] = cachedPublishingRecord{PublishingRecord: rec, observedAt: time.Now()}
				pubMu.Unlock()
				t.Cleanup(func() {
					pubMu.Lock()
					delete(pubRecords, key)
					pubMu.Unlock()
				})
			}
			deliveryMu.Lock()
			previous := deliveryLast
			deliveryLast = deliveryState{repos: repos}
			deliveryMu.Unlock()
			t.Cleanup(func() {
				deliveryMu.Lock()
				deliveryLast = previous
				deliveryMu.Unlock()
			})
			grant, grantQuestion := newID(), newID()
			if tc.grant {
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,project_id,task_id,session_id,execution_id,asked_by,text,answer,answered_at,data)
					VALUES($1,'agent_question','answered',$2,$3,$4,$5,'execution:'||$5,'Grant read access','Approve',now(),$6)`,
					grantQuestion, project, id, sid, run, jsonBytes(doc{"access": doc{"grant": grant}}))
				lifecycleSQL(t, e, `INSERT INTO access_server(id,address,host_key) VALUES($1,'127.0.0.1','invented')`, grant)
				lifecycleSQL(t, e, `INSERT INTO access_grant(id,project_id,server_id,kind,level,state,request_id,asked_by,question_id)
					VALUES($1,$2,$1,'files','read','provisioning',$1,$3,$4)`, grant, project, testOwnerEmail, grantQuestion)
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					task, err := taskLoad(q, id)
					if err != nil {
						return err
					}
					if tc.reply {
						return q.db().TaskWakeAnswer(q.ctx(), grantQuestion)
					}
					return taskRecoveryProblem(q, task, run, sid, errRecoveryDeliveryPending.Error(), recoveryRetryRefused)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, id) }); err != nil {
				t.Fatal(err)
			}
			runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
			if tc.grant {
				wakeID, statusColumn := "task:"+id, "disposition"
				if tc.reply {
					wakeID, statusColumn = "reply:"+grantQuestion, "wait_reason"
					runLifecycleWake(t, e, wakeID, time.Now().Add(time.Second))
				}
				var waiting string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(to_jsonb(w)->>$2,'') FROM task_wake w WHERE id=$1`, wakeID, statusColumn).
					Scan(&waiting); err != nil || waiting != "awaiting access grant" {
					t.Fatalf("provisioning grant wake = %q (%v)", waiting, err)
				}
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					return accessGrantTransition(q, grant, "ready")
				}); err != nil {
					t.Fatal(err)
				}
				now := time.Now().Add(7 * time.Second)
				if tc.reply {
					runLifecycleWake(t, e, wakeID, now)
				}
				runLifecycleWake(t, e, "task:"+id, now)
			}
			var disposition string
			_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id='task:'||$1`, id).Scan(&disposition)
			waitingForDraft := tc.want == "awaiting draft observation"
			if waitingForDraft {
				var due time.Time
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT next_attempt_at FROM task_wake WHERE id='task:'||$1", id).Scan(&due); err != nil ||
					disposition != "" || due.Before(time.Now().Add(30*time.Second)) {
					t.Errorf("draft custody retry was not scheduled: disposition=%q due=%v err=%v", disposition, due, err)
				}
			} else if disposition != tc.want {
				t.Fatalf("disposition = %q, want %q", disposition, tc.want)
			}
			var turns, problems int
			err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE task_id=$1 AND session_id=$2),
				(SELECT count(*) FROM problem WHERE state='open' AND cause='problem:task-recovery:'||$1||':delivery')`, id, sid).
				Scan(&turns, &problems)
			wantTurns := 1
			if tc.draft && !tc.receiptOnly && !tc.noBinding {
				wantTurns = 2
			}
			if err != nil || turns != wantTurns || (problems == 1) != (tc.want == "idle pull request") {
				t.Fatalf("executions=%d idle-change Problems=%d for disposition %q (%v)", turns, problems, disposition, err)
			}
			if waitingForDraft {
				deliveryMu.Lock()
				observed.items[0].Url = ""
				repos[githubPublicRepo] = observed
				deliveryMu.Unlock()
				runLifecycleWake(t, e, "task:"+id, time.Now().Add(2*time.Minute))
				var admitted, spent int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT turns,
					(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='stopped_turn_restart')
					FROM task_recovery WHERE task_id=$1`, id).Scan(&spent, &admitted); err != nil || spent != 1 || admitted != 1 {
					t.Fatalf("confirmed source should admit exactly once: spent=%d admitted=%d err=%v", spent, admitted, err)
				}
			}
			if !tc.reconcile {
				return
			}
			var replacement, before string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT e.id,e.state::text FROM task_recovery r
				JOIN execution e ON e.id=r.execution_id WHERE r.task_id=$1`, id).Scan(&replacement, &before); err != nil || before != "preparing" {
				t.Fatalf("admission execution=%q state=%q err=%v", replacement, before, err)
			}
			if tc.firstProof {
				pr := installedRecoveryTestPR(sid, time.Now().Add(-time.Hour))
				pr.Stage, pr.Delivered, pr.MergedAt, pr.MergeSHA = string(contract.DeliveryStagePrOpen), false, "", ""
				if tc.otherChange {
					pr.Number++
					pr.URL = "https://github.com/taskqorg/fleet/pull/43"
				}
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					task, err := taskLoad(q, id)
					if err != nil {
						return err
					}
					return retainTaskDelivery(q, task, pr)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.ready || tc.newDraftHead {
				deliveryMu.Lock()
				if tc.ready {
					observed.items[0].IsDraft = ptr(false)
				} else {
					observed.items[0].HeadSha = ptr(strings.Repeat("b", 40))
					observed.ci.OpenHeads[42] = strings.Repeat("b", 40)
				}
				observed.ci.ReadAt = time.Now().Add(4 * time.Second)
				deliveryMu.Unlock()
			}
			if tc.rekey {
				lifecycleSQL(t, e, "UPDATE task_delivery_result SET verification_key=$2 WHERE task_id=$1", id, newID())
			}
			if tc.newerProof {
				pr := installedRecoveryTestPR(sid, time.Now().Add(-time.Hour))
				// A merge of the same change is a new outcome despite retaining its request, branch and head.
				lifecycleSQL(t, e, `UPDATE task_delivery_result SET proof=$2,
					verification_key=CASE WHEN $4::boolean THEN verification_key ELSE $3 END WHERE task_id=$1`,
					id, jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: true}), deliveryCheckKey(id, "", pr), tc.sameKey)
			}
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				allowed, _, err := taskAutomaticStartPreview(q, replacement)
				if err == nil && allowed == (tc.newerProof || tc.ready || tc.otherChange || tc.newDraftHead) {
					return fmt.Errorf("dispatch preview allowed=%t with new delivery proof=%t", allowed, tc.newerProof)
				}
				return err
			}); err != nil {
				t.Error(err)
			}
			runLifecycleWake(t, e, "task:"+id, time.Now().Add(15*time.Second))
			var after string
			var admissions, starts int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT e.state::text,
				(SELECT count(*) FROM audit_log WHERE target='task:'||e.task_id AND field='stopped_turn_restart'),
				(SELECT count(*) FROM command WHERE execution_id=e.id AND kind='start')
				FROM execution e WHERE e.id=$1`, replacement).Scan(&after, &admissions, &starts); err != nil {
				t.Fatal(err)
			}
			want := "preparing"
			if tc.newerProof || tc.ready || tc.otherChange || tc.newDraftHead {
				want = "cancelled"
			}
			if after != want || admissions != 1 || starts != 0 {
				t.Errorf("same admitted execution after lifecycle replay: got state=%s admits=%d starts=%d; want %s, one admit and no dispatch", after, admissions, starts, want)
			}
			if tc.rekey || tc.firstProof && !tc.otherChange {
				if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
					r, err := q.db().TaskRecoveryGet(q.ctx(), id)
					if err != nil {
						return err
					}
					r, progress, err := effectiveTaskRecovery(q, r)
					if err == nil && recoveryBudgetStopReason(r, progress) != "The recovery turn ended without new verified progress." {
						return fmt.Errorf("unchanged draft incorrectly earned progress: %v", progress)
					}
					return err
				}); err != nil {
					t.Error(err)
				}
			}
			if tc.handout {
				var pollSource func(failed bool)
				if tc.pollFailure {
					pollSource = func(failed bool) {
						deliveryMu.Lock()
						defer deliveryMu.Unlock()
						observed.checkedAt = time.Now().UTC()
						if failed {
							observed.problem = "fixture poll failed, retaining previous items and CI"
						} else {
							observed.problem = ""
							observed.ci.OpenListStartedAt = observed.checkedAt.Add(-time.Millisecond)
							observed.ci.OpenListReadAt = observed.checkedAt
						}
					}
				}
				assertDraftRecoveryHostStart(t, e, id, sid, replacement, tc.terminalAtPoll, pollSource, 1)
			}
			if tc.owner {
				const request = "draft-recovery-owner-input"
				e.opInto(t, "message_send", doc{"sessionId": sid, "requestId": request, "text": "Keep the current draft open."}, e.ownerHeaders(), &doc{})
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					return e.app.dispatchOne(q, replacement, nil, "", &dispatchStalls{})
				}); err != nil {
					t.Fatal(err)
				}
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					return agentPromoteOnly(q, sid)
				}); err != nil {
					t.Fatal(err)
				}
				var stop, ownerRun, ownerTask string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT stopped.state::text,stopped.data->>'automaticStop',
					turn.id,turn.task_id,(SELECT count(*) FROM command WHERE execution_id=stopped.id AND kind='start')
					FROM execution stopped JOIN message m ON m.session_id=stopped.session_id AND m.request_id=$2
					JOIN execution turn ON turn.id=m.execution_id WHERE stopped.id=$1`, replacement, request).
					Scan(&after, &stop, &ownerRun, &ownerTask, &starts); err != nil || after != "cancelled" ||
					stop != "superseded" || ownerRun == replacement || ownerTask != id || starts != 0 {
					t.Fatalf("owner priority: recovery=%s/%s, old starts=%d, owner=%s task=%s, err=%v", after, stop, starts, ownerRun, ownerTask, err)
				}
			}
		})
	}
}

// Use the standard command builder for deterministic fixture placement, then
// exercise real host handout and the started receipt over localhost HTTP.
func assertDraftRecoveryHostStart(t *testing.T, e *testCoordEnv, task, session, execution string, terminalBeforePoll bool, pollSource func(bool), wantAdmissions int) {
	t.Helper()
	host := "draft-recovery-" + execution[:8]
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	var command dispatchStartCommand
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		allowed, _, err := taskAutomaticStartAllowed(q, execution)
		if err != nil || !allowed {
			return fmt.Errorf("draft recovery start admission allowed=%t: %v", allowed, err)
		}
		run, err := executionGetAs[dispatchExecution](q, execution)
		if err != nil {
			return err
		}
		command, err = e.app.startCommand(q, &run, host, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if terminalBeforePoll {
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			t, err := taskLoad(q, task)
			if err != nil {
				return err
			}
			pr := installedRecoveryTestPR(session, time.Now())
			return retainTaskDelivery(q, t, pr)
		}); err != nil {
			t.Fatal(err)
		}
	}
	pollHost := func() contract.PollReply {
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path+"?wait=1ms", contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
			Load: testPlacementLoad(),
		}, headers)
		if code != http.StatusOK {
			t.Fatalf("host poll: HTTP %d %v", code, body)
		}
		var poll contract.PollReply
		if err := json.Unmarshal(jsonBytes(body), &poll); err != nil {
			t.Fatal(err)
		}
		return poll
	}
	if pollSource != nil {
		pollSource(true)
		runLifecycleWake(t, e, "task:"+task, time.Now().Add(30*time.Second))
		for _, c := range pollHost().Commands {
			if c.Start != nil && c.Start.ExecutionId == execution {
				t.Fatal("host poll authorized a start using the failed repository's old draft")
			}
		}
		var state string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM execution WHERE id=$1", execution).Scan(&state); err != nil || state != "preparing" {
			t.Fatalf("failed read lost preparing recovery: state=%q err=%v", state, err)
		}
		pollSource(false)
	}
	poll := pollHost()
	var handedOut int
	for _, cmd := range poll.Commands {
		if cmd.Start != nil && cmd.Start.Id == command.ID && cmd.Start.ExecutionId == execution && deref(cmd.Start.SessionId) == session {
			handedOut++
		}
	}
	wantHandouts := 1
	if terminalBeforePoll {
		wantHandouts = 0
	}
	if handedOut != wantHandouts {
		t.Fatalf("poll handed out %d matching starts, want %d: %v", handedOut, wantHandouts, poll.Commands)
	}
	wantState := "preparing"
	if !terminalBeforePoll {
		replayLaunchReceipt(t, e, headers, host, command.ID, execution, contract.ReceiptStatusStarted, "")
		wantState = "running"
	}
	var state, observation, startedSession string
	var started, handed bool
	var admissions, starts, spent int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT e.state::text,e.observation::text,e.session_id,e.started_at IS NOT NULL,
		c.handed_out,(SELECT count(*) FROM audit_log WHERE target='task:'||$3 AND field='stopped_turn_restart'),
		(SELECT count(*) FROM command WHERE execution_id=e.id AND kind='start'),
		(SELECT turns FROM task_recovery WHERE task_id=$3)
		FROM execution e JOIN command c ON c.execution_id=e.id WHERE e.id=$1 AND c.id=$2 AND e.task_id=$3`,
		execution, command.ID, task).Scan(&state, &observation, &startedSession, &started, &handed, &admissions, &starts, &spent); err != nil ||
		state != wantState || !terminalBeforePoll && observation != "confirmed" || startedSession != session ||
		started == terminalBeforePoll || handed == terminalBeforePoll || admissions != wantAdmissions || starts != 1 || spent != 1 {
		t.Fatalf("host start readback: state=%s/%s session=%s started=%t handed=%t admits=%d starts=%d spent=%d err=%v",
			state, observation, startedSession, started, handed, admissions, starts, spent, err)
	}
}

func TestAdmittedDraftRecoveryWaitsForRealForgePoll(t *testing.T) {
	testAdmittedDraftRecoveryWaitsForRealForgePoll(t, false)
}

func TestP2322DraftReplacementKeepsRecoveryFence(t *testing.T) {
	testAdmittedDraftRecoveryWaitsForRealForgePoll(t, true)
}

func testAdmittedDraftRecoveryWaitsForRealForgePoll(t *testing.T, cancelBeforeHandout bool) {
	t.Helper()
	e := openTestCoordinator(t, false)
	const project, host, repo = "draft-poll-project", "gitlab.example", "invented/draft"
	const independent, independentRepo = "draft-poll-independent", "invented/independent"
	const number = 42
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())
	headers := e.ownerHeaders()
	for _, fixture := range []struct{ project, repo string }{{project, repo}, {independent, independentRepo}} {
		e.opInto(t, "connections_create", doc{"name": fixture.project, "provider": "gitlab"}, headers, &doc{})
		e.opInto(t, "connections_set_access", doc{"connection": fixture.project, "access": doc{"projects": []string{fixture.project}}}, headers, &doc{})
		e.opInto(t, "connections_key_add", doc{"connection": fixture.project, "value": "fixture-only-" + fixture.project}, headers, &doc{})
		e.opInto(t, "project_create", doc{"id": fixture.project, "requestId": fixture.project, "content": doc{
			"settings": doc{"id": fixture.project, "name": fixture.project, "contextFiles": []string{"rules.md"},
				"repos": []doc{{"remote": "https://" + host + "/" + fixture.repo + ".git", "forge": "gitlab", "connection": fixture.project}}},
			"contextFiles": []doc{{"path": "rules.md", "text": "Isolated draft fixture."}},
		}}, headers, &doc{})
	}
	remote := "https://" + host + "/" + repo
	task, session, original := newID(), newID(), newID()
	lifecycleTask(t, e, task, session, original, "succeeded")
	lifecycleSQL(t, e, "UPDATE execution SET project_id=$2,state='cancelled' WHERE id=$1", original, project)
	lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", session, project)
	lifecycleSQL(t, e, "UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1", task, project, awaitingRecovery)
	lifecycleSQL(t, e, "INSERT INTO task_recovery(task_id,project_id,deadline,turns) VALUES($1,$2,$3,0)", task, project, time.Now().Add(time.Hour))

	branch, head, mrURL := "fleet/"+session, strings.Repeat("a", 40), fmt.Sprintf("%s/-/merge_requests/%d", remote, number)
	var unavailable atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-Fleet-Call-Id", newID())
		w.Header().Set("Content-Type", "application/json")
		tool := req.URL.Path[strings.LastIndexByte(req.URL.Path, '/')+1:]
		switch tool {
		case "mrs_open":
			scope := strings.Contains(req.URL.Path, "/"+independent+"/")
			if unavailable.Load() && !scope {
				http.Error(w, "fixture provider outage", http.StatusServiceUnavailable)
				return
			}
			readURL := mrURL
			if scope {
				readURL = fmt.Sprintf("https://%s/%s/-/merge_requests/%d", host, independentRepo, number)
			}
			_, _ = w.Write(jsonBytes([]glMR{{IID: number, State: "opened", SHA: head, Draft: true,
				SourceBranch: branch, TargetBranch: "main", WebURL: readURL}}))
		case "mrs_merged", "pipelines_running", "pipelines_pending", "pipelines_failed", "releases":
			_, _ = w.Write([]byte("[]"))
		default:
			t.Errorf("unexpected fixture operation: %s", tool)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	t.Setenv("FLEET_GATEWAY_URL", server.URL)
	deliveryMu.Lock()
	before, keyless, pending := deliveryLast, deliveryKeylessAt, deliveryPendingNotification
	deliveryLast, deliveryKeylessAt, deliveryPendingNotification = deliveryState{}, time.Now(), nil
	deliveryMu.Unlock()
	githubMu.Lock()
	cache := githubCache
	githubCache = map[string]githubCached{}
	githubMu.Unlock()
	t.Cleanup(func() {
		githubMu.Lock()
		githubCache = cache
		githubMu.Unlock()
		deliveryMu.Lock()
		deliveryLast, deliveryKeylessAt, deliveryPendingNotification = before, keyless, pending
		deliveryMu.Unlock()
	})
	pollSource := func(failed bool) {
		t.Helper()
		unavailable.Store(failed)
		githubMu.Lock()
		clear(githubCache)
		githubMu.Unlock()
		if err := deliveryPass(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		deliveryMu.Lock()
		got := deliveryLast.repos["gitlab:"+host+"/"+repo]
		deliveryMu.Unlock()
		if got == nil || (got.problem != "") != failed || len(got.items) != 1 || !isTrue(got.items[0].IsDraft) {
			t.Fatalf("Delivery poll failed=%t did not retain the draft fixture: %+v", failed, got)
		}
		other := selectedDeliveryChange{repoKey: "gitlab:" + host + "/" + independentRepo,
			repo: independentRepo, branch: branch, head: head, number: number, stage: contract.DeliveryStagePrOpen}
		if draft, known := providerDraftRecoveryObservation(independent, other); !draft || !known {
			t.Fatal("the independent project's successful open-list read did not confirm its draft")
		}
		if draft, known := providerDraftRecoveryObservation(project, other); draft || known {
			t.Fatal("another project's successful read authorized this project's draft")
		}
	}
	pollSource(false)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		row, err := taskLoad(q, task)
		if err != nil {
			return err
		}
		pr := deliveryMergedPR{Repo: repo, URL: mrURL, Branch: branch, Number: number, HeadSHA: head, Stage: "pr_open"}
		return retainTaskDelivery(q, row, pr)
	}); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
	var execution string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT execution_id FROM task_recovery WHERE task_id=$1", task).Scan(&execution); err != nil {
		t.Fatal(err)
	}
	wantAdmissions := 1
	if cancelBeforeHandout {
		var deadline time.Time
		var spent int
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT deadline,turns FROM task_recovery WHERE task_id=$1", task).Scan(&deadline, &spent); err != nil || spent != 1 {
			t.Fatalf("initial draft recovery binding: turns=%d err=%v", spent, err)
		}
		e.opInto(t, "execution_stop", doc{"executionId": execution}, headers, &doc{})
		stopped := execution
		// A new verified milestone makes the second recovery eligible without
		// using a duplicate draft observation as progress.
		prerequisite := newID()
		lifecycleSQL(t, e, "INSERT INTO task(id,project_id,title,state) VALUES($1,$2,'Completed independent fixture prerequisite','completed')", prerequisite, project)
		lifecycleSQL(t, e, "INSERT INTO task_dependency(task_id,depends_on_task_id,project_id) VALUES($1,$2,$3)", task, prerequisite, project)
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, task) }); err != nil {
			t.Fatal(err)
		}
		runLifecycleWake(t, e, "task:"+task, time.Now().Add(10*time.Second))
		var admitted string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM execution WHERE task_id=$1 AND id <> $2 AND id <> $3
			AND state='preparing'`, task, original, stopped).Scan(&admitted); err != nil {
			t.Fatalf("no replacement was submitted after cancelled draft recovery: %v", err)
		}
		var nextDeadline time.Time
		var progress []string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT execution_id,deadline,turns,progress FROM task_recovery WHERE task_id=$1",
			task).Scan(&execution, &nextDeadline, &spent, &progress); err != nil || execution != admitted ||
			!nextDeadline.Equal(deadline) || spent != 1 || !slices.ContainsFunc(progress, func(mark string) bool {
			return strings.HasPrefix(mark, "draft-recovery:") && strings.Contains(mark, head)
		}) {
			t.Fatalf("replacement lost draft binding or spent another turn: unchanged=%t deadline=%v want=%v turns=%d progress=%q err=%v",
				execution == stopped, nextDeadline, deadline, spent, progress, err)
		}
		wantAdmissions++
	}
	assertDraftRecoveryHostStart(t, e, task, session, execution, false, pollSource, wantAdmissions)
}

// T-FLT-1116: a task awaiting recovery whose last turn was stopped gets a recovery turn, not silence.
func TestAwaitingRecoveryAfterStoppedTurnStartsRecovery(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "running")
	lifecycleSQL(t, e, "UPDATE task SET project_id='hello-world' WHERE id=$1", taskID)
	lifecycleSQL(t, e, "UPDATE session SET project_id='hello-world' WHERE id=$1", sid)
	lifecycleSQL(t, e, "UPDATE execution SET project_id='hello-world',state='cancelled',observation='confirmed' WHERE id=$1", run)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, taskID, awaitingRecovery)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, taskID) }); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	var recovery db.TaskRecovery
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
		recovery, err = q.db().TaskRecoveryGet(q.ctx(), taskID)
		return err
	}); err != nil || recovery.Turns != 1 || deref(recovery.ExecutionID) == "" {
		var disposition string
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id='task:'||$1`, taskID).Scan(&disposition)
		var st, wr, qs string
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text,coalesce(wait_reason,''),coalesce((SELECT string_agg(kind||':'||state||':'||left(text,80),'|') FROM question WHERE task_id=$1),'') FROM task WHERE id=$1`, taskID).Scan(&st, &wr, &qs)
		t.Logf("task=%s wait=%q questions=%q", st, wr, qs)
		t.Fatalf("no recovery turn after a stopped run: %+v, %v; disposition=%q", recovery, err, disposition)
	}
	var marks int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field=$2 AND value->>'head'=$3`,
		taskID, stoppedTurnRestartField, run).Scan(&marks); err != nil || marks != 1 {
		t.Fatalf("restart marks for the stopped turn = %d, %v; want 1", marks, err)
	}
}

// T-FLT-1116 budget guard: a stopped turn earns one automatic restart. If the same stopped turn is still the latest
// execution after its restart, the wake names the blocker instead of spending another run.
func TestStoppedTurnRestartsOnce(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "running")
	lifecycleSQL(t, e, "UPDATE task SET project_id='hello-world' WHERE id=$1", taskID)
	lifecycleSQL(t, e, "UPDATE session SET project_id='hello-world' WHERE id=$1", sid)
	lifecycleSQL(t, e, "UPDATE execution SET project_id='hello-world',state='cancelled',observation='confirmed' WHERE id=$1", run)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, taskID, awaitingRecovery)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,project_id,target,field,actor,value) VALUES($1,'hello-world','task:'||$2,$3,'fleet',jsonb_build_object('repo','execution','head',$4::text))`,
		newID(), taskID, stoppedTurnRestartField, run)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, taskID) }); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	var turns, runs int
	_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(max(turns),0) FROM task_recovery WHERE task_id=$1`, taskID).Scan(&turns)
	_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE task_id=$1 AND kind='agent_run'`, taskID).Scan(&runs)
	if turns != 0 || runs != 1 {
		t.Fatalf("a second restart of the same stopped turn ran: turns=%d runs=%d", turns, runs)
	}
	var problems int
	_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE state='open' AND cause=$1`, taskRecoveryCause(taskID, "missing_result")).Scan(&problems)
	if problems != 1 {
		t.Fatalf("open missing_result problems = %d, want the blocker shown", problems)
	}
}

func TestLinkedDeliveryFencesRecoveryActions(t *testing.T) {
	e := openTestCoordinator(t, false)
	const gitLabHost, gitLabRepo = "gitlab.example.com", "invented/project"
	const gitLabRemote = "https://" + gitLabHost + "/" + gitLabRepo
	project := installedRecoveryTestProject(t, e, doc{"remote": gitLabRemote + ".git", "forge": "gitlab"})
	for _, tc := range []struct {
		name            string
		snapshot, proof contract.DeliveryStage
		published       string
		draft           bool
		outsideProject  bool
		pollFailure     string
		removedRepo     bool
		retired         bool
		reopened        bool
		changedHead     bool
		gitLabList      string
		wantPending     bool
		wantStage       contract.DeliveryStage
	}{
		{name: "snapshot open", snapshot: contract.DeliveryStagePrOpen, wantPending: true},
		{name: "snapshot draft", snapshot: contract.DeliveryStagePrOpen, draft: true, wantPending: true},
		{name: "retained open", proof: contract.DeliveryStagePrOpen, wantPending: true},
		{name: "combined draft", snapshot: contract.DeliveryStagePrOpen, proof: contract.DeliveryStagePrOpen, draft: true, wantPending: true},
		{name: "active CI", snapshot: contract.DeliveryStagePrCi, wantPending: true},
		{name: "later successful CI observation beats earlier publisher status", snapshot: contract.DeliveryStagePrCi,
			proof: contract.DeliveryStagePrCi, published: "OPEN", wantPending: true, wantStage: contract.DeliveryStagePrCi},
		{name: "later queued run beats earlier publisher status", snapshot: contract.DeliveryStageMqWait,
			published: "OPEN", wantPending: true, wantStage: contract.DeliveryStageMqWait},
		{name: "queued run preserves snapshot-only publisher reopen after retirement", snapshot: contract.DeliveryStageMqWait,
			retired: true, published: "OPEN", wantPending: true, wantStage: contract.DeliveryStageMqWait},
		{name: "queued run preserves publisher reopen with retained proof after retirement", snapshot: contract.DeliveryStageMqWait,
			proof: contract.DeliveryStagePrOpen, retired: true, published: "OPEN", wantPending: true, wantStage: contract.DeliveryStageMqWait},
		{name: "publisher reopen on a new head supersedes old queue activity", snapshot: contract.DeliveryStageMqWait,
			retired: true, published: "OPEN", changedHead: true, wantPending: true, wantStage: contract.DeliveryStagePrOpen},
		{name: "managed closure supersedes snapshot-only CI after the open list", snapshot: contract.DeliveryStagePrCi, published: "CLOSED"},
		{name: "open snapshot with failed checks", snapshot: contract.DeliveryStagePrFailed, wantPending: true},
		{name: "open snapshot with failed merge queue", snapshot: contract.DeliveryStageMqFailed, wantPending: true},
		{name: "retained open request with failed checks", proof: contract.DeliveryStagePrFailed, wantPending: true},
		{name: "queue wait", snapshot: contract.DeliveryStageMqWait, wantPending: true},
		{name: "queue CI", snapshot: contract.DeliveryStageMqCi, wantPending: true},
		{name: "release", proof: contract.DeliveryStageReleasing, wantPending: true},
		{name: "install", proof: contract.DeliveryStageInstalling, wantPending: true},
		{name: "managed open on renamed branch", published: "OPEN", wantPending: true},
		{name: "failed poll for another project preserves managed open evidence", published: "OPEN", pollFailure: "foreign", wantPending: true},
		{name: "failed poll for same project preserves managed open evidence", published: "OPEN", pollFailure: "scoped", wantPending: true},
		{name: "failed poll does not supersede a managed open read after earlier failed checks", published: "OPEN", snapshot: contract.DeliveryStagePrFailed, pollFailure: "scoped", wantPending: true},
		{name: "failed poll preserves last open snapshot", snapshot: contract.DeliveryStagePrOpen, pollFailure: "scoped", wantPending: true},
		{name: "failed poll preserves open PR previously in CI", snapshot: contract.DeliveryStagePrCi, pollFailure: "scoped", wantPending: true},
		{name: "managed closure replaces older open evidence", published: "CLOSED", snapshot: contract.DeliveryStagePrOpen, proof: contract.DeliveryStagePrOpen},
		{name: "managed retirement receipt replaces older open evidence", retired: true, snapshot: contract.DeliveryStagePrOpen, proof: contract.DeliveryStagePrOpen},
		{name: "retirement supersedes snapshot-only open list read before close", retired: true, snapshot: contract.DeliveryStagePrOpen},
		{name: "open list read after retirement restores pending delivery", retired: true, reopened: true, snapshot: contract.DeliveryStagePrOpen, wantPending: true},
		{name: "branch match in another project", outsideProject: true, snapshot: contract.DeliveryStagePrOpen},
		{name: "branch match in removed repository", removedRepo: true, snapshot: contract.DeliveryStagePrOpen},
		{name: "publishing record in another project", outsideProject: true, published: "OPEN"},
		{name: "complete GitLab open list omits retained MR", proof: contract.DeliveryStagePrOpen, gitLabList: "complete"},
		{name: "incomplete GitLab open list omits retained MR", proof: contract.DeliveryStagePrOpen, gitLabList: "incomplete", wantPending: true},
		{name: "closed proof and failed checks", snapshot: contract.DeliveryStagePrFailed, proof: "closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='technical recovery' WHERE id=$1`, id, project)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
			observationProject := project
			if tc.outsideProject {
				observationProject = "invented-other-project"
			}
			now := time.Now().UTC()
			if tc.snapshot != "" || tc.pollFailure != "" {
				branch := "fleet/" + sid
				repo := githubPublicRepo
				if tc.removedRepo {
					repo = "invented/removed-repo"
				}
				openReadAt := now.Add(-2 * time.Second)
				if tc.reopened {
					openReadAt = now.Add(2 * time.Second)
				}
				observed := &deliveryRepo{
					projects: []string{observationProject},
					ci:       deliveryEvidence{ReadAt: now.Add(3 * time.Second), OpenListReadAt: openReadAt},
				}
				if tc.snapshot == contract.DeliveryStageMqWait && tc.published != "" {
					observed.ci = githubDeliveryFacts(ghRepo{runs: []ghRun{{
						Event: "merge_group", Status: "queued", Branch: "gh-readonly-queue/main/pr-42-invented",
					}}}, observed.ci.ReadAt)
					observed.ci.OpenListReadAt = openReadAt
				}
				if tc.snapshot != "" {
					observed.items = []contract.DeliveryItem{
						{Repo: repo, Number: 41, Branch: &branch, Stage: contract.DeliveryStageMerged},
						{Repo: repo, Number: 42, Branch: &branch, Stage: tc.snapshot, IsDraft: &tc.draft, HeadSha: ptr(strings.Repeat("a", 40))},
					}
				}
				if tc.pollFailure != "" {
					observed.problem, observed.checkedAt = "invented forge error", now.Add(time.Hour)
					observed.ci.ReadAt = openReadAt
				}
				if tc.pollFailure == "foreign" {
					observed.projects = []string{"invented-other-project"}
				}
				deliveryMu.Lock()
				previous := deliveryLast
				deliveryLast = deliveryState{repos: map[string]*deliveryRepo{repo: observed}}
				deliveryMu.Unlock()
				t.Cleanup(func() {
					deliveryMu.Lock()
					deliveryLast = previous
					deliveryMu.Unlock()
				})
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				if tc.proof != "" {
					pr := installedRecoveryTestPR(sid, time.Now().Add(-time.Hour))
					pr.Stage, pr.Delivered = string(tc.proof), false
					if tc.gitLabList != "" {
						pr.Repo, pr.URL = gitLabRepo, gitLabRemote+"/-/merge_requests/42"
						pr.MergedAt, pr.MergeSHA = "", ""
					}
					if err := retainTaskDelivery(q, task, pr); err != nil {
						return err
					}
					if tc.gitLabList != "" {
						deliveryMu.Lock()
						previous := deliveryLast
						deliveryLast = deliveryState{repos: map[string]*deliveryRepo{
							"gitlab:" + gitLabHost + "/" + gitLabRepo: {
								projects: []string{project}, ci: deliveryEvidence{
									OpenListComplete: tc.gitLabList == "complete", OpenListReadAt: time.Now(),
								},
							},
						}}
						deliveryMu.Unlock()
						t.Cleanup(func() {
							deliveryMu.Lock()
							deliveryLast = previous
							deliveryMu.Unlock()
						})
					}
				}
				if tc.retired {
					pr := installedRecoveryTestPR(sid, now.Add(-time.Hour))
					row, err := q.db().ForgeRetirementBegin(q.ctx(), db.ForgeRetirementBeginParams{
						ID: newID(), ProjectID: project, RequestID: "invented-retirement-" + sid, Provider: "github",
						ForgeHost: "github.com", Repo: strings.ToUpper(pr.Repo), RequestNumber: pr.Number, SourceRef: pr.Branch,
						ExpectedHeadSha: pr.HeadSHA, DirectedBy: testOwnerEmail,
					})
					if err != nil {
						return err
					}
					if _, err := q.db().ForgeRetirementAdvance(q.ctx(), db.ForgeRetirementAdvanceParams{
						ID: row.ID, BeforeState: "closing", NextState: "done",
						ClosedAt: ptr(now.Add(-time.Second).Format(time.RFC3339Nano)), ClosedBy: ptr("invented-publisher"),
					}); err != nil {
						return err
					}
				}
				if tc.published != "" {
					rec := contract.PublishingRecord{
						ProjectId: observationProject, Provider: contract.PublishingProviderGithub, Host: "github.com", Repo: githubPublicRepo,
						Number: 42, Branch: ptr("renamed-branch"), SourceExecutionId: &run,
						Stage: string(contract.DeliveryStagePrOpen), State: &tc.published,
					}
					key := publishingRecordKey(observationProject, rec)
					observedAt := time.Now()
					if tc.wantStage != "" {
						rec.Branch, rec.HeadSha, rec.ChecksState = ptr("fleet/"+sid), ptr(strings.Repeat("a", 40)), ptr("completed")
						observedAt = now.Add(time.Second)
					}
					if tc.changedHead {
						rec.HeadSha = ptr(strings.Repeat("b", 40))
					}
					pubMu.Lock()
					pubRecords[key] = cachedPublishingRecord{PublishingRecord: rec, observedAt: observedAt}
					pubMu.Unlock()
					t.Cleanup(func() {
						pubMu.Lock()
						delete(pubRecords, key)
						pubMu.Unlock()
					})
				}
				if tc.wantStage != "" {
					stage, err := pendingRecoveryDeliveryStage(q, task)
					if err != nil || stage != tc.wantStage {
						t.Errorf("delivery stage = %q, %v, want %q", stage, err, tc.wantStage)
					}
				}
				observed, err := pendingRecoveryDeliveryStage(q, task)
				if err != nil {
					return err
				}
				for _, lock := range []bool{false, true} {
					for _, action := range []string{"retry", "fail", "offer"} {
						var want error
						if tc.wantPending && action != "offer" && !(action == "retry" && failedRecoveryDeliveryStage(observed)) {
							want = errRecoveryDeliveryPending // a failed stage is retryable (T-FLT-1116): the observer has nothing to prove
						}
						if got := recoveryControlReady(q, task, db.TaskAcceptanceExecutionRow{}, "delivery", action, lock, false); !errors.Is(got, want) {
							t.Errorf("%s (lock=%v) = %v, want %v", action, lock, got, want)
						}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func seedLegacyRecoveryDeadline(t *testing.T, e *testCoordEnv, task, project, execution string, deadline time.Time) string {
	t.Helper()
	problem, card := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,text,options,asked_by,addressed_to,data)
		VALUES($1,'operator_decision',$2,'Invented expired lease','["Cancel task"]','fleet',$3,
			jsonb_build_object('problemId',$4::text,'humanOnly',true,'stallEscalation',true,'escalation','work-stall',
				'stallKey',jsonb_build_object('TaskID',$5::text,'Kind','recovery_deadline')))`,
		card, project, testOwnerEmail, problem, task)
	lifecycleSQL(t, e, `INSERT INTO problem(id,project_id,cause,source,text,data,question_id,stall_since,stall_stage)
		VALUES($1,$2,$3,'task-recovery','Invented expired lease',jsonb_build_object('taskId',$4::text,
			'executionId',$5::text,'stallKind','recovery_deadline','ownerOnly',true),$6,$7,'owner')`,
		problem, project, taskRecoveryCause(task, legacyRecoveryDeadline), task, execution, card, deadline)
	return card
}

func assertLegacyRecoveryDeadlineClosed(t *testing.T, e *testCoordEnv, card string) {
	t.Helper()
	var question, problem string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.state,p.state FROM question q
		JOIN problem p ON p.id=q.data->>'problemId' WHERE q.id=$1`, card).Scan(&question, &problem); err != nil ||
		question != "withdrawn" || problem != "closed" {
		t.Fatalf("legacy question = %q, Problem = %q (%v)", question, problem, err)
	}
}

func assertRecoveryLeaseStall(t *testing.T, e *testCoordEnv, task, wantStage, wantOwner string) {
	t.Helper()
	var stage, owner string
	var cards int
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		coalesce((SELECT stall_stage FROM problem WHERE cause=$2 AND state='open'),''),
		coalesce((SELECT owner_bot_id FROM problem WHERE cause=$2 AND state='open'),''),
		(SELECT count(*) FROM question q JOIN problem p ON p.id=q.data->>'problemId'
		 WHERE q.state='open' AND q.data->>'stallEscalation'='true' AND p.data->>'taskId'=$1
		 AND p.data->>'stallKind' IN ('recovery_deadline','recovery_exhausted'))`,
		task, taskRecoveryCause(task, recoveryExhaustedStall)).Scan(&stage, &owner, &cards)
	if err != nil || stage != wantStage || owner != wantOwner || cards != 0 {
		t.Fatalf("expiry stall stage %q owner %q cards %d, want %q/%q/0 (%v)", stage, owner, cards, wantStage, wantOwner, err)
	}
}

func TestTaskCreateRequestIdentity(t *testing.T) {
	e := openTestCoordinator(t, false)
	headers := e.ownerHeaders()
	request := doc{"projectId": "hello-world", "title": "Retry fixture", "held": true, "requestId": "retry-fixture"}
	type response struct {
		status int
		body   map[string]any
	}
	replies := make(chan response, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			status, body := e.callJSON(t, "POST", "/api/ops/task_create", request, headers)
			replies <- response{status, body}
		}()
	}
	close(start)
	a, b := <-replies, <-replies
	if a.status != 200 || b.status != 200 || a.body["id"] != b.body["id"] || a.body["created"] == b.body["created"] {
		t.Fatalf("concurrent replies %+v and %+v", a, b)
	}
	for _, r := range []response{a, b} {
		if similar, ok := r.body["similarOpenTasks"].([]any); !ok || len(similar) != 0 {
			t.Fatalf("expected empty match array, got %v", r.body["similarOpenTasks"])
		}
	}
	id := a.body["id"].(string)
	var updated contract.TaskDetail
	e.opInto(t, "task_update", doc{"taskId": id, "title": "Updated after creation"}, headers, &updated)
	var replay contract.TaskCreateReply
	e.opInto(t, "task_create", request, headers, &replay)
	if replay.Id != id || replay.Title != "Updated after creation" || replay.Created == nil || *replay.Created {
		t.Fatalf("expected fresh replay, got %+v", replay)
	}
	request["title"] = "Changed intent"
	status, body := e.callJSON(t, "POST", "/api/ops/task_create", request, headers)
	if status != 409 || !strings.Contains(fmt.Sprint(body), "Request identity conflict") ||
		!strings.Contains(fmt.Sprint(body), a.body["code"].(string)) {
		t.Fatalf("conflicting replay %d %v", status, body)
	}
	request["requestId"] = strings.Repeat("å", 201)
	if status, body := e.callJSON(t, "POST", "/api/ops/task_create", request, headers); status != 400 {
		t.Fatalf("long request ID %d %v", status, body)
	}
}

func waitForBlockingPIDCount(t *testing.T, e *testCoordEnv, ctx context.Context, holderPID int32, minWaiters int) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var count int
		if err := e.ownerStore.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid))`, holderPID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count >= minWaiters {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %d waiters on pid %d (got %d)", minWaiters, holderPID, count)
		}
	}
}

// Requirement: in each task-lifecycle pass, the oldest wake >60s overdue waits for GLOBAL+DISPATCH
// (SET LOCAL lock_timeout='5s', reset once held) while other wakes and other queues keep try-lock.
// Risk: steady GLOBAL contention starves task wakes indefinitely on try-lock.
func TestTaskWakeOverdueWaitsOnGlobalLock(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()

	// Create two succeeded tasks with wakes: oldest is >60s overdue, newer is <=60s overdue.
	oldTask, oldSid, oldRun := newID(), newID(), newID()
	newTask, newSid, newRun := newID(), newID(), newID()
	lifecycleTask(t, e, oldTask, oldSid, oldRun, "succeeded")
	lifecycleTask(t, e, newTask, newSid, newRun, "succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id IN ($1,$2)`, oldRun, newRun)
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,next_attempt_at) VALUES
		($1,'task',$2,$2,now()-interval '2 minutes'),
		($3,'task',$4,$4,now()-interval '5 seconds')`,
		"task:"+oldTask, oldTask, "task:"+newTask, newTask)

	holderReady := make(chan int32, 1)
	releaseHolder := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHolder) }) }
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- e.appStore.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			var pid int32
			if err := q.tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
				return err
			}
			holderReady <- pid
			select {
			case <-releaseHolder:
			case <-ctx.Done():
			}
			return nil
		})
	}()

	// Stream of other writers waiting for GLOBAL while the holder holds it.
	var stopWriters atomic.Bool
	var writersWG sync.WaitGroup
	var holderJoined, passStarted, passJoined bool
	passDone := make(chan error, 1)
	t.Cleanup(func() {
		stopWriters.Store(true)
		release()
		cancel()
		writersWG.Wait()
		if passStarted && !passJoined {
			<-passDone
		}
		if !holderJoined {
			<-holderDone
		}
	})
	var holderPID int32
	select {
	case holderPID = <-holderReady:
	case err := <-holderDone:
		holderJoined = true
		t.Fatalf("GLOBAL holder exited before readiness: %v", err)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for GLOBAL holder readiness: %v", ctx.Err())
	}

	for range 3 {
		writersWG.Add(1)
		go func() {
			defer writersWG.Done()
			for !stopWriters.Load() && ctx.Err() == nil {
				_ = e.appStore.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
					time.Sleep(5 * time.Millisecond)
					return nil
				})
			}
		}()
	}
	waitForLocalLockQueue(t, ctx, &e.appStore.globalQueue, 3)

	// Start pass 1 while GLOBAL is held and 3 writers are queued; the oldest overdue wake must wait in PostgreSQL.
	k := newWorkKit(e.app, time.Now, 1)
	passStarted = true
	go func() {
		passDone <- k.passQueue(ctx, k.queue(taskWakeQueue))
	}()
	waitForBlockingPIDCount(t, e, ctx, holderPID, 1)

	// Release the initial holder while the stream of other writers continues contending for GLOBAL.
	release()
	if err := <-holderDone; err != nil {
		holderJoined = true
		t.Fatal(err)
	}
	holderJoined = true
	if err := <-passDone; err != nil {
		passJoined = true
		t.Fatal(err)
	}
	passJoined = true

	var oldDisp *string
	var oldAttempts int
	if err := e.ownerStore.pool.QueryRow(ctx, `SELECT disposition, attempts FROM task_wake WHERE id=$1`, "task:"+oldTask).Scan(&oldDisp, &oldAttempts); err != nil {
		t.Fatal(err)
	}
	if oldDisp == nil {
		// Allow a second pass if the first hit a transient contention edge.
		if err := k.passQueue(ctx, k.queue(taskWakeQueue)); err != nil {
			t.Fatal(err)
		}
		if err := e.ownerStore.pool.QueryRow(ctx, `SELECT disposition, attempts FROM task_wake WHERE id=$1`, "task:"+oldTask).Scan(&oldDisp, &oldAttempts); err != nil {
			t.Fatal(err)
		}
	}
	stopWriters.Store(true)
	writersWG.Wait()

	if oldDisp == nil || oldAttempts != 0 {
		t.Fatalf("oldest overdue wake did not commit within two passes: disposition=%v attempts=%d", oldDisp, oldAttempts)
	}

	// Verify lock_timeout is reset to the connection default after kitLockWait acquires GLOBAL+DISPATCH.
	var defaultTimeout, afterWaitTimeout string
	if err := e.appStore.Write(ctx, nil, nil, func(q *Request) error {
		if err := q.tx.QueryRow(ctx, "SHOW lock_timeout").Scan(&defaultTimeout); err != nil {
			return err
		}
		if err := kitLockWait(q, 5*time.Second, GLOBAL, DISPATCH); err != nil {
			return err
		}
		return q.tx.QueryRow(ctx, "SHOW lock_timeout").Scan(&afterWaitTimeout)
	}); err != nil {
		t.Fatal(err)
	}
	if afterWaitTimeout != defaultTimeout {
		t.Fatalf("lock_timeout after kitLockWait = %q, want default %q", afterWaitTimeout, defaultTimeout)
	}
}

// Requirement: a lock timeout (55P03) on an overdue wake is errKitSkip and leaves attempts unchanged.
// Risk: lock timeouts burn retry attempts and escalate a healthy wake into reconciliation exhausted.
func TestTaskWakeLockTimeoutKeepsAttemptsUnchanged(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()

	prevTimeout := taskWakeLockTimeout
	taskWakeLockTimeout = 80 * time.Millisecond
	t.Cleanup(func() { taskWakeLockTimeout = prevTimeout })

	task, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run)
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,next_attempt_at) VALUES($1,'task',$2,$2,now()-interval '2 minutes')`,
		"task:"+task, task)

	holderReady := make(chan struct{})
	releaseHolder := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- e.appStore.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			close(holderReady)
			<-releaseHolder
			return nil
		})
	}()
	<-holderReady

	k := newWorkKit(e.app, time.Now, 1)
	err := k.passQueue(ctx, k.queue(taskWakeQueue))
	close(releaseHolder)
	if herr := <-holderDone; herr != nil {
		t.Fatal(herr)
	}
	if err != nil {
		t.Fatalf("passQueue returned error on 55P03 lock timeout: %v", err)
	}

	var attempts int
	var lastErr, disp *string
	if err := e.ownerStore.pool.QueryRow(ctx, `SELECT attempts, last_error, disposition FROM task_wake WHERE id=$1`, "task:"+task).Scan(&attempts, &lastErr, &disp); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 || lastErr != nil || disp != nil {
		t.Fatalf("wake after lock timeout: attempts=%d last_error=%v disposition=%v; want 0, nil, nil", attempts, lastErr, disp)
	}
}

// Requirement: other kit queues still do not wait on busy locks.
// Risk: accidentally enabling lock waits on all queues blocks unrelated lanes.
func TestOtherKitQueuesDoNotWaitOnBusyLock(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()

	holderReady := make(chan struct{})
	releaseHolder := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- e.appStore.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			close(holderReady)
			<-releaseHolder
			return nil
		})
	}()
	<-holderReady

	var skipped bool
	other := &kitQueue{
		Name:   "other-try-lock-test",
		Period: time.Minute,
		Limit:  1,
		Due: func(*Request, time.Time, int) ([]*kitClaim, error) {
			return []*kitClaim{{Key: "item-1", Guard: []any{int32(0)}}}, nil
		},
		Step: func(q *Request, _ time.Time, _ *kitClaim) error {
			err := kitLock(q, GLOBAL)
			if errors.Is(err, errKitSkip) {
				skipped = true
			}
			return err
		},
		Retry: kitRetry{Table: "task_wake", Key: "id", Guard: "false", Class: func(error) string { return "err" }},
	}
	k := newWorkKit(e.app, time.Now, 1)
	k.queues = append(slices.Clone(k.queues), other)
	k.health[other.Name] = &kitHealthState{}

	start := time.Now()
	err := k.passQueue(ctx, other)
	elapsed := time.Since(start)

	close(releaseHolder)
	if herr := <-holderDone; herr != nil {
		t.Fatal(herr)
	}
	if err != nil || !skipped {
		t.Fatalf("other queue: err=%v skipped=%v; want nil, true", err, skipped)
	}
	if elapsed > time.Second {
		t.Fatalf("other queue waited %s on busy GLOBAL lock; want immediate try-lock skip", elapsed)
	}
}

// Requirement: busy-lock skips lasting >5 minutes raise one work-stalled finding naming the queue, lock and age,
// and clear when the queue commits a step.
// Risk: persistent lock starvation goes unseen by Problems duty.
func TestWorkKitBusyLockSkipStallFinding(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()

	task, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run)
	// Keep next_attempt_at within taskWakeOverdueAfter of t0 so passQueue uses try-lock and skips immediately.
	t0 := time.Now()
	dueAt := t0.Add(-10 * time.Second)
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,next_attempt_at) VALUES($1,'task',$2,$2,$3)`,
		"task:"+task, task, dueAt)

	prevTimeout := taskWakeLockTimeout
	taskWakeLockTimeout = 50 * time.Millisecond
	t.Cleanup(func() { taskWakeLockTimeout = prevTimeout })

	var nowMu sync.Mutex
	fakeNow := t0
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return fakeNow
	}
	setNow := func(ts time.Time) {
		nowMu.Lock()
		fakeNow = ts
		nowMu.Unlock()
	}

	k := newWorkKit(e.app, clock, 1)
	prevKit, hadPrev := kitDefault.Load(e.app)
	kitDefault.Store(e.app, k)
	t.Cleanup(func() {
		if hadPrev {
			kitDefault.Store(e.app, prevKit)
		} else {
			kitDefault.Delete(e.app)
		}
	})

	holderReady := make(chan struct{})
	releaseHolder := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- e.appStore.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			close(holderReady)
			<-releaseHolder
			return nil
		})
	}()
	<-holderReady

	// First busy-lock skip at t0.
	if err := k.passQueue(ctx, k.queue(taskWakeQueue)); err != nil {
		t.Fatal(err)
	}
	if _, ok := workStalled(e.app); ok {
		t.Fatal("workStalled fired immediately after first skip")
	}

	// Still under 5 minutes overdue: no finding.
	setNow(dueAt.Add(4*time.Minute + 59*time.Second))
	if err := k.passQueue(ctx, k.queue(taskWakeQueue)); err != nil {
		t.Fatal(err)
	}
	if _, ok := workStalled(e.app); ok {
		t.Fatal("workStalled fired before 5 minutes")
	}

	// Past 5 minutes overdue: exactly one work-stalled finding naming task-lifecycle, lock and age.
	setNow(dueAt.Add(5*time.Minute + 2*time.Second))
	if err := k.passQueue(ctx, k.queue(taskWakeQueue)); err != nil {
		t.Fatal(err)
	}
	finding, ok := workStalled(e.app)
	if !ok {
		t.Fatal("expected workStalled finding after >5 minutes of busy-lock skips")
	}
	if finding.Rule != "work-stalled" || finding.Cause != "problem:work:stalled" || finding.Value != 1 {
		t.Fatalf("unexpected finding header: %+v", finding)
	}
	msg := deref(finding.Text)
	for _, want := range []string{taskWakeQueue, GLOBAL, "5m2s"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("work-stalled text %q missing %q", msg, want)
		}
	}

	// Release GLOBAL and commit a step: the finding must clear.
	close(releaseHolder)
	if err := <-holderDone; err != nil {
		t.Fatal(err)
	}
	if err := k.passQueue(ctx, k.queue(taskWakeQueue)); err != nil {
		t.Fatal(err)
	}
	if f, ok := workStalled(e.app); ok {
		t.Fatalf("workStalled did not clear after committing a step: %+v", f)
	}
}

// Requirement: when settleIdleTask's acceptance request is refused with 409, the refusal reason is
// written to the task's audit once per execution and never dropped.
// Risk: missing automatic offers leave no audit trail explaining why acceptance was refused.
func TestSettleIdleTaskAudits409RefusalOncePerExecution(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, sid, run1 := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run1, "succeeded")
	// Leave execution.data empty so requestAcceptance refuses with 409 ("The agent process finished without a successful work report").
	const wantReason = "The agent process finished without a successful work report"

	wakeAndRun := func() {
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return wakeTask(q, task)
		}); err != nil {
			t.Fatal(err)
		}
		runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
	}

	wakeAndRun()
	wakeAndRun()

	var count int
	var reason string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), coalesce(max(value->>'reason'),'')
		FROM audit_log WHERE target='task:'||$1 AND field='acceptance_refused' AND value->>'executionId'=$2`,
		task, run1).Scan(&count, &reason); err != nil {
		t.Fatal(err)
	}
	if count != 1 || reason != wantReason {
		t.Fatalf("first execution refusal audit: count=%d reason=%q; want 1, %q", count, reason, wantReason)
	}

	// A second execution on the same task records its own refusal audit once.
	run2 := newID()
	lifecycleSQL(t, e, `DELETE FROM queued_message WHERE session_id=$1`, sid)
	lifecycleSQL(t, e, `DELETE FROM execution WHERE task_id=$1 AND state='preparing'`, task)
	lifecycleSQL(t, e, `UPDATE task SET state='in_progress',wait_reason=NULL WHERE id=$1`, task)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,ended_at)
		VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now()-interval '10 seconds',now())`,
		run2, task, sid, testOwnerEmail)
	wakeAndRun()
	wakeAndRun()

	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='acceptance_refused'`, task).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("total refusal audit rows across two executions = %d, want 2", count)
	}
}

// Requirement: long GLOBAL holds log the caller, route, execution and lock wait.
// Risk: long GLOBAL holders remain invisible during lock-contention diagnosis.
func TestGlobalLockHoldLogging(t *testing.T) {
	e := openTestCoordinator(t, false)
	var logged bytes.Buffer
	previousThreshold, previousWriter := globalHoldLogThreshold, log.Writer()
	globalHoldLogThreshold = 30 * time.Millisecond
	log.SetOutput(&logged)
	t.Cleanup(func() {
		globalHoldLogThreshold = previousThreshold
		log.SetOutput(previousWriter)
	})

	// Short hold: not logged.
	if err := e.appStore.Write(withWriteOperation(e.ctx, "short_global_op"), nil, []string{GLOBAL}, func(*Request) error {
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Long hold with explicit operation label.
	execution := newID()
	ctx := withWriteOperation(e.ctx, "slow_global_op")
	ctx = context.WithValue(ctx, actorKey{}, "execution:"+execution)
	ctx = context.WithValue(ctx, writeRouteKey{}, "POST /api/hosts/agent-tools")
	if err := e.appStore.Write(ctx, nil, []string{GLOBAL}, func(*Request) error {
		time.Sleep(45 * time.Millisecond)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Long hold without operation label falls back to Go caller name.
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(*Request) error {
		time.Sleep(45 * time.Millisecond)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var holds []string
	for _, line := range strings.Split(logged.String(), "\n") {
		if strings.Contains(line, "store: GLOBAL lock held") {
			holds = append(holds, line)
		}
	}
	if len(holds) != 2 {
		t.Fatalf("logged %d GLOBAL holds (%v), want 2", len(holds), holds)
	}
	want := fmt.Sprintf("by slow_global_op route=%q execution_id=%q lock_wait=", "POST /api/hosts/agent-tools", execution)
	if !strings.Contains(holds[0], want) || !strings.Contains(holds[1], "TestGlobalLockHoldLogging") {
		t.Fatalf("unexpected GLOBAL hold lines: %v", holds)
	}

	for _, line := range holds {
		if strings.Contains(line, "audit_phase=") {
			t.Fatalf("unrelated write acquired an audit phase: %s", line)
		}
	}

	// A lifecycle phase keeps its name on the same log line even without a parent span.
	globalHoldLogThreshold = 0
	logged.Reset()
	var phases [8]func(context.Context) error
	noop := func(context.Context) error { return nil }
	for i := range phases {
		phases[i] = noop
	}
	phases[7] = func(phaseCtx context.Context) error {
		return e.appStore.Write(phaseCtx, nil, []string{GLOBAL}, func(*Request) error { return nil })
	}
	if err := runTaskLifecycleAudit(ctx, noop, phases); err != nil {
		t.Fatal(err)
	}
	auditLines := logged.String()
	if strings.Count(auditLines, "store: GLOBAL lock held") != 1 ||
		!strings.Contains(auditLines, want) || !strings.Contains(auditLines, " audit_phase=run-budgets") {
		t.Errorf("expected one labelled audit hold with its original caller context, got %s", auditLines)
	}

	// Exercise the real raw route and operator path without slowing either down.
	e.app.agentHubOrigin = "https://mcp.fleet.example"
	logged.Reset()
	resp, err := http.PostForm(e.server.URL+"/oauth/token", url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"invented-expired-token"}, "client_id": {"invented-client"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(logged.String(), `route="POST /oauth/token"`) {
		t.Fatalf("raw route status=%d, log=%s", resp.StatusCode, logged.String())
	}

	logged.Reset()
	lifecycleTask(t, e, newID(), newID(), execution, "succeeded")
	rowLocks := make(chan *obs.Span, 1)
	obs.SetSink(func(span *obs.Span) {
		if span.Name == "tx.row-lock-wait.execution-task" {
			select {
			case rowLocks <- span:
			default:
			}
		}
	})
	defer obs.SetSink(nil)
	code, body := e.callJSON(t, "POST", "/api/ops/execution_stop", doc{"executionId": execution}, e.ownerHeaders())
	want = fmt.Sprintf(`by execution_stop route="POST /api/ops/{name}" execution_id=%q lock_wait=`, execution)
	if code != 200 || !strings.Contains(logged.String(), want) {
		t.Fatalf("operator stop status=%d reply=%v, log=%s", code, body, logged.String())
	}
	select {
	case span := <-rowLocks:
		if deref(span.ExecutionID) != execution {
			t.Fatalf("row-lock wait execution = %q, want %q", deref(span.ExecutionID), execution)
		}
	default:
		t.Fatal("operator stop emitted no execution-task row-lock wait span")
	}
}

// Requirement: promote.enqueue and promote.agent-enqueue end OK on pause/hold errors so a paused bot
// with queued wakes raises no error-spike Problem, while a real enqueue failure still does.
// Risk: pausing a bot with queued wakes keeps 100% failure error-spike Problems open.
func TestPausedBotQueuedWakesRaiseNoErrorSpike(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	botID := newID()
	var savedBot contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", doc{"botId": botID, "projectId": "specq", "baseRevision": 0,
		"settings": doc{"name": "Paused spike fixture", "purpose": "Verify hold spans", "profileId": "pm"}}, owner, &savedBot)
	var sid string
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		bot, err := readBotFull(q, botID)
		if err != nil {
			return err
		}
		session, err := botConversation(q, &bot, "")
		sid = session.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var paused contract.BotPauseReply
	e.opInto(t, "bot_pause", doc{"botId": botID, "paused": true}, owner, &paused)

	// Queue an addressed wake while paused.
	if err := e.app.store.Write(e.ctx, nil, []string{"session:" + sid}, func(q *Request) error {
		_, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &sid, RequestId: ptr("wake:paused-1"), Text: ptr("Hold me")}, "wake")
		return err
	}); err != nil {
		t.Fatal(err)
	}

	var spanMu sync.Mutex
	var captured []*obs.Span
	obs.SetSink(func(s *obs.Span) {
		spanMu.Lock()
		captured = append(captured, s)
		spanMu.Unlock()
	})
	t.Cleanup(func() { obs.SetSink(nil) })

	// Mock ClickHouse error-spike query over captured spans.
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "countIf(outcome = 'error')") {
			return
		}
		type agg struct {
			calls, errs uint64
			exemplars   []string
		}
		byName := map[string]*agg{}
		spanMu.Lock()
		for _, s := range captured {
			if s.Kind != obs.KindInternal {
				continue
			}
			a := byName[s.Name]
			if a == nil {
				a = &agg{}
				byName[s.Name] = a
			}
			a.calls++
			if s.Outcome == "error" {
				a.errs++
				if len(a.exemplars) < 5 {
					a.exemplars = append(a.exemplars, s.TraceID)
				}
			}
		}
		spanMu.Unlock()
		for name, a := range byName {
			if a.calls >= uint64(ruleSpikeCalls) && float64(a.errs)/float64(a.calls) > ruleSpikeRatio {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Service": "coordinator", "Name": name, "HostID": "",
					"Calls": a.calls, "Errors": a.errs, "CoordinatorHTTP": 0, "Exemplars": a.exemplars,
				})
			}
		}
	}))
	t.Cleanup(ch.Close)
	oldStore := spanStore
	spanStore = &obs.ClickHouse{URL: ch.URL}
	t.Cleanup(func() { spanStore = oldStore })

	// Promote 12 times while the bot is paused (exceeding ruleSpikeCalls=10).
	for range 12 {
		if err := e.app.store.Write(e.ctx, nil, []string{"session:" + sid}, func(q *Request) error {
			return agentPromoteOnly(q, sid)
		}); err != nil {
			t.Fatal(err)
		}
	}

	var sawEnqueue, sawAgentEnqueue int
	spanMu.Lock()
	for _, s := range captured {
		if s.Name == "promote.enqueue" {
			sawEnqueue++
			if s.Outcome != "ok" {
				t.Errorf("paused promote.enqueue outcome = %q, want ok", s.Outcome)
			}
		}
		if s.Name == "promote.agent-enqueue" {
			sawAgentEnqueue++
			if s.Outcome != "ok" {
				t.Errorf("paused promote.agent-enqueue outcome = %q, want ok", s.Outcome)
			}
		}
	}
	spanMu.Unlock()
	if sawEnqueue < 12 || sawAgentEnqueue < 12 {
		t.Fatalf("expected >=12 promote.enqueue (%d) and promote.agent-enqueue (%d) spans", sawEnqueue, sawAgentEnqueue)
	}
	findings, err := spanRules(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		if f.Rule == "error-spike" {
			t.Fatalf("paused bot wakes raised unexpected error-spike finding: %+v", f)
		}
	}

	// Now verify a real enqueue failure inside agentEnqueue still ends both spans as error and raises error-spike findings.
	spanMu.Lock()
	captured = nil
	spanMu.Unlock()

	cancelledTask, brokenSid := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,title,state,project_id,directed_by) VALUES($1,'Cancelled spike fixture','cancelled','specq',$2)`,
		cancelledTask, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by,payload) VALUES($1,$2,'specq',$3,'{"agentConfig":{"id":"pm"}}')`,
		brokenSid, cancelledTask, testOwnerEmail)
	for i := range 12 {
		reqID := fmt.Sprintf("real-fail-%d", i)
		lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,request_id,project_id,state,text,payload)
			VALUES($1,$2,$3,'specq','queued','Trigger real enqueue failure','{}')`, newID(), brokenSid, reqID)
		if err := e.app.store.Write(e.ctx, nil, []string{"session:" + brokenSid}, func(q *Request) error {
			return agentPromoteOnly(q, brokenSid)
		}); err != nil {
			t.Fatal(err)
		}
	}
	findings, err = spanRules(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var sawOuterSpike, sawInnerSpike bool
	for _, f := range findings {
		if f.Rule == "error-spike" && strings.Contains(f.Cause, "promote.enqueue") {
			sawOuterSpike = true
		}
		if f.Rule == "error-spike" && strings.Contains(f.Cause, "promote.agent-enqueue") {
			sawInnerSpike = true
		}
	}
	if !sawOuterSpike || !sawInnerSpike {
		t.Fatalf("real enqueue failures did not raise both error-spike findings (outer=%v inner=%v): %+v", sawOuterSpike, sawInnerSpike, findings)
	}
}

// Requirement: DISPATCH holds longer than 1s are logged with the caller.
// Risk: long DISPATCH holders remain invisible during lock-contention diagnosis.
func TestDispatchLockHoldLogging(t *testing.T) {
	e := openTestCoordinator(t, false)
	prevThresh, prevLog := dispatchHoldLogThreshold, logDispatchHold
	dispatchHoldLogThreshold = 30 * time.Millisecond
	type holdEntry struct {
		caller string
		held   time.Duration
	}
	var mu sync.Mutex
	var logged []holdEntry
	logDispatchHold = func(caller string, held time.Duration, _ error) {
		mu.Lock()
		logged = append(logged, holdEntry{caller: caller, held: held})
		mu.Unlock()
	}
	t.Cleanup(func() {
		dispatchHoldLogThreshold = prevThresh
		logDispatchHold = prevLog
	})

	// Short hold: not logged.
	if err := e.appStore.Write(withWriteOperation(e.ctx, "short_dispatch_op"), nil, []string{DISPATCH}, func(*Request) error {
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Long hold with explicit operation label.
	if err := e.appStore.Write(withWriteOperation(e.ctx, "slow_dispatch_op"), nil, []string{DISPATCH}, func(*Request) error {
		time.Sleep(45 * time.Millisecond)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Long hold without operation label falls back to Go caller name.
	if err := e.appStore.Write(e.ctx, nil, []string{DISPATCH}, func(*Request) error {
		time.Sleep(45 * time.Millisecond)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(logged) != 2 {
		t.Fatalf("logged %d DISPATCH holds (%+v), want 2", len(logged), logged)
	}
	if logged[0].caller != "slow_dispatch_op" || logged[0].held <= dispatchHoldLogThreshold {
		t.Fatalf("first logged hold = %+v, want caller slow_dispatch_op and held > %s", logged[0], dispatchHoldLogThreshold)
	}
	if !strings.Contains(logged[1].caller, "TestDispatchLockHoldLogging") || logged[1].held <= dispatchHoldLogThreshold {
		t.Fatalf("second logged hold = %+v, want caller naming TestDispatchLockHoldLogging", logged[1])
	}
}

// Requirement: with DISPATCH held by a stream of holders, the oldest overdue wake still commits within two passes.
// Risk: steady DISPATCH contention starves overdue task wakes on try-lock or lock-order retries.
func TestTaskWakeOverdueWaitsOnDispatchLock(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()

	oldTask, oldSid, oldRun := newID(), newID(), newID()
	lifecycleTask(t, e, oldTask, oldSid, oldRun, "succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, oldRun)
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,next_attempt_at) VALUES($1,'task',$2,$2,now()-interval '2 minutes')`,
		"task:"+oldTask, oldTask)

	holderReady := make(chan int32, 1)
	releaseHolder := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHolder) }) }
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- e.appStore.Write(ctx, nil, []string{DISPATCH}, func(q *Request) error {
			var pid int32
			if err := q.tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
				return err
			}
			holderReady <- pid
			select {
			case <-releaseHolder:
			case <-ctx.Done():
			}
			return nil
		})
	}()

	var stopWriters atomic.Bool
	var writersWG sync.WaitGroup
	var holderJoined, passStarted, passJoined bool
	passDone := make(chan error, 1)
	t.Cleanup(func() {
		stopWriters.Store(true)
		release()
		cancel()
		writersWG.Wait()
		if passStarted && !passJoined {
			<-passDone
		}
		if !holderJoined {
			<-holderDone
		}
	})
	var holderPID int32
	select {
	case holderPID = <-holderReady:
	case err := <-holderDone:
		holderJoined = true
		t.Fatalf("DISPATCH holder exited before readiness: %v", err)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for DISPATCH holder readiness: %v", ctx.Err())
	}

	for range 3 {
		writersWG.Add(1)
		go func() {
			defer writersWG.Done()
			for !stopWriters.Load() && ctx.Err() == nil {
				_ = e.appStore.Write(ctx, nil, []string{DISPATCH}, func(q *Request) error {
					time.Sleep(5 * time.Millisecond)
					return nil
				})
			}
		}()
	}
	waitForLocalLockQueue(t, ctx, &e.appStore.dispatchQueue, 3)

	k := newWorkKit(e.app, time.Now, 1)
	passStarted = true
	go func() {
		passDone <- k.passQueue(ctx, k.queue(taskWakeQueue))
	}()
	waitForBlockingPIDCount(t, e, ctx, holderPID, 1)

	release()
	if err := <-holderDone; err != nil {
		holderJoined = true
		t.Fatal(err)
	}
	holderJoined = true
	if err := <-passDone; err != nil {
		passJoined = true
		t.Fatal(err)
	}
	passJoined = true

	var oldDisp *string
	var oldAttempts int
	if err := e.ownerStore.pool.QueryRow(ctx, `SELECT disposition, attempts FROM task_wake WHERE id=$1`, "task:"+oldTask).Scan(&oldDisp, &oldAttempts); err != nil {
		t.Fatal(err)
	}
	if oldDisp == nil {
		if err := k.passQueue(ctx, k.queue(taskWakeQueue)); err != nil {
			t.Fatal(err)
		}
		if err := e.ownerStore.pool.QueryRow(ctx, `SELECT disposition, attempts FROM task_wake WHERE id=$1`, "task:"+oldTask).Scan(&oldDisp, &oldAttempts); err != nil {
			t.Fatal(err)
		}
	}
	stopWriters.Store(true)
	writersWG.Wait()

	if oldDisp == nil || oldAttempts != 0 {
		t.Fatalf("oldest overdue wake did not commit within two passes under DISPATCH contention: disposition=%v attempts=%d", oldDisp, oldAttempts)
	}
}

// Requirement: a waiting wake must not hold GLOBAL while DISPATCH is busy.
// Risk: holding GLOBAL while waiting on DISPATCH blocks every unrelated GLOBAL writer for up to 5s.
func TestTaskWakeWaitingOnDispatchDoesNotHoldGlobal(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()

	task, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run)
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,next_attempt_at) VALUES($1,'task',$2,$2,now()-interval '2 minutes')`,
		"task:"+task, task)

	holderReady := make(chan int32, 1)
	releaseHolder := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHolder) }) }
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- e.appStore.Write(ctx, nil, []string{DISPATCH}, func(q *Request) error {
			var pid int32
			if err := q.tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
				return err
			}
			holderReady <- pid
			select {
			case <-releaseHolder:
			case <-ctx.Done():
			}
			return nil
		})
	}()

	passDone := make(chan error, 1)
	var holderJoined, passStarted, passJoined bool
	t.Cleanup(func() {
		release()
		cancel()
		if passStarted && !passJoined {
			<-passDone
		}
		if !holderJoined {
			<-holderDone
		}
	})

	var holderPID int32
	select {
	case holderPID = <-holderReady:
	case err := <-holderDone:
		holderJoined = true
		t.Fatalf("DISPATCH holder exited before readiness: %v", err)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for DISPATCH holder readiness: %v", ctx.Err())
	}

	k := newWorkKit(e.app, time.Now, 1)
	passStarted = true
	go func() {
		passDone <- k.passQueue(ctx, k.queue(taskWakeQueue))
	}()
	// Confirm the waiting wake is actively blocked on DISPATCH.
	waitForBlockingPIDCount(t, e, ctx, holderPID, 1)

	// While the wake is waiting for DISPATCH, GLOBAL must remain unblocked.
	globalCtx, globalCancel := context.WithTimeout(ctx, time.Second)
	defer globalCancel()
	start := time.Now()
	if err := e.appStore.Write(globalCtx, nil, []string{GLOBAL}, func(*Request) error {
		return nil
	}); err != nil {
		t.Fatalf("GLOBAL writer blocked while wake waited on DISPATCH: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("GLOBAL writer waited %s while wake waited on DISPATCH", elapsed)
	}

	release()
	if err := <-holderDone; err != nil {
		holderJoined = true
		t.Fatal(err)
	}
	holderJoined = true
	if err := <-passDone; err != nil {
		passJoined = true
		t.Fatal(err)
	}
	passJoined = true
}

// Requirement: work-stalled tracks how long the oldest due wake has been overdue, even when other steps commit.
// Risk: partial starvation hides behind intermittent commits of newer wakes and never raises work-stalled.
func TestWorkStalledPartialStarvation(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()

	t0 := time.Now()
	oldDue := t0.Add(-6 * time.Minute)
	newDue := t0.Add(-5 * time.Second)

	oldTask, oldSid, oldRun := newID(), newID(), newID()
	newTask, newSid, newRun := newID(), newID(), newID()
	lifecycleTask(t, e, oldTask, oldSid, oldRun, "succeeded")
	lifecycleTask(t, e, newTask, newSid, newRun, "succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id IN ($1,$2)`, oldRun, newRun)
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,next_attempt_at) VALUES
		($1,'task',$2,$2,$3),
		($4,'task',$5,$5,$6)`,
		"task:"+oldTask, oldTask, oldDue,
		"task:"+newTask, newTask, newDue)

	// Use a queue that mimics task-lifecycle's DueAt and simulates the oldest wake skipping on busy DISPATCH
	// while a newer wake commits in the same pass.
	blockOld := true
	q := &kitQueue{
		Name:   "partial-starvation-test",
		Period: 5 * time.Second,
		Limit:  10,
		Due:    taskWakesDue,
		Step: func(r *Request, now time.Time, c *kitClaim) error {
			if blockOld && c.Key == "task:"+oldTask {
				return fmt.Errorf("%w: %w", errKitSkip, advisoryBusyError(DISPATCH))
			}
			return applyTaskWake(r, now, c)
		},
		Retry: kitRetry{Table: "task_wake", Key: "id", Guard: "disposition IS NULL AND revision=$5 AND attempts=$2-1", Class: func(error) string { return "err" }},
	}

	k := newWorkKit(e.app, func() time.Time { return t0 }, 1)
	k.queues = append(slices.Clone(k.queues), q)
	k.health[q.Name] = &kitHealthState{}
	prevKit, hadPrev := kitDefault.Load(e.app)
	kitDefault.Store(e.app, k)
	t.Cleanup(func() {
		if hadPrev {
			kitDefault.Store(e.app, prevKit)
		} else {
			kitDefault.Delete(e.app)
		}
	})

	if err := k.passQueue(ctx, q); err != nil {
		t.Fatal(err)
	}

	// Verify the newer wake actually committed while the oldest wake stayed pending.
	var newDisp, oldDisp *string
	if err := e.ownerStore.pool.QueryRow(ctx, `SELECT disposition FROM task_wake WHERE id=$1`, "task:"+newTask).Scan(&newDisp); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(ctx, `SELECT disposition FROM task_wake WHERE id=$1`, "task:"+oldTask).Scan(&oldDisp); err != nil {
		t.Fatal(err)
	}
	if newDisp == nil || oldDisp != nil {
		t.Fatalf("partial starvation setup: newDisp=%v oldDisp=%v; want non-nil, nil", newDisp, oldDisp)
	}

	finding, ok := workStalled(e.app)
	if !ok {
		t.Fatal("expected work-stalled finding when oldest wake is >5m overdue while another step committed")
	}
	if finding.Rule != "work-stalled" || finding.Cause != "problem:work:stalled" || finding.Value != 1 {
		t.Fatalf("unexpected finding header: %+v", finding)
	}
	msg := deref(finding.Text)
	for _, want := range []string{q.Name, DISPATCH, "6m0s"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("work-stalled text %q missing %q", msg, want)
		}
	}

	// Once the overdue wake commits, the finding clears.
	blockOld = false
	if err := k.passQueue(ctx, q); err != nil {
		t.Fatal(err)
	}
	if f, ok := workStalled(e.app); ok {
		t.Fatalf("work-stalled did not clear after overdue wake committed: %+v", f)
	}

	// A stale claim resolved concurrently after selection must not raise a false work-stalled finding on busy skip,
	// even when another unrelated overdue wake remains in the queue beyond the pass limit.
	staleTask, staleSid, staleRun := newID(), newID(), newID()
	unattemptedTask, unattemptedSid, unattemptedRun := newID(), newID(), newID()
	lifecycleTask(t, e, staleTask, staleSid, staleRun, "succeeded")
	lifecycleTask(t, e, unattemptedTask, unattemptedSid, unattemptedRun, "succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id IN ($1,$2)`, staleRun, unattemptedRun)
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,next_attempt_at) VALUES
		($1,'task',$2,$2,$3),
		($4,'task',$5,$5,$6)`,
		"task:"+staleTask, staleTask, oldDue,
		"task:"+unattemptedTask, unattemptedTask, oldDue.Add(time.Second))
	staleQ := &kitQueue{
		Name:   "stale-claim-test",
		Period: 5 * time.Second,
		Limit:  1,
		Due:    taskWakesDue,
		Step: func(r *Request, _ time.Time, c *kitClaim) error {
			// Simulate another writer finishing the selected wake right before this step skips on a busy lock.
			lifecycleSQL(t, e, `UPDATE task_wake SET disposition='done' WHERE id=$1`, c.Key)
			return fmt.Errorf("%w: %w", errKitSkip, advisoryBusyError(DISPATCH))
		},
		Retry: kitRetry{Table: "task_wake", Key: "id", Guard: "disposition IS NULL AND revision=$5 AND attempts=$2-1", Class: func(error) string { return "err" }},
	}
	k.queues = append(k.queues, staleQ)
	k.health[staleQ.Name] = &kitHealthState{}
	if err := k.passQueue(ctx, staleQ); err != nil {
		t.Fatal(err)
	}
	if f, ok := workStalled(e.app); ok {
		t.Fatalf("stale resolved claim raised false work-stalled finding (misattributed to unattempted wake): %+v", f)
	}

	// A failed busy recheck must clear prior busy state and propagate through queue bookkeeping so a previously
	// confirmed 4m59s wake cannot keep aging into a false work-stalled finding after its recheck fails.
	nowVal := t0
	k.now = func() time.Time { return nowVal }
	priorDue := t0.Add(-(4*time.Minute + 59*time.Second))
	recheckCalls := 0
	errRecheckQ := &kitQueue{
		Name:   "recheck-error-test",
		Period: 5 * time.Second,
		Limit:  1,
		Due: func(r *Request, now time.Time, limit int) ([]*kitClaim, error) {
			recheckCalls++
			if recheckCalls == 4 {
				return nil, errors.New("recheck read failed")
			}
			return []*kitClaim{{Key: "task:" + staleTask, Guard: []any{int32(0)}, DueAt: priorDue}}, nil
		},
		Step: func(*Request, time.Time, *kitClaim) error {
			return fmt.Errorf("%w: %w", errKitSkip, advisoryBusyError(DISPATCH))
		},
		Retry: kitRetry{Table: "task_wake", Key: "id", Guard: "false", Class: func(error) string { return "err" }},
	}
	k.queues = append(k.queues, errRecheckQ)
	k.health[errRecheckQ.Name] = &kitHealthState{}
	// Pass 1 confirms the busy wake at 4m59s overdue (not yet stalled).
	if err := k.passQueue(ctx, errRecheckQ); err != nil {
		t.Fatal(err)
	}
	if f, ok := workStalled(e.app); ok {
		t.Fatalf("workStalled fired before 5 minutes: %+v", f)
	}
	// Pass 2 runs past 5 minutes and its busy recheck fails: prior busy state must clear.
	nowVal = t0.Add(5 * time.Second)
	if err := k.passQueue(ctx, errRecheckQ); err == nil {
		t.Fatal("expected passQueue error when busy recheck fails")
	}
	if f, ok := workStalled(e.app); ok {
		t.Fatalf("failed busy recheck aged prior busy state into false work-stalled finding: %+v", f)
	}

	// Same invariant for an initial q.Due selection failure after a previously confirmed 4m59s busy wake.
	nowVal = t0
	selectCalls := 0
	errSelectQ := &kitQueue{
		Name:   "select-error-test",
		Period: 5 * time.Second,
		Limit:  1,
		Due: func(r *Request, now time.Time, limit int) ([]*kitClaim, error) {
			selectCalls++
			if selectCalls == 3 {
				return nil, errors.New("selection read failed")
			}
			return []*kitClaim{{Key: "task:" + staleTask, Guard: []any{int32(0)}, DueAt: priorDue}}, nil
		},
		Step: func(*Request, time.Time, *kitClaim) error {
			return fmt.Errorf("%w: %w", errKitSkip, advisoryBusyError(DISPATCH))
		},
		Retry: kitRetry{Table: "task_wake", Key: "id", Guard: "false", Class: func(error) string { return "err" }},
	}
	k.queues = append(k.queues, errSelectQ)
	k.health[errSelectQ.Name] = &kitHealthState{}
	if err := k.passQueue(ctx, errSelectQ); err != nil {
		t.Fatal(err)
	}
	nowVal = t0.Add(5 * time.Second)
	if err := k.passQueue(ctx, errSelectQ); err == nil {
		t.Fatal("expected passQueue error when initial selection fails")
	}
	if f, ok := workStalled(e.app); ok {
		t.Fatalf("failed initial selection aged prior busy state into false work-stalled finding: %+v", f)
	}
}

// Requirement: under mixed GLOBAL, DISPATCH, and GLOBAL+DISPATCH contention, an overdue wake commits within two passes
// without deadlocking with GLOBAL->DISPATCH writers.
// Risk: mixed contention or lock-order retries starve the wake or deadlock with canonical GLOBAL->DISPATCH writers.
func TestTaskWakeOverdueUnderMixedContention(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()

	prevTimeout := taskWakeLockTimeout
	taskWakeLockTimeout = 5 * time.Second
	t.Cleanup(func() { taskWakeLockTimeout = prevTimeout })

	task, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run)
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,next_attempt_at) VALUES($1,'task',$2,$2,now()-interval '2 minutes')`,
		"task:"+task, task)

	// Establish active DISPATCH and GLOBAL holders with queued waiters before starting the pass.
	startHolder := func(lock string) (chan int32, chan struct{}, chan error) {
		ready := make(chan int32, 1)
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- e.appStore.Write(ctx, nil, []string{lock}, func(q *Request) error {
				var pid int32
				if err := q.tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
					return err
				}
				ready <- pid
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil
			})
		}()
		return ready, release, done
	}
	dispReady, dispRelease, dispDone := startHolder(DISPATCH)
	globReady, globRelease, globDone := startHolder(GLOBAL)
	var dispOnce, globOnce sync.Once
	releaseAll := func() {
		dispOnce.Do(func() { close(dispRelease) })
		globOnce.Do(func() { close(globRelease) })
	}

	var stopWriters atomic.Bool
	var writersWG sync.WaitGroup
	var writerErr atomic.Value
	var dispJoined, globJoined bool
	t.Cleanup(func() {
		stopWriters.Store(true)
		releaseAll()
		cancel()
		writersWG.Wait()
		if !dispJoined {
			<-dispDone
		}
		if !globJoined {
			<-globDone
		}
	})

	var dispPID int32
	select {
	case dispPID = <-dispReady:
	case err := <-dispDone:
		dispJoined = true
		t.Fatalf("DISPATCH holder exited before readiness: %v", err)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for DISPATCH holder: %v", ctx.Err())
	}
	select {
	case <-globReady:
	case err := <-globDone:
		globJoined = true
		t.Fatalf("GLOBAL holder exited before readiness: %v", err)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for GLOBAL holder: %v", ctx.Err())
	}

	recordErr := func(err error) {
		if err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
			writerErr.CompareAndSwap(nil, err)
		}
	}
	startContender := func(locks []string, hold time.Duration) {
		writersWG.Add(1)
		go func() {
			defer writersWG.Done()
			for !stopWriters.Load() && ctx.Err() == nil {
				err := e.appStore.Write(ctx, nil, locks, func(*Request) error {
					time.Sleep(hold)
					return nil
				})
				recordErr(err)
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}
	startContender([]string{DISPATCH}, 25*time.Millisecond)
	startContender([]string{GLOBAL}, 25*time.Millisecond)
	startContender([]string{GLOBAL, DISPATCH}, 20*time.Millisecond)

	// Confirm both lock queues are occupied before starting pass 1.
	waitForLocalLockQueue(t, ctx, &e.appStore.dispatchQueue, 1)
	waitForLocalLockQueue(t, ctx, &e.appStore.globalQueue, 2)

	k := newWorkKit(e.app, time.Now, 1)
	passDone := make(chan error, 1)
	go func() {
		passDone <- k.passQueue(ctx, k.queue(taskWakeQueue))
	}()
	// Confirm the wake joined the DISPATCH wait queue behind the DISPATCH holder.
	waitForBlockingPIDCount(t, e, ctx, dispPID, 1)

	releaseAll()
	if err := <-dispDone; err != nil {
		dispJoined = true
		t.Fatal(err)
	}
	dispJoined = true
	if err := <-globDone; err != nil {
		globJoined = true
		t.Fatal(err)
	}
	globJoined = true
	if err := <-passDone; err != nil {
		t.Fatal(err)
	}

	var disp *string
	var attempts int
	if err := e.ownerStore.pool.QueryRow(ctx, `SELECT disposition, attempts FROM task_wake WHERE id=$1`, "task:"+task).Scan(&disp, &attempts); err != nil {
		t.Fatal(err)
	}
	if disp == nil {
		if err := k.passQueue(ctx, k.queue(taskWakeQueue)); err != nil {
			t.Fatal(err)
		}
		if err := e.ownerStore.pool.QueryRow(ctx, `SELECT disposition, attempts FROM task_wake WHERE id=$1`, "task:"+task).Scan(&disp, &attempts); err != nil {
			t.Fatal(err)
		}
	}
	stopWriters.Store(true)
	writersWG.Wait()

	if err := writerErr.Load(); err != nil {
		t.Fatalf("concurrent writer failed under mixed contention: %v", err)
	}
	if disp == nil || attempts != 0 {
		t.Fatalf("overdue wake did not commit within two passes under mixed contention: disposition=%v attempts=%d", disp, attempts)
	}
}

func deliveredResultFixture(t *testing.T, e *testCoordEnv, taskID string) *contract.TaskDeliveredResult {
	t.Helper()
	var result contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": taskID}, e.ownerHeaders(), &result)
	return result.DeliveredResult
}

// The installed path wins: an expired recovery lease on a task with a retained installation never opens recovery_exhausted.
func TestInstalledDeliveryNeverExpiresIntoRecoveryExhausted(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	id, sid := newID(), newID()
	now := time.Now().UTC().Truncate(time.Second)
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by)
		VALUES($1,$1,$2,'waiting','awaiting result',$3)`, id, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)`, sid, id, project, testOwnerEmail)
	pr := installedRecoveryTestPR(sid, now.Add(-20*time.Minute))
	var reason string
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		if err := retainTaskDelivery(q, task, pr); err != nil {
			return err
		}
		reason, _, err = settleExpiredRecovery(q, now, now.Add(-time.Minute), task, db.TaskAcceptanceExecutionRow{}, "Invented lease expiry")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var open int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE state='open' AND cause=$1`,
		taskRecoveryCause(id, recoveryExhaustedStall)).Scan(&open); err != nil || open != 0 || reason != "delivery installed" {
		t.Fatalf("reason %q, open recovery_exhausted Problems %d, error %v", reason, open, err)
	}
}

// swapDelivery installs a delivery cache and publishing records for one test and restores them afterwards.
func swapDelivery(t *testing.T, repos map[string]*deliveryRepo, recs map[string]cachedPublishingRecord) {
	t.Helper()
	deliveryMu.Lock()
	previous := deliveryLast
	deliveryLast = deliveryState{repos: repos}
	deliveryMu.Unlock()
	pubMu.Lock()
	previousRecs := pubRecords
	pubRecords = recs
	pubMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = previous
		deliveryMu.Unlock()
		pubMu.Lock()
		pubRecords = previousRecs
		pubMu.Unlock()
	})
}

// T-FLT-1121: neither a retained proof nor a code-review audit entry names the change; only the task's own current
// publishing record shows the failed stage. The cause still comes from the forge read of that change, never from
// another task's change on the same repository.
func TestFailedDeliveryCausePublishingRecordOnly(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	// An unrelated run number can appear inside the task's own branch name.
	id, sid, run := newID(), "00000000-701f-4000-8000-000000000042", newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, id, project, awaitingDeliveryProof)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
	branch := "fleet/" + sid
	otherBranch := "fleet/" + newID()
	head, otherHead := strings.Repeat("a", 40), strings.Repeat("e", 40)
	now := time.Now()
	rec := func(n int64, b, h string) cachedPublishingRecord {
		return cachedPublishingRecord{PublishingRecord: contract.PublishingRecord{
			ProjectId: project, Provider: contract.PublishingProviderGithub, Host: "github.com", Repo: githubPublicRepo, Number: n,
			Branch: &b, HeadSha: &h, Stage: string(contract.DeliveryStagePrFailed), Url: fmt.Sprintf("https://github.com/%s/pull/%d", githubPublicRepo, n)},
			observedAt: now}
	}
	own, other := rec(42, branch, head), rec(43, otherBranch, otherHead)
	swapDelivery(t, map[string]*deliveryRepo{githubPublicRepo: {
		projects: []string{project},
		ci: deliveryEvidence{ReadAt: now, OpenListReadAt: now,
			Changes: map[int64]deliveryRevision{42: {Branch: branch, Head: head}, 43: {Branch: otherBranch, Head: otherHead}},
			Runs: []ghRun{{ID: 700, Event: "pull_request", HeadSHA: head, Conclusion: "failure", Workflow: 1, UpdatedAt: "2026-01-01T00:00:01Z"},
				{ID: 701, Event: "pull_request", HeadSHA: otherHead, Conclusion: "failure", Workflow: 1, UpdatedAt: "2026-01-01T00:00:09Z"}}},
	}}, map[string]cachedPublishingRecord{
		publishingRecordKey(project, own.PublishingRecord): own, publishingRecordKey(project, other.PublishingRecord): other})
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		got := failedDeliveryCause(q, task)
		if !strings.Contains(got, "https://github.com/taskqorg/fleet/actions/runs/700") || !strings.Contains(got, head) ||
			strings.Contains(got, "https://github.com/taskqorg/fleet/actions/runs/701") || strings.Contains(got, otherHead) {
			t.Errorf("cause = %q, want the own change's failed run only", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// T-FLT-1121: the linked run is the one that keeps the head at pr_failed: the latest run of a workflow decides, so a
// later startup_failure or a rerun that passed never leaves an older failure linked.
func TestFailedDeliveryCauseLinksTheFailingWorkflowRun(t *testing.T) {
	const head = "1111111111111111111111111111111111111111"
	run := func(id, wf int64, conclusion, at string) ghRun {
		return ghRun{ID: id, Event: "pull_request", HeadSHA: head, Conclusion: conclusion, Workflow: wf, UpdatedAt: at, Attempt: 1}
	}
	for _, tc := range []struct {
		name string
		runs []ghRun
		want int64 // 0: no run link
	}{
		{"later startup_failure replaces the workflow's failure", []ghRun{run(1, 1, "failure", "2026-01-01T00:00:01Z"),
			run(2, 1, "startup_failure", "2026-01-01T00:00:05Z"), run(3, 2, "failure", "2026-01-01T00:00:02Z")}, 3},
		{"rerun that passed supersedes the failure", []ghRun{run(1, 1, "failure", "2026-01-01T00:00:01Z"),
			run(1, 1, "success", "2026-01-01T00:00:04Z"), run(3, 2, "timed_out", "2026-01-01T00:00:02Z")}, 3},
		{"renamed workflow keeps its id", []ghRun{run(1, 7, "failure", "2026-01-01T00:00:01Z"),
			run(2, 7, "failure", "2026-01-01T00:00:03Z")}, 2},
		{"action_required is no failed stage", []ghRun{run(1, 1, "action_required", "2026-01-01T00:00:01Z")}, 0},
		{"unfinished run is no failure", []ghRun{run(1, 1, "", "2026-01-01T00:00:01Z")}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shown := failingRun(tc.runs, head)
			if shown.ID != tc.want {
				t.Errorf("shown run %d, want %d", shown.ID, tc.want)
			}
			// The pr_failed stage follows the same rule.
			g := ghRepo{finished: tc.runs, open: []ghPull{{Number: 1}}}
			g.open[0].Head.SHA = head
			items, _, _ := deliveryStagesWithMerged("p", githubPublicRepo, g, taskDeliveryRollout{}, time.Now())
			if failed := len(items) == 1 && items[0].Stage == contract.DeliveryStagePrFailed; failed != (tc.want != 0) {
				t.Errorf("stage failed = %t for want %d (%v)", failed, tc.want, items)
			}
		})
	}
}

// T-FLT-1121: a legacy code-review entry names no forge host. It never proves a change closed when more than one
// host carries the path; it keeps matching when the path has a single host.
func TestForgeChangeClosedLegacyEntryWithoutHost(t *testing.T) {
	e := openTestCoordinator(t, false)
	const repo, branch = "invented/project", "fleet/branch"
	head := strings.Repeat("a", 40)
	rec := func(host string, provider contract.PublishingProvider, n int64, state string) cachedPublishingRecord {
		b, h, s := branch, head, state
		return cachedPublishingRecord{PublishingRecord: contract.PublishingRecord{ProjectId: "p", Provider: provider, Host: host, Repo: repo,
			Number: n, Branch: &b, HeadSha: &h, State: &s}}
	}
	for _, tc := range []struct {
		name string
		recs []cachedPublishingRecord
		want bool
	}{
		{"one host closed", []cachedPublishingRecord{rec("gitlab.example.com", contract.PublishingProviderGitlab, 1, "closed")}, true},
		{"closed on one of two hosts", []cachedPublishingRecord{rec("gitlab.example.com", contract.PublishingProviderGitlab, 1, "closed"),
			rec("gitlab.other.example", contract.PublishingProviderGitlab, 2, "open")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recs := map[string]cachedPublishingRecord{}
			for _, r := range tc.recs {
				recs[publishingRecordKey("p", r.PublishingRecord)] = r
			}
			swapDelivery(t, map[string]*deliveryRepo{}, recs)
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				got, err := forgeChangeClosed(q, newID(), "", "", repo, branch, head)
				if err != nil || got != tc.want {
					t.Errorf("closed = %t, %v; want %t", got, err, tc.want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// T-FLT-1121 amendment: a task in 'awaiting live-check proof' with no verification execution leaves the wait in one
// dispatch cycle: the verification run starts, the wait ends, or the wait is a stall that names its blocker at once.
// T-FLT-1106 sat 3 hours behind the 15-run budget while its stall said only "Waiting for live-check proof".
func TestLiveCheckProofWaitWithoutCheckLeavesTheWait(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	const budgetProject = "live-check-budget"
	e.opInto(t, "project_create", doc{"id": budgetProject, "requestId": budgetProject, "content": doc{
		"settings": doc{"id": budgetProject, "name": budgetProject, "contextFiles": []string{"rules.md"}, "taskRunBudget": 1,
			"repos": []doc{{"remote": "https://github.com/taskqorg/fleet.git"}}, "integration": doc{"autoAccept": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented delivery fixture."}},
	}}, e.ownerHeaders(), &doc{})
	for _, tc := range []struct{ name, project, requirements, outcome, blocker string }{
		{"no live check at all", project, `{}`, "Deliver the task.", ""},
		{"landing wait without a check", project, `{}`, "Deliver the task.\nLanding: wait", ""},
		{"check defined, delivery merged not installed", project, `{"liveCheck":"Read installed status"}`, "Deliver the task.", ""},
		{"check defined, run budget reached", budgetProject, `{"liveCheck":"Read installed status"}`, "Deliver the task.", "run budget reached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			now := time.Now().UTC()
			pr := installedRecoveryTestPR(sid, now.Add(-10*time.Minute))
			if strings.Contains(tc.name, "not installed") {
				pr.Stage, pr.InstalledOn = "merged", nil
			}
			lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by,expected_outcome,completion_requirements,state_at)
				VALUES($1,$1,$2,'waiting',$3,$4,$5,$6,now())`, id, tc.project, awaitingLiveCheckProof, testOwnerEmail, tc.outcome, tc.requirements)
			lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", sid, id, tc.project, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,ended_at,data)
				VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6,'{"report":{"outcome":"succeeded"}}')`, run, id, sid, tc.project, testOwnerEmail, now.Add(-time.Minute))
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				if err := retainTaskDelivery(q, task, pr); err != nil {
					return err
				}
				return wakeTask(q, id)
			}); err != nil {
				t.Fatal(err)
			}
			runLifecycleWake(t, e, "task:"+id, now.Add(time.Second))
			var state, wait, disposition string
			var checks int
			err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text,coalesce(wait_reason,''),
				(SELECT count(*) FROM task_delivery_verification WHERE task_id=$1),
				coalesce((SELECT disposition FROM task_wake WHERE id='task:'||$1),'') FROM task WHERE id=$1`, id).Scan(&state, &wait, &checks, &disposition)
			if err != nil {
				t.Fatal(err)
			}
			if state != "waiting" || wait != awaitingLiveCheckProof || checks > 0 {
				if tc.blocker != "" {
					t.Errorf("blocked case left the wait (state=%s wait=%q checks=%d disposition=%q), want the stall", state, wait, checks, disposition)
				}
				return
			}
			var signals []db.TaskStallSignalsRow
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
				signals, err = q.db().TaskStallSignals(q.ctx(), taskStallSignalParams(time.Now(), &id))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if len(signals) != 1 || signals[0].StallKind != deliveryProofStall || tc.blocker == "" ||
				!strings.Contains(signals[0].Reason, tc.blocker) {
				t.Errorf("still waiting for live-check proof with no verification run and no stall naming the blocker %q "+
					"(disposition=%q, stalls=%+v)", tc.blocker, disposition, signals)
			}
		})
	}
}

// T-FLT-1121: two failed changes of one task, one of them closed by its cached record, this project's forge snapshot or
// a retirement receipt. The recovery stage, the failed-delivery cause, the retry prompt and the failed-head wake all
// name the same open head; another project's snapshot of the repository decides nothing.
func TestFailedDeliveryOneSelectorNamesTheSameHead(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	closedHead, liveHead := strings.Repeat("c", 40), strings.Repeat("a", 40)
	for _, tc := range []struct {
		name    string
		closure string // record, snapshot, receipt, foreign
		want    string
	}{
		{"closed record", "record", liveHead},
		{"this project's snapshot", "snapshot", liveHead},
		{"retirement receipt", "receipt", liveHead},
		{"another project's snapshot decides nothing", "foreign", closedHead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, prior := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, prior, "succeeded")
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, id, project, awaitingDeliveryProof)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, prior, project)
			sid2 := newID()
			lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)`, sid2, id, project, testOwnerEmail)
			now := time.Now()
			rec := func(n int64, sess, head, state string, at time.Time) cachedPublishingRecord {
				b, h, st := "fleet/"+sess, head, state
				return cachedPublishingRecord{PublishingRecord: contract.PublishingRecord{
					ProjectId: project, Provider: contract.PublishingProviderGithub, Host: "github.com", Repo: githubPublicRepo, Number: n,
					Branch: &b, HeadSha: &h, State: &st, Stage: string(contract.DeliveryStagePrFailed),
					Url: fmt.Sprintf("https://github.com/%s/pull/%d", githubPublicRepo, n)}, observedAt: at}
			}
			// The closed change is the lower number and the newer record: without its closure it would be picked.
			closedState := "open"
			if tc.closure == "record" {
				closedState = "closed"
			}
			closed, live := rec(41, sid2, closedHead, closedState, now.Add(-time.Minute)), rec(42, sid, liveHead, "open", now.Add(-time.Hour))
			snapshot := &deliveryRepo{projects: []string{project}, ci: deliveryEvidence{ReadAt: now, OpenListReadAt: now,
				Changes: map[int64]deliveryRevision{41: {Branch: "fleet/" + sid2, Head: closedHead}, 42: {Branch: "fleet/" + sid, Head: liveHead}},
				Runs: []ghRun{{ID: 801, Event: "pull_request", HeadSHA: closedHead, Conclusion: "failure", Workflow: 1, UpdatedAt: "2026-01-01T00:00:09Z"},
					{ID: 802, Event: "pull_request", HeadSHA: liveHead, Conclusion: "failure", Workflow: 1, UpdatedAt: "2026-01-01T00:00:01Z"}}}}
			switch tc.closure {
			case "snapshot":
				snapshot.ci.Changes[41] = deliveryRevision{Branch: "fleet/" + sid2, Head: closedHead, Closed: true}
			case "foreign":
				snapshot.projects = []string{"another-project"}
				snapshot.ci.Changes = map[int64]deliveryRevision{41: {Branch: "fleet/" + sid2, Head: closedHead, Closed: true}}
				snapshot.ci.OpenListComplete = true
			case "receipt":
				lifecycleSQL(t, e, `INSERT INTO forge_retirement(id, project_id, request_id, provider, forge_host, repo, repo_id, provider_repository_id, request_number, source_ref, base_ref, branch_prefix, expected_head_sha, directed_by, keep_branch, state, closed_at, closed_by)
					VALUES ($1, $2, $1, 'github', 'github.com', $3, $2, $7::bigint, 41, $4, 'main', 'fleet/', $5, $6, true, 'closed', $8, 'invented-bot')`,
					newID(), project, githubPublicRepo, "fleet/"+sid2, closedHead, testOwnerEmail, time.Now().UnixNano(), now.Format(time.RFC3339Nano))
			}
			swapDelivery(t, map[string]*deliveryRepo{githubPublicRepo: snapshot}, map[string]cachedPublishingRecord{
				publishingRecordKey(project, closed.PublishingRecord): closed, publishingRecordKey(project, live.PublishingRecord): live})
			other, run, otherRun := closedHead, "actions/runs/802", "actions/runs/801"
			if tc.want == closedHead {
				other, run, otherRun = liveHead, otherRun, run
			}
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				sel, err := pendingRecoveryDeliveryChange(q, task)
				if err != nil || sel.stage != contract.DeliveryStagePrFailed || sel.head != tc.want {
					t.Errorf("stage selector = %s %s, %v; want pr_failed %s", sel.stage, sel.head, err, tc.want)
				}
				got := failedDeliveryCause(q, task)
				if !strings.Contains(got, tc.want) || !strings.Contains(got, run) || strings.Contains(got, other) || strings.Contains(got, otherRun) {
					t.Errorf("cause = %q, want head %s with %s only", got, tc.want, run)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			// The wake starts the worker on that same head, and its prompt names it.
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, id) }); err != nil {
				t.Fatal(err)
			}
			runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
			var woken, input, disposition string
			_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id='task:'||$1`, id).Scan(&disposition)
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT value->>'head' FROM audit_log WHERE target='task:'||$1 AND field=$2`,
				id, failedDeliveryWakeField).Scan(&woken); err != nil || woken != tc.want {
				t.Fatalf("wake head = %q, %v; want %s (disposition %q)", woken, err, tc.want, disposition)
			}
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT m.text FROM queued_message m JOIN execution x ON x.id=m.execution_id
				WHERE x.task_id=$1 AND x.id<>$2 UNION ALL SELECT m.text FROM message m JOIN execution x ON x.id=m.execution_id
				WHERE x.task_id=$1 AND x.id<>$2 LIMIT 1`, id, prior).Scan(&input); err != nil ||
				!strings.Contains(input, tc.want) || strings.Contains(input, other) {
				t.Fatalf("wake prompt = %q, %v; want head %s only", input, err, tc.want)
			}
		})
	}
}

// T-FLT-1121 amendment (T-FLT-1105): a task whose last turn was stopped, then paused and resumed, sits in 'awaiting
// recovery' with no run and no Problem. Within one dispatch cycle after the resume it gets a run, or a Problem that
// offers a retry.
func TestResumedAwaitingRecoveryGetsRunOrProblem(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name         string
		restartSpent bool // the stopped turn's one automatic restart was already spent before the pause
		replyBlocked bool // a reply receipt still needs reconciliation and its Problem was closed as a duplicate
	}{
		{"stopped, paused, resumed", false, false},
		{"restart already spent before the pause", true, false},
		{"reply receipt blocks the restart, its Problem closed", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskID, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, taskID, sid, run, "running")
			lifecycleSQL(t, e, "UPDATE task SET project_id='hello-world' WHERE id=$1", taskID)
			lifecycleSQL(t, e, "UPDATE session SET project_id='hello-world' WHERE id=$1", sid)
			lifecycleSQL(t, e, "UPDATE execution SET project_id='hello-world',state='cancelled',observation='confirmed',ended_at=now() WHERE id=$1", run)
			lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, taskID, awaitingRecovery)
			if tc.restartSpent {
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,value,actor,at) VALUES($1,'task:'||$2,$3,$4::jsonb,'fleet',now())`,
					newID(), taskID, stoppedTurnRestartField, fmt.Sprintf(`{"repo":"execution","head":%q}`, run))
			}
			if tc.replyBlocked {
				qid := newID()
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,task_id,session_id,execution_id,asked_by,text,answer,answered_at)
					VALUES($1,'agent_question','answered',$2,$3,$4,'execution:'||$4,'Where?','Here',now())`, qid, taskID, sid, run)
				lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,project_id,disposition) VALUES('reply:'||$1,'reply',$1,$2,'hello-world','reply receipt needs recovery')`, qid, taskID)
			}
			e.opInto(t, "task_update", doc{"taskId": taskID, "action": "pause"}, e.ownerHeaders(), &contract.TaskDetail{})
			runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
			e.opInto(t, "task_update", doc{"taskId": taskID, "action": "resume"}, e.ownerHeaders(), &contract.TaskDetail{})
			runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(2*time.Second))
			var state, wait, disposition, problemID string
			var runs int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce(wait_reason,''),
				(SELECT count(*) FROM execution WHERE task_id=$1 AND kind='agent_run' AND id<>$2),
				coalesce((SELECT id FROM problem WHERE state='open' AND data->>'taskId'=$1 ORDER BY seq DESC LIMIT 1),''),
				coalesce((SELECT disposition FROM task_wake WHERE id='task:'||$1),'') FROM task WHERE id=$1`, taskID, run).
				Scan(&state, &wait, &runs, &problemID, &disposition); err != nil {
				t.Fatal(err)
			}
			if runs > 0 {
				return
			}
			if problemID == "" {
				t.Fatalf("resumed task has no run and no Problem: state=%s wait=%q disposition=%q", state, wait, disposition)
			}
			var got contract.ProblemGetReply
			e.opInto(t, "problem_get", doc{"id": problemID}, e.ownerHeaders(), &got)
			// The retry is offered; an unreconciled reply receipt keeps it blocked and names that blocker.
			want := "eligible"
			if tc.replyBlocked {
				want = "blocked"
			}
			if got.Recovery == nil || !slices.ContainsFunc(got.Recovery.Actions, func(a contract.ProblemRecoveryAction) bool {
				return a.Action == "retry" && a.Status == want && (want == "eligible" || strings.Contains(deref(a.Reason), "receipt"))
			}) {
				t.Fatalf("resumed task's Problem offers no retry: disposition=%q recovery=%s", disposition, jsonBytes(got.Recovery))
			}
		})
	}
}

// A later exact-head merge request must fence a stale failure snapshot.
func TestP3980NewerPublicationFencesOldFailure(t *testing.T) {
	e := openTestCoordinator(t, false)
	const gitlabHost = "gitlab.example.com"
	project := installedRecoveryTestProject(t, e, doc{"remote": "https://" + gitlabHost + "/" + githubPublicRepo + ".git", "forge": "gitlab"})
	e.opInto(t, "project_create", doc{"id": "p3980-other", "requestId": "p3980-other", "content": doc{
		"settings":     doc{"id": "p3980-other", "name": "p3980-other", "contextFiles": []string{"rules.md"}, "repos": []doc{{"remote": "https://github.com/taskqorg/fleet.git"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented delivery fixture."}},
	}}, e.ownerHeaders(), &doc{})
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())
	var ignored doc
	e.opInto(t, "connections_create", doc{"name": "github", "provider": "github"}, e.ownerHeaders(), &ignored)
	e.opInto(t, "connections_set_access", doc{"connection": "github", "access": doc{"projects": []string{project}}}, e.ownerHeaders(), &ignored)
	e.opInto(t, "connections_key_add", doc{"connection": "github", "value": "invented-token"}, e.ownerHeaders(), &ignored)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var branch, head string
		pubMu.Lock()
		for _, v := range pubRecords {
			if v.ProjectId == project && v.Number == 42 {
				branch, head = deref(v.Branch), deref(v.HeadSha)
			}
		}
		pubMu.Unlock()
		w.Header().Set("X-Fleet-Call-Id", "p3980-combined")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/delivery_check_runs"):
			fmt.Fprintf(w, `{"total_count":2,"check_runs":[{"id":1,"name":"go","head_sha":"%s","status":"in_progress"},{"id":2,"name":"app","head_sha":"%s","status":"in_progress"}]}`, head, head)
		case strings.HasSuffix(r.URL.Path, "/workflow_runs_sha"):
			fmt.Fprint(w, `{"total_count":0,"workflow_runs":[]}`)
		default:
			fmt.Fprintf(w, `{"number":42,"state":"open","head":{"sha":"%s","ref":"%s","repo":{"full_name":"taskqorg/fleet"}},"base":{"ref":"main","repo":{"full_name":"taskqorg/fleet"}}}`, head, branch)
		}
	}))
	defer server.Close()
	t.Setenv("FLEET_GATEWAY_URL", server.URL)
	newhead := strings.Repeat("c", 40)
	for _, tc := range []struct {
		name        string
		number      int64
		otherBranch bool
		gitlab      bool // F1: same repository path and number on another forge
		otherProj   bool // the newer record belongs to another project
		blocker     bool // F2: another linked change in flight sorts before the retained one
		age         time.Duration
		stage       contract.DeliveryStage
		expired     bool // F4: the recovery lease has expired
		live        bool // the recovery lease is still running
		replaced    bool // A previously retained pending receipt outlives its observation.
		wantProblem int
		wantRuns    int // a recovery run started for an actual failure
		wantReason  string
	}{
		{name: "new head is pending", number: 42, age: -time.Second, stage: contract.DeliveryStageMqWait},
		{name: "different PR", number: 43, age: -time.Second, stage: contract.DeliveryStageMqWait, wantProblem: 1},
		{name: "different branch", number: 42, otherBranch: true, age: -time.Second, stage: contract.DeliveryStageMqWait, wantProblem: 1},
		{name: "other forge same path", number: 42, gitlab: true, age: -time.Second, stage: contract.DeliveryStageMqWait, wantProblem: 1},
		{name: "other project", number: 42, otherProj: true, age: -time.Second, stage: contract.DeliveryStageMqWait, wantRuns: 2},
		{name: "new head failed", number: 42, age: -time.Second, stage: contract.DeliveryStagePrFailed, wantRuns: 2},
		{name: "retained pending with expired lease", number: 42, age: -time.Second, stage: contract.DeliveryStageMqWait, replaced: true},
		{name: "retained pending with live lease", number: 42, age: -time.Second, stage: contract.DeliveryStageMqWait, replaced: true, live: true},
		{name: "earlier linked change in flight", number: 42, blocker: true, age: -time.Second, stage: contract.DeliveryStageMqWait},
		{name: "stale observation with live lease", number: 42, age: -48 * time.Hour, stage: contract.DeliveryStageMqWait, live: true, wantProblem: 1, wantReason: "delivery observation stale"},
		{name: "stale observation with expired lease", number: 42, age: -48 * time.Hour, stage: contract.DeliveryStageMqWait, expired: true, wantReason: "recovery lease exhausted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			now := time.Now().UTC().Truncate(time.Microsecond)
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting delivery proof (project delivery observer)' WHERE id=$1`, id, project)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,ended_at=$3 WHERE id=$1`, run, project, now.Add(-time.Minute))
			if tc.expired {
				lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,turns) VALUES($1,$2,$3,0)`, id, project, now.Add(-time.Minute))
			}
			if tc.replaced && !tc.live {
				lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,turns) VALUES($1,$2,$3,0)`, id, project, now.Add(deliveryProofStallLimit))
			}
			if tc.live {
				lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,turns) VALUES($1,$2,$3,0)`, id, project, now.Add(2*deliveryProofStallLimit))
			}
			old := installedRecoveryTestPR(sid, now.Add(-time.Hour))
			old.Delivered = false
			old.Stage = "pr_failed"
			old.MergedAt = ""
			old.MergeSHA = ""
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				if tc.replaced {
					next := old
					next.HeadSHA, next.Stage = newhead, string(tc.stage)
					return retainTaskDelivery(q, task, next, now)
				}
				return retainTaskDelivery(q, task, old)
			}); err != nil {
				t.Fatal(err)
			}
			if tc.age < 0 {
				// The failure was retained before the newer head was observed.
				lifecycleSQL(t, e, `UPDATE task_delivery_result SET stage_since=$2 WHERE task_id=$1`, id, now.Add(tc.age-time.Hour))
			}
			branch := old.Branch
			oldhead := old.HeadSHA
			polled := now.Add(-time.Minute)
			if tc.age < 0 {
				polled = now.Add(tc.age - time.Minute) // the forge poll has stopped too
			}
			deliveryMu.Lock()
			savedDelivery := deliveryLast
			deliveryLast = deliveryState{repos: map[string]*deliveryRepo{githubPublicRepo: {projects: []string{project}, ci: deliveryEvidence{OpenListReadAt: polled, ReadAt: polled}, items: []contract.DeliveryItem{{Repo: githubPublicRepo, Number: 42, Branch: &branch, HeadSha: &oldhead, Stage: contract.DeliveryStagePrFailed}}}}}
			deliveryMu.Unlock()
			targetBranch := branch
			if tc.otherBranch {
				targetBranch = "fleet/other"
			}
			rec := contract.PublishingRecord{ProjectId: project, Provider: contract.PublishingProviderGithub, Repo: githubPublicRepo, Host: "github.com", Number: tc.number, Branch: &targetBranch, BaseBranch: ptr("main"), HeadSha: &newhead, State: ptr("OPEN"), Stage: string(tc.stage), SourceExecutionId: &run}
			if tc.gitlab {
				rec.Provider, rec.Host = contract.PublishingProviderGitlab, gitlabHost
			}
			if tc.otherProj {
				rec.ProjectId = "p3980-other"
			}
			records := map[string]cachedPublishingRecord{"p3980": {PublishingRecord: rec, observedAt: now.Add(tc.age)}}
			if tc.blocker {
				otherBranch, otherHead := "fleet/linked", strings.Repeat("d", 40)
				records["p3980-41"] = cachedPublishingRecord{PublishingRecord: contract.PublishingRecord{ProjectId: project, Repo: githubPublicRepo, Host: "github.com", Number: 41, Branch: &otherBranch, HeadSha: &otherHead, State: ptr("OPEN"), Stage: string(contract.DeliveryStageMqWait), SourceExecutionId: &run}, observedAt: now.Add(time.Second)}
			}
			pubMu.Lock()
			savedPub := pubRecords
			pubRecords = records
			pubMu.Unlock()
			t.Cleanup(func() {
				deliveryMu.Lock()
				deliveryLast = savedDelivery
				deliveryMu.Unlock()
				pubMu.Lock()
				pubRecords = savedPub
				pubMu.Unlock()
			})
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, id) }); err != nil {
				t.Fatal(err)
			}
			runLifecycleWake(t, e, "task:"+id, now.Add(time.Second))
			var n int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, taskRecoveryCause(id, "delivery")).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != tc.wantProblem {
				var reason string
				_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM problem WHERE cause=$1 AND state='open'`, taskRecoveryCause(id, "delivery")).Scan(&reason)
				t.Fatalf("delivery problems = %d, want %d: %s", n, tc.wantProblem, reason)
			}
			if tc.wantRuns != 0 {
				var runs int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE task_id=$1`, id).Scan(&runs); err != nil || runs != tc.wantRuns {
					t.Fatalf("runs = %d, want %d: %v", runs, tc.wantRuns, err)
				}
			}
			if tc.name == "stale observation with live lease" {
				var reason string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM problem WHERE cause=$1 AND state='open'`, taskRecoveryCause(id, "delivery")).Scan(&reason); err != nil || !strings.Contains(reason, "status is unknown") {
					t.Fatalf("stale reason = %q: %v", reason, err)
				}
			}
			if tc.wantReason != "" {
				var disposition string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, "task:"+id).Scan(&disposition); err != nil || disposition != tc.wantReason {
					t.Fatalf("disposition = %q, want %q: %v", disposition, tc.wantReason, err)
				}
			}
			if tc.replaced {
				// A retained pending proof still goes through lease settlement when its observation goes stale.
				at := now.Add(deliveryProofStallLimit + time.Minute)
				runLifecycleWake(t, e, "task:"+id, at)
				want := "recovery lease exhausted"
				if tc.live {
					want = "delivery observation stale"
					var reason string
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM problem WHERE cause=$1 AND state='open'`, taskRecoveryCause(id, "delivery")).Scan(&reason); err != nil || !strings.Contains(reason, "status is unknown") {
						t.Fatalf("stale pending reason = %q: %v", reason, err)
					}
				}
				var disposition string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, "task:"+id).Scan(&disposition); err != nil || disposition != want {
					t.Fatalf("pending stall disposition = %q, want %q: %v", disposition, want, err)
				}
			}
			if tc.name == "new head is pending" {
				// No fresh observations arrive for two days. The stale pending observation suppresses nothing: the
				// recovery lease inferred from the last run has expired, so the wake settles it first (F4).
				runLifecycleWake(t, e, "task:"+id, now.Add(48*time.Hour))
				var disposition string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, "task:"+id).Scan(&disposition); err != nil || disposition != "recovery lease exhausted" {
					t.Fatalf("48h disposition = %q: %v", disposition, err)
				}
			}
		})
	}
}

func TestP3980NewerActiveSameDeliveryFences(t *testing.T) {
	at := time.Now()
	old := deliveryMergedPR{Repo: "taskqorg/fleet", Number: 42, Branch: "fleet/writer", HeadSHA: strings.Repeat("a", 40)}
	good := selectedDeliveryChange{repo: old.Repo, number: old.Number, branch: old.Branch, head: strings.Repeat("b", 40), stage: contract.DeliveryStageMqWait, observedAt: at.Add(time.Second)}
	cases := []struct {
		name   string
		change selectedDeliveryChange
		want   bool
	}{{"newer pending", good, true}}
	x := good
	x.branch = "fleet/other"
	cases = append(cases, struct {
		name   string
		change selectedDeliveryChange
		want   bool
	}{"other branch", x, false})
	x = good
	x.number = 43
	cases = append(cases, struct {
		name   string
		change selectedDeliveryChange
		want   bool
	}{"other PR", x, false})
	x = good
	x.observedAt = at.Add(-time.Second)
	cases = append(cases, struct {
		name   string
		change selectedDeliveryChange
		want   bool
	}{"old observation", x, false})
	x = good
	x.stage = contract.DeliveryStagePrFailed
	cases = append(cases, struct {
		name   string
		change selectedDeliveryChange
		want   bool
	}{"new head failed", x, false})
	x = good
	x.head = old.HeadSHA
	cases = append(cases, struct {
		name   string
		change selectedDeliveryChange
		want   bool
	}{"same head", x, false})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := newerActiveSameDelivery(tc.change, old, at); got != tc.want {
				t.Fatalf("got %t want %t", got, tc.want)
			}
		})
	}
}

func TestP3980DeliveryObservationAge(t *testing.T) {
	at := time.Now()
	for _, tc := range []struct {
		name          string
		now, observed time.Time
		want          bool
	}{
		{"just observed", at, at, true}, {"within limit", at.Add(deliveryProofStallLimit - time.Nanosecond), at, true},
		{"at limit", at.Add(deliveryProofStallLimit), at, false}, {"48 hours", at.Add(48 * time.Hour), at, false},
		{"future", at, at.Add(time.Second), false}, {"missing", at, time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := deliveryObservationFresh(tc.now, tc.observed); got != tc.want {
				t.Fatalf("got %t want %t", got, tc.want)
			}
		})
	}
}

// An owner answer alone does not establish a verified active external handoff.
func TestExpiredRecoveryDoesNotInferHandoffFromOldAnswer(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name, answer string
	}{{"handoff", "Finish outside Fleet"}, {"other answer", "Cancel"}, {"no answer", ""}} {
		id := newID()
		lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by)
			VALUES($1,$1,$2,'waiting','awaiting result',$3)`, id, project, testOwnerEmail)
		if tc.answer != "" {
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,asked_by,asked_at,text,data,options,state,answer,answered_by,answered_at,addressed_to,updated_at,class)
				VALUES($1,'operator_decision',$2,$3,'fleet',now(),'Invented run budget decision','{"escalation":"authority"}','["Finish outside Fleet","Cancel"]','answered',$4,$5,now(),$5,now(),'owner_decision')`,
				newID(), project, id, tc.answer, testOwnerEmail)
		}
		var reason string
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			task, err := taskLoad(q, id)
			if err != nil {
				return err
			}
			reason, _, err = settleExpiredRecovery(q, now, now.Add(-time.Minute), task, db.TaskAcceptanceExecutionRow{}, "Invented lease expiry")
			return err
		}); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var open int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE state='open' AND cause=$1`,
			taskRecoveryCause(id, recoveryExhaustedStall)).Scan(&open); err != nil {
			t.Fatal(err)
		}
		if reason == "handed off outside Fleet" || open != 1 {
			t.Fatalf("%s: reason %q, open recovery_exhausted Problems %d (a genuine recovery choice must still route)", tc.name, reason, open)
		}
	}
}

func TestDraftRecoveryWaitsWithinOriginalLease(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	for _, tc := range []struct {
		name                                      string
		proof, existing, recovers, owner, foreign bool
	}{
		{name: "inferred lease without recovery row"},
		{name: "source recovery admits once on the inherited lease", recovers: true},
		{name: "queued owner work keeps priority during outage", owner: true},
		{name: "another project's draft cannot hold this task", foreign: true},
		{name: "inferred lease with retained draft proof", proof: true},
		{name: "existing deadline without retained proof", existing: true},
		{name: "existing deadline with retained draft proof", existing: true, proof: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, prior := newID(), newID(), newID()
			now := time.Now().UTC().Truncate(time.Microsecond)
			deadline := now.Add(2 * time.Minute)
			last := deadline.Add(-recoveryWindow)
			lifecycleTask(t, e, task, session, prior, "succeeded")
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3,state_at=$4 WHERE id=$1`,
				task, project, awaitingRecovery, last)
			lifecycleSQL(t, e, `UPDATE task SET state_at=$2 WHERE id=$1`, task, last)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, session, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,state='cancelled',started_at=$3,ended_at=$4 WHERE id=$1`,
				prior, project, last.Add(-time.Minute), last)
			if tc.existing {
				lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,turns)
					VALUES($1,$2,$3,0)`, task, project, deadline)
			}
			pr := installedRecoveryTestPR(session, last)
			pr.Stage, pr.Delivered, pr.MergedAt, pr.MergeSHA = string(contract.DeliveryStagePrOpen), false, "", ""
			if tc.proof {
				lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key)
					VALUES($1,$2,$3,$4)`, task, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr}), deliveryCheckKey(task, "", pr))
			}
			// A failed repository poll retains its previous positive list and draft.
			observedProject := project
			if tc.foreign {
				observedProject = "another-project"
			}
			deliveryMu.Lock()
			before := deliveryLast
			deliveryLast = deliveryState{repos: map[string]*deliveryRepo{githubPublicRepo: {
				projects: []string{observedProject}, problem: "persistent synthetic provider outage",
				checkedAt: last.Add(time.Minute),
				ci: deliveryEvidence{ReadProject: observedProject, ReadAt: last, OpenListStartedAt: last.Add(-time.Second),
					OpenListReadAt: last, OpenListComplete: true, OpenHeads: map[int64]string{pr.Number: pr.HeadSHA}},
				items: []contract.DeliveryItem{{ProjectId: observedProject, Repo: pr.Repo, Number: pr.Number, Url: pr.URL,
					Branch: &pr.Branch, HeadSha: &pr.HeadSHA, IsDraft: ptr(true), Stage: contract.DeliveryStagePrOpen}},
			}}}
			deliveryMu.Unlock()
			t.Cleanup(func() {
				deliveryMu.Lock()
				deliveryLast = before
				deliveryMu.Unlock()
			})
			wake := "task:" + task
			dueAt := func() time.Time {
				t.Helper()
				var due time.Time
				var reason, disposition string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT next_attempt_at,coalesce(wait_reason,''),coalesce(disposition,'') FROM task_wake WHERE id=$1`, wake).
					Scan(&due, &reason, &disposition); err != nil {
					t.Fatal(err)
				}
				t.Logf("next attempt=%s wait reason=%q disposition=%q", due.Format(time.RFC3339Nano), reason, disposition)
				if disposition != "" {
					t.Fatalf("expected a pending wake; got %q", disposition)
				}
				return due
			}
			enq := func() {
				t.Helper()
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					return wakeTask(q, task)
				}); err != nil {
					t.Fatal(err)
				}
			}
			state := func(wantRecovery, wantProblems int) {
				t.Helper()
				var runs, starts, markers, recoveryRows, spent, problems int
				var persisted *time.Time
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
					(SELECT count(*) FROM execution WHERE task_id=$1 AND kind='agent_run'),
					(SELECT count(*) FROM command c JOIN execution e ON e.id=c.execution_id WHERE e.task_id=$1 AND c.kind='start'),
					(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='stopped_turn_restart'),
					(SELECT count(*) FROM task_recovery WHERE task_id=$1),
					(SELECT coalesce(sum(turns),0) FROM task_recovery WHERE task_id=$1),
					(SELECT count(*) FROM problem WHERE cause=$2 AND state='open'),
					(SELECT deadline FROM task_recovery WHERE task_id=$1)`, task, taskRecoveryCause(task, recoveryExhaustedStall)).
					Scan(&runs, &starts, &markers, &recoveryRows, &spent, &problems, &persisted)
				if err != nil || runs != 1 || starts != 0 || markers != 0 || spent != 0 || recoveryRows != wantRecovery || problems != wantProblems ||
					recoveryRows > 0 && (persisted == nil || !persisted.Equal(deadline)) {
					t.Fatalf("runs=%d starts=%d markers=%d recovery=%d turns=%d diagnostics=%d deadline=%v want %v (%v)",
						runs, starts, markers, recoveryRows, spent, problems, persisted, deadline, err)
				}
				t.Logf("runs=%d starts=%d restart markers=%d recovery rows=%d spent=%d expiry problems=%d deadline=%v",
					runs, starts, markers, recoveryRows, spent, problems, persisted)
			}
			initialRecovery := 0
			if tc.existing {
				initialRecovery++
			}
			enq()
			runLifecycleWake(t, e, wake, now.Add(time.Second))
			if tc.foreign {
				var turns int
				var progress []string
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT turns,progress FROM task_recovery WHERE task_id=$1", task).Scan(&turns, &progress); err != nil || turns != 1 || slices.ContainsFunc(progress, func(p string) bool { return strings.HasPrefix(p, "draft-recovery:") }) {
					t.Fatalf("foreign draft changed ordinary recovery: turns=%d progress=%v err=%v", turns, progress, err)
				}
				return
			}
			state(initialRecovery, 0)
			if tc.owner {
				const input = "outage-owner-input"
				e.opInto(t, "message_send", doc{"sessionId": session, "requestId": input, "text": "Owner input during the outage."}, e.ownerHeaders(), &doc{})
				enq()
				runLifecycleWake(t, e, wake, now.Add(10*time.Second))
				var ownerTurns, automaticTurns int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
						(SELECT count(*) FROM message WHERE session_id=$1 AND request_id=$2 AND execution_id IS NOT NULL),
						(SELECT count(*) FROM message WHERE session_id=$1 AND request_id LIKE 'recover:%')`, session, input).
					Scan(&ownerTurns, &automaticTurns); err != nil || ownerTurns != 1 || automaticTurns != 0 {
					t.Fatalf("owner turns=%d automatic turns=%d err=%v", ownerTurns, automaticTurns, err)
				}
				return
			}
			if tc.recovers {
				deliveryMu.Lock()
				repo := deliveryLast.repos[githubPublicRepo]
				repo.problem = ""
				repo.checkedAt = time.Now().UTC()
				repo.ci.OpenListStartedAt = repo.checkedAt.Add(-time.Second)
				repo.ci.OpenListReadAt = repo.checkedAt
				deliveryMu.Unlock()
				runLifecycleWake(t, e, wake, dueAt().Add(time.Second))
				runLifecycleWake(t, e, wake, dueAt().Add(time.Second))
				var turns, restarts int
				var persisted time.Time
				var execution string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT deadline,turns,execution_id,
						(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='stopped_turn_restart')
						FROM task_recovery WHERE task_id=$1`, task).Scan(&persisted, &turns, &execution, &restarts); err != nil ||
					!persisted.Equal(deadline) || turns != 1 || restarts != 1 {
					t.Fatalf("remaining lease not preserved: deadline=%v want=%v turns=%d restarts=%d err=%v", persisted, deadline, turns, restarts, err)
				}
				assertDraftRecoveryHostStart(t, e, task, session, execution, false, nil, 1)
				return
			}
			runLifecycleWake(t, e, wake, dueAt().Add(time.Second))
			state(initialRecovery, 0)
			scheduled := dueAt()
			if !tc.proof && !scheduled.Equal(deadline) {
				t.Fatalf("draft wait did not use the original deadline: due=%s deadline=%s", scheduled, deadline)
			}
			if scheduled.After(deadline.Add(time.Minute)) {
				t.Fatalf("retry exceeded one poll interval past the recovery deadline: due=%s deadline=%s", scheduled, deadline)
			}
			expireAt := deadline
			if scheduled.After(expireAt) {
				expireAt = scheduled
			}
			runLifecycleWake(t, e, wake, expireAt.Add(time.Second))
			var disposition string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, wake).
				Scan(&disposition); err != nil || disposition != "recovery lease exhausted" {
				t.Fatalf("expiry disposition=%q err=%v", disposition, err)
			}
			state(1, 1)
			enq()
			runLifecycleWake(t, e, wake, deadline.Add(time.Minute))
			state(1, 1)
		})
	}
}

// T-FLT-1150 helpers: a never-started run stopped through the execution_stop operation, and the prompt a run is placed with.
func neverStartedStopped(t *testing.T, e *testCoordEnv, outcome string) (taskID, sid, run string) {
	t.Helper()
	taskID, sid, run = newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "running")
	lifecycleSQL(t, e, "UPDATE task SET project_id='hello-world',title='Fix the widget',expected_outcome=$2 WHERE id=$1", taskID, outcome)
	lifecycleSQL(t, e, "UPDATE session SET project_id='hello-world' WHERE id=$1", sid)
	lifecycleSQL(t, e, "UPDATE execution SET project_id='hello-world',state='preparing',observation='confirmed',started_at=NULL WHERE id=$1", run)
	var out doc
	e.opInto(t, "execution_stop", doc{"executionId": run}, e.ownerHeaders(), &out)
	var state string
	_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text FROM execution WHERE id=$1`, run).Scan(&state)
	if state != "cancelled" {
		t.Fatalf("execution_stop left the unplaced run %q", state)
	}
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, taskID, awaitingRecovery)
	return taskID, sid, run
}

func placedPrompt(t *testing.T, e *testCoordEnv, runID string) string {
	t.Helper()
	var command dispatchStartCommand
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		placed, err := executionGetAs[dispatchExecution](q, runID)
		if err != nil {
			return err
		}
		// A writer start verifies its checkout origin against a checkout on its host: place it on the project's first
		// environment host when the project has one, as placement would.
		host := "placement-host"
		var settings runSettings
		if jsonRoundTrip(projectSettingsOf(q, deref(placed.projectID())), &settings); len(settings.Environments) > 0 {
			host = settings.Environments[0].HostID
		}
		command, err = e.app.startCommand(q, &placed, host, nil)
		return err
	}); err != nil {
		t.Fatalf("placement: %v", err)
	}
	var payload struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(command.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	return payload.Text
}

func wakeForReplacement(t *testing.T, e *testCoordEnv, taskID, sid, previous string) string {
	t.Helper()
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, taskID) }); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	var next string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM execution WHERE session_id=$1 AND id<>$2 AND kind='agent_run' AND state<>'cancelled'`, sid, previous).Scan(&next); err != nil {
		t.Fatalf("no replacement run: %v", err)
	}
	return next
}

// The run after a cancelled never-started run is a first start placed with the task's current text, also when the
// brief is edited while the replacement prepares, and when the outcome itself says "retained work".
func TestRunAfterCancelledNeverStartedRunGetsCurrentTaskText(t *testing.T) {
	for _, tc := range []struct {
		name, outcome string
		edited        bool
	}{
		{"plain", "Old outcome text", false},
		{"edited while preparing", "Old outcome text", true},
		{"outcome says retained work", "retained work", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			taskID, sid, run := neverStartedStopped(t, e, tc.outcome)
			next := wakeForReplacement(t, e, taskID, sid, run)
			want := tc.outcome
			if tc.edited {
				want = "Brief edited while preparing"
				lifecycleSQL(t, e, "UPDATE task SET title='Fix the widget now',expected_outcome=$2 WHERE id=$1", taskID, want)
			}
			text := placedPrompt(t, e, next)
			title := "Fix the widget"
			if tc.edited {
				title = "Fix the widget now"
			}
			for _, need := range []string{"Task ", title, want, "Do the task under the project rules"} {
				if !strings.Contains(text, need) {
					t.Fatalf("prompt lacks %q:\n%s", need, text)
				}
			}
			if strings.Contains(text, "Fleet recovery") || strings.Contains(text, "Old outcome text") && tc.edited {
				t.Fatalf("stale or recovery-framed prompt:\n%s", text)
			}
			var turns int
			_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(max(turns),0) FROM task_recovery WHERE task_id=$1`, taskID).Scan(&turns)
			if turns != 0 {
				t.Fatalf("the first start used %d recovery turns", turns)
			}
		})
	}
}

// A first-start replacement that is also stopped before handout is replaced by another run, not returned again.
func TestCancelledFirstStartReplacementIsReplacedAgain(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sid, run := neverStartedStopped(t, e, "Old outcome text")
	second := wakeForReplacement(t, e, taskID, sid, run)
	var out doc
	e.opInto(t, "execution_stop", doc{"executionId": second}, e.ownerHeaders(), &out)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, taskID, awaitingRecovery)
	third := wakeForReplacement(t, e, taskID, sid, second)
	if third == second || third == run {
		t.Fatalf("the cancelled replacement came back: %s", third)
	}
	if text := placedPrompt(t, e, third); !strings.Contains(text, "Fix the widget") {
		t.Fatalf("second replacement lacks the task text:\n%s", text)
	}
}

// A task-bound review-head run gets the task text too; the caller's text never replaces it.
func TestReviewHeadRunGetsTaskText(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "running")
	lifecycleSQL(t, e, "UPDATE task SET project_id='hello-world',title='Fix the widget',expected_outcome='Review outcome' WHERE id=$1", taskID)
	lifecycleSQL(t, e, "UPDATE session SET project_id='hello-world',payload=coalesce(payload,'{}'::jsonb)||jsonb_build_object('reviewHead',$2::text) WHERE id=$1", sid, strings.Repeat("b", 40))
	lifecycleSQL(t, e, "UPDATE execution SET project_id='hello-world',state='preparing',started_at=NULL,data=coalesce(data,'{}'::jsonb)||jsonb_build_object('dispatch',jsonb_build_object('input','Begin')) WHERE id=$1", run)
	text := placedPrompt(t, e, run)
	for _, need := range []string{"Fix the widget", "Review outcome", "Begin"} {
		if !strings.Contains(text, need) {
			t.Fatalf("review-head prompt lacks %q:\n%s", need, text)
		}
	}
}

func TestP2322ExplicitRetryNeverStartedUsesFirstStart(t *testing.T) {
	e := openTestCoordinator(t, false)
	id, sid, prior := newID(), newID(), newID()
	// The cancelled attempt can follow real work. Only the latest attempt determines admission.
	lifecycleTask(t, e, id, sid, newID(), "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id='hello-world',expected_outcome='Full task brief F2' WHERE id=$1", id)
	lifecycleSQL(t, e, "UPDATE session SET project_id='hello-world' WHERE id=$1", sid)
	lifecycleSQL(t, e, "UPDATE execution SET project_id='hello-world' WHERE task_id=$1", id)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,session_id,directed_by)
		VALUES($1,'agent_run','preparing','confirmed','hello-world',$2,$3,$4)`, prior, id, sid, testOwnerEmail)
	var stopped doc
	e.opInto(t, "execution_stop", doc{"executionId": prior}, e.ownerHeaders(), &stopped)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, id, awaitingRecovery)
	var run string
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		session, err := sessionByID(q, sid)
		if err != nil {
			return err
		}
		next, err := admitTaskRecoveryTurn(q, task, &session, db.TaskRecovery{TaskID: id}, nil, "Approved concrete retry", "")
		if err != nil {
			return err
		}
		if next == nil {
			return fmt.Errorf("missing replacement")
		}
		run = next.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if run == prior {
		t.Fatal("returned cancelled run")
	}
	text := placedPrompt(t, e, run)
	if strings.Contains(text, "nothing had started") || !strings.Contains(text, "Check for existing work") {
		t.Fatalf("incorrect earlier work history: %s", text)
	}
	for _, want := range []string{id, "Full task brief F2", "Approved concrete retry", "Do the task"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q: %s", want, text)
		}
	}
	if strings.Contains(text, "resume the existing task and worktree from retained work") {
		t.Fatalf("invented retained work: %s", text)
	}
	var request string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(request_id,'') FROM message WHERE execution_id=$1`, run).Scan(&request); err != nil || request != "first-start:"+prior {
		t.Fatalf("request id %q: %v", request, err)
	}
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM task_recovery WHERE task_id=$1 AND turns>0`, id).Scan(&n); err != nil || n != 0 {
		t.Fatalf("recovery charged %d: %v", n, err)
	}
}

func TestP2322PipelineAgentReceivesAttributedTask(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, sid, step, pipeline := newID(), newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, step, "running")
	lifecycleSQL(t, e, `UPDATE task SET project_id='hello-world',title='Pipeline linked task',expected_outcome='Pipeline exact expected outcome' WHERE id=$1`, task)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,data) VALUES($1,'pipeline_run','running','hello-world',$2,$3)`, pipeline, task, jsonBytes(doc{"pipelineId": "test-pipeline", "projectId": "hello-world", "taskId": task}))
	lifecycleSQL(t, e, `UPDATE session SET project_id='hello-world',task_id=NULL,pipeline_run_id=$2 WHERE id=$1`, sid, pipeline)
	lifecycleSQL(t, e, `UPDATE execution SET project_id='hello-world',task_id=NULL,state='preparing',started_at=NULL,data=coalesce(data,'{}'::jsonb)||jsonb_build_object('dispatch',jsonb_build_object('projectId','hello-world','input','Pipeline prompt')) WHERE id=$1`, step)
	text := placedPrompt(t, e, step)
	for _, want := range []string{task, "Pipeline linked task", "Pipeline exact expected outcome", "Pipeline prompt"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q: %s", want, text)
		}
	}
}

func TestP2322ProblemRecoverNeverStartedIsFirstStart(t *testing.T) {
	e := openTestCoordinator(t, false)
	id, sid, prior := neverStartedStopped(t, e, "Problem-route original trace")
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		return taskRecoveryProblem(q, task, prior, sid, "Never started", "run_failed")
	}); err != nil {
		t.Fatal(err)
	}
	var pid string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM problem WHERE cause=$1 AND state='open'`, taskRecoveryCause(id, "run_failed")).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	var reply contract.ProblemRecoverReply
	e.opInto(t, "problem_recover", doc{"id": pid, "action": "retry", "reason": "First actual start"}, e.ownerHeaders(), &reply)
	if reply.ExecutionId == nil {
		t.Fatal("retry did not admit an execution")
	}
	text := placedPrompt(t, e, *reply.ExecutionId)
	for _, want := range []string{id, "Problem-route original trace", "First actual start", "Do the task"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %s", want, text)
		}
	}
	if strings.Contains(text, "resume the existing task and worktree from retained work") {
		t.Fatalf("incorrect recovery framing: %s", text)
	}
}

func TestP2322DirectTaskSessionStartHasOneBrief(t *testing.T) {
	e := openTestCoordinator(t, false)
	const brief = "Direct PM trace remains complete"
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": "desiign", "title": "PM direct task", "expectedOutcome": brief}, e.ownerHeaders(), &task)
	var started contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": "desiign", "taskId": task.Id, "profileId": "codex-researcher", "requestId": "p2322-pm", "text": "Investigate now"}, e.ownerHeaders(), &started)
	text := placedPrompt(t, e, rawText(started.ExecutionId))
	if strings.Count(text, brief) != 1 || strings.Count(text, "Task UUID (taskId): "+task.Id) != 1 || !strings.Contains(text, "Investigate now") {
		t.Fatalf("direct start has wrong brief: %s", text)
	}
}

func TestP2322TaskBriefRejectsOtherProject(t *testing.T) {
	e := openTestCoordinator(t, false)
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "running")
	lifecycleSQL(t, e, `UPDATE task SET project_id='hello-world',expected_outcome='other-project-private' WHERE id=$1`, id)
	var err error
	err = e.appStore.Read(e.ctx, nil, func(q *Request) error { _, err := taskStartText(q, id, "desiign"); return err })
	var he *HTTPError
	if !errors.As(err, &he) || he.Code != 403 {
		t.Fatalf("wrong-project brief refusal = %v", err)
	}
}

func TestC11UnhandedReplacementReceivesFullEditedBrief(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sessionID, firstRun := neverStartedStopped(t, e, "OLD BRIEF: discard on edit")
	replacement := wakeForReplacement(t, e, taskID, sessionID, firstRun)
	title := "C11 current title"
	brief := "Retain the first paragraph with punctuation: A, B.\n\n" +
		strings.Repeat("retain this entire line\n", 64) + "Final acceptance criterion: exactly one unhanded replacement."
	lifecycleSQL(t, e, "UPDATE task SET title=$2,expected_outcome=$3 WHERE id=$1", taskID, title, brief)
	start := placedPrompt(t, e, replacement)
	if strings.Count(start, brief) != 1 {
		t.Fatalf("replacement start lacks exactly one full current brief (start payload %d bytes, expected brief %d bytes)", len(start), len(brief))
	}
	if !strings.Contains(start, title) || strings.Contains(start, "OLD BRIEF: discard on edit") {
		t.Fatal("replacement start must contain the current title and exclude the stale brief")
	}
}

func TestP2322TombstonedTaskKeepsOnlyCallerText(t *testing.T) {
	e := openTestCoordinator(t, false)
	const title = "private title before task removal"
	const brief = "private outcome before task removal"
	const input = "caller text retained independently of task"
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": "desiign", "title": title, "expectedOutcome": brief}, e.ownerHeaders(), &task)
	var started contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": "desiign", "taskId": task.Id, "profileId": "codex-researcher", "requestId": "p2322-hidden", "text": input}, e.ownerHeaders(), &started)
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		if _, err := q.tx.Exec(q.ctx(), `SELECT set_config('fleet.deleted','on',true)`); err != nil {
			return err
		}
		_, err := q.tx.Exec(q.ctx(), "UPDATE task SET tombstoned_at=now() WHERE id=$1", task.Id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		_, err := q.db().TaskGet(q.ctx(), task.Id)
		return err
	})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("tombstoned task must be unavailable to the placement query: %v", err)
	}

	text := placedPrompt(t, e, rawText(started.ExecutionId))
	if text != input {
		t.Fatal("placement must retain caller input without revealing hidden task text")
	}
}

func TestP2322OnlyStartHandoutChangesFirstStart(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name, command  string
		started, first bool
	}{
		{name: "stop command alone", command: "stop", first: true},
		{name: "start handed out before receipt", command: "start"},
		{name: "started receipt retained", started: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskID, _, run := neverStartedStopped(t, e, "Full brief")
			if tc.command != "" {
				lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,project_id,kind,status,handed_out,payload)
					VALUES($1,$2,'hello-world',$3::text,'stopped',true,'{}')`, newID(), run, tc.command)
			}
			if tc.started {
				lifecycleSQL(t, e, "UPDATE execution SET started_at=now()-interval '1 min' WHERE id=$1", run)
			}
			want := ""
			if tc.first {
				want = run
			}
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				got, err := taskNeverStarted(q, taskID)
				if err != nil {
					return err
				}
				if got != want {
					return fmt.Errorf("first-start candidate = %q, want %q", got, want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestP2322ProjectOnlyRecoverySeesIssuedStart(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, host = "hello-world", "c11-project-only"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	taskID, sessionID, executionID := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sessionID, executionID, "running")
	lifecycleSQL(t, e, "UPDATE task SET project_id=$2 WHERE id=$1", taskID, project)
	lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sessionID, project)
	lifecycleSQL(t, e, "UPDATE execution SET project_id=$2,state='preparing',started_at=NULL WHERE id=$1", executionID, project)
	var start dispatchStartCommand
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		run, err := executionGetAs[dispatchExecution](q, executionID)
		if err != nil {
			return err
		}
		start, err = e.app.startCommand(q, &run, host, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	code, body := e.callJSON(t, "POST", contract.RoutePoll.Path+"?wait=1ms", contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
		Load: testPlacementLoad(),
	}, headers)
	if code != http.StatusOK {
		t.Fatalf("host poll: HTTP %d %v", code, body)
	}
	var commandProjectless, handedOut bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT project_id IS NULL,handed_out FROM command WHERE id=$1",
		start.ID).Scan(&commandProjectless, &handedOut); err != nil || !commandProjectless || !handedOut {
		t.Fatalf("expected real projectless handout: projectless=%t handed=%t err=%v", commandProjectless, handedOut, err)
	}
	// Model cancellation with no started receipt while retaining the issued command.
	lifecycleSQL(t, e, "UPDATE execution SET state='cancelled' WHERE id=$1", executionID)
	operator := &Person{Email: "c11-operator@trial.test", Roles: []string{"operator"}, ProjectScope: []string{project}}
	if err := e.appStore.Read(e.ctx, &Request{person: operator}, func(q *Request) error {
		var visible int
		if err := q.tx.QueryRow(q.ctx(), "SELECT count(*) FROM command WHERE id=$1", start.ID).Scan(&visible); err != nil || visible != 0 {
			return fmt.Errorf("operator scope must hide the projectless start: visible=%d err=%v", visible, err)
		}
		got, err := taskNeverStarted(q, taskID)
		if err != nil {
			return err
		}
		if got != "" {
			return fmt.Errorf("project-only scope misclassified an issued start as first start: %q", got)
		}
		if err := q.tx.QueryRow(q.ctx(), "SELECT count(*) FROM command WHERE id=$1", start.ID).Scan(&visible); err != nil || visible != 0 {
			return fmt.Errorf("first-start check did not restore operator scope: visible=%d err=%v", visible, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
