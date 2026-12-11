package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestInstalledAbandonedPublisherSettlesExactResult(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	for _, tc := range []struct {
		name, policy, report, want  string
		wrongHead, wrongRun, reject bool
	}{
		{name: "automatic", policy: "{}", report: "succeeded", want: "completed"},
		{name: "human offer", policy: `{"acceptance":"human"}`, want: "offer"},
		{name: "wrong head", policy: "{}", wrongHead: true},
		{name: "wrong execution", policy: "{}", wrongRun: true},
		{name: "rejected", policy: "{}", reject: true},
		{name: "explicit failure", policy: "{}", report: "failed"},
		{name: "required original missing", policy: `{"artifacts":["proof.txt"]}`},
		{name: "unknown requirement", policy: `{"extraEvidence":true}`},
		{name: "live check unverified", policy: `{"liveCheck":"Check the installed result"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			now := time.Now().UTC().Truncate(time.Second)
			pr := installedRecoveryTestPR(sid, now.Add(-time.Hour))
			lifecycleTask(t, e, id, sid, run, "failed")
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting recovery',completion_requirements=$3,
				result_destination='A reviewed Fleet PR with scoped evidence' WHERE id=$1`, id, project, tc.policy)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,observation='unconfirmed',problem='unknown:abandoned',ended_at=$3,
				data=CASE WHEN $4='' THEN '{}'::jsonb ELSE jsonb_build_object('report',jsonb_build_object('outcome',$4::text)) END WHERE id=$1`,
				run, project, now, tc.report)
			if tc.reject {
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,execution_id,text,state,answer,answered_at)
					VALUES($1,'acceptance',$2,$3,$4,'Reject the delivered result','answered','rejected',now())`, newID(), project, id, run)
			}
			head, publisher := pr.HeadSHA, run
			if tc.wrongHead {
				head = strings.Repeat("c", 40)
			}
			if tc.wrongRun {
				publisher = newID()
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if err := audit(q, "forge:"+pr.Repo+":"+head, "code-review", nil,
					doc{"repo": pr.Repo, "host": "github.com", "taskId": id, "headSha": head,
						"branch": pr.Branch, "sourceExecutionId": publisher}, auditExtra{ProjectID: &project}); err != nil {
					return err
				}
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				return retainTaskDelivery(q, task, pr)
			}); err != nil {
				t.Fatal(err)
			}
			if tc.name == "automatic" {
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					task, err := taskLoad(q, id)
					if err != nil {
						return err
					}
					return taskRecoveryProblem(q, task, run, sid, "Old recovery after installation", "delivery")
				}); err != nil {
					t.Fatal(err)
				}
				lifecycleSQL(t, e, "UPDATE task_wake SET disposition='delivery requires recovery' WHERE id=$1", "task:"+id)
				migration, err := migrationFS.ReadFile("migrations/20261208T0313Z_resume_tail_waits.sql")
				if err != nil {
					t.Fatal(err)
				}
				lifecycleSQL(t, e, string(migration))
			}
			runLifecycleWake(t, e, "task:"+id, now.Add(2*time.Second))
			var state, qid, offered string
			err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state,coalesce(q.id,''),coalesce(t.delivered_result->>'executionId','')
				FROM task t LEFT JOIN question q ON q.task_id=t.id AND q.kind='acceptance' AND q.state='open' WHERE t.id=$1`, id).Scan(&state, &qid, &offered)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.want {
			case "completed":
				if state != tc.want || qid != "" {
					t.Fatalf("expected automatic settlement, got state %s and offer %q", state, qid)
				}
				var recoveryOpen bool
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM problem WHERE cause=$1 AND state='open')`,
					taskRecoveryCause(id, "delivery")).Scan(&recoveryOpen); err != nil || recoveryOpen {
					t.Fatalf("delivery Problem remained open = %t (%v)", recoveryOpen, err)
				}
			case "offer":
				if state != "waiting" || offered != run {
					t.Fatalf("expected offer for exact publisher, got state %s and execution %q", state, offered)
				}
				var detail contract.TaskDetail
				e.opInto(t, "task_get", doc{"taskId": id}, e.ownerHeaders(), &detail)
				if detail.DeliveredResult == nil || qid != "" {
					t.Fatalf("expected Delivered with no open question: %+v, %q", detail.DeliveredResult, qid)
				}
				var answer contract.TaskDetail
				e.opInto(t, "task_accept", doc{"taskId": id, "resultId": detail.DeliveredResult.ResultId}, e.ownerHeaders(), &answer)
				if answer.State != "completed" || answer.AcceptanceEvidence == nil {
					t.Fatalf("result could not be accepted: %+v", answer)
				}
			default:
				if state == "completed" || qid != "" {
					t.Fatalf("ineligible delivery settled: state %s and offer %q", state, qid)
				}
			}
		})
	}
}

func TestOrphanedDesignWriterReturnsToDesign(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, blocker := range []string{"none", "open offer", "active designer"} {
		t.Run(blocker, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "preparing")
			lifecycleSQL(t, e, `UPDATE task SET project_id='fleet',completion_requirements='{"visualImpact":"visual"}' WHERE id=$1`, id)
			lifecycleSQL(t, e, `UPDATE session SET project_id='fleet',payload='{"role":"worker"}' WHERE id=$1`, sid)
			lifecycleSQL(t, e, `UPDATE execution SET project_id='fleet',started_at=NULL WHERE id=$1`, run)
			switch blocker {
			case "open offer":
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,state,data)
					VALUES($1,'operator_decision','fleet',$2,'Choose a design','open','{"designOffer":{"revision":1}}')`, newID(), id)
			case "active designer":
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,project_id,task_id,state,profile_id)
					VALUES($1,'agent_run','fleet',$2,'preparing','codex-designer')`, newID(), id)
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				writer, err := executionGetAs[dispatchExecution](q, run)
				if err != nil {
					return err
				}
				retired, err := retireOrphanedDesignWriter(q, &writer, designWaitsForDesigner)
				if err == nil && retired != (blocker == "none") {
					t.Errorf("retired writer = %t with %s", retired, blocker)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if blocker == "none" {
				runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
				var state, execution string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state,x.state FROM task t JOIN execution x ON x.task_id=t.id
					WHERE x.id=$1`, run).Scan(&state, &execution); err != nil || state != "waiting" || execution != "cancelled" {
					t.Fatalf("orphaned design writer left task %q, execution %q (%v)", state, execution, err)
				}
			}
		})
	}
}

func TestPermissionWaitDoesNotHideIdleTask(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now()
	cutoff := now.Add(-taskIdleInterval())
	for _, tc := range []struct {
		reason      string
		stale, want bool
	}{
		{reason: "permission", stale: true, want: true},
		{reason: "permission"},
		{reason: "host", stale: true},
	} {
		id := newID()
		lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,directed_by,updated_at)
			VALUES($1,$1,'specq','in_progress',$2,$3)`, id, testOwnerEmail, cutoff.Add(-time.Minute))
		lastUpdate := cutoff.Add(time.Minute)
		if tc.stale {
			lastUpdate = cutoff.Add(-time.Minute)
		}
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,task_id,project_id,wait_reason,updated_at)
			VALUES($1,'agent_run','preparing',$2,'specq',$3,$4)`, newID(), id, tc.reason, lastUpdate)
		if err := auditTaskLiveness(e.ctx, e.app, now); err != nil {
			t.Fatal(err)
		}
		var stalled bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM problem WHERE state='open' AND cause=$1)`,
			taskRecoveryCause(id, "stalled")).Scan(&stalled); err != nil || stalled != tc.want {
			t.Fatalf("wait %s stale=%t: stall = %t, want %t (%v)", tc.reason, tc.stale, stalled, tc.want, err)
		}
	}
}

func TestTaskReplyKeepsQuestionFenceForOwnWorker(t *testing.T) {
	e := openTestCoordinator(t, false)
	bot := newID()
	e.opInto(t, "bot_settings_save", doc{"botId": bot, "projectId": "specq", "baseRevision": 0,
		"settings": doc{"name": "Reply fixture", "purpose": "PM", "profileId": "pm", "instructions": "Invented reply fixture."}}, e.ownerHeaders(), &doc{})
	for _, target := range []string{"worker", "bot", "side", "worker with information"} {
		t.Run(target, func(t *testing.T) {
			id, sid, run, answer := newID(), newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			lifecycleSQL(t, e, `UPDATE task SET project_id='specq' WHERE id=$1`, id)
			lifecycleSQL(t, e, `UPDATE session SET project_id='specq' WHERE id=$1`, sid)
			lifecycleSQL(t, e, `UPDATE execution SET project_id='specq' WHERE id=$1`, run)
			if target == "bot" {
				lifecycleSQL(t, e, `UPDATE session SET bot_id=$2,subject='task:'||$3,payload='{"role":"pm"}' WHERE id=$1`, sid, bot, id)
			}
			if target == "side" {
				lifecycleSQL(t, e, `UPDATE session SET task_id=NULL WHERE id=$1`, sid)
			}
			var holder *string
			if target != "worker with information" {
				holder = ptr("bot:" + bot)
			}
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,state,addressed_to)
				VALUES($1,'operator_decision','specq',$2,'Earlier task question','open',$3)`, newID(), id, holder)
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				_, err := askQuestionAs(q, questionAsk{ID: answer, Kind: "agent_question", Text: "What should I use?",
					TaskID: id, ProjectID: "specq", SessionID: &sid, ExecutionID: &run, AskedBy: ptr("execution:" + run)})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			e.opInto(t, "question_answer", doc{"questionId": answer, "answer": "Use the agreed target"}, e.ownerHeaders(), &doc{})
			runLifecycleWake(t, e, "reply:"+answer, time.Now().Add(time.Second))
			var count int
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM message WHERE session_id=$1 AND request_id=$2",
				sid, "reply:"+answer).Scan(&count); err != nil || (count == 1) != (target != "worker") {
				t.Fatalf("%s got %d reply messages (%v)", target, count, err)
			}
		})
	}
}

func TestBotTriggerSeesAnsweredQuestionWithOpenBlocker(t *testing.T) {
	e := openTestCoordinator(t, false)
	bot, other := newID(), newID()
	id, sid, run, answer := newID(), newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id='specq' WHERE id=$1`, id)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,state,addressed_to)
		VALUES($1,'operator_decision','specq',$2,'Bot blocker','open','bot:'||$3),
		($4,'agent_question','specq',$2,'Question for owner','open',NULL)`, newID(), id, bot, answer)
	lifecycleSQL(t, e, `UPDATE question SET state='answered',answer='Proceed',answered_at=now() WHERE id=$1`, answer)
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		for _, targetID := range []string{bot, other} {
			target := triggerTarget{botID: targetID, bot: &botFull{}}
			target.bot.ProjectId = "specq"
			target.bot.Director = testOwnerEmail
			parts, _, _, err := triggerChanges(q, db.Trigger{IfChanged: []string{"question"}}, target, q.peopleSnapshot().person(testOwnerEmail), time.Now(), false)
			if err != nil {
				return err
			}
			got := slices.ContainsFunc(parts, func(p threadPart) bool {
				return p.Text == "question "+answer+" answered on task "+id
			})
			if got != (targetID == bot) {
				t.Errorf("answered signal present = %t for addressed bot = %t, signals = %v", got, targetID == bot, parts)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
