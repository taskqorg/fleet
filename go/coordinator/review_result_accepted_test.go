package main

import (
	"fmt"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestAcceptedDeliveryClearsOnlyMatchingPrestartReviewProblems(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, repo, bot, dutyRun = "hello-world", "taskqorg/fleet", "accepted-review-duty", "accepted-review-duty-run"
	head := strings.Repeat("a", 40)
	otherHead := strings.Repeat("b", 40)
	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ($1,$2,$3,1)`, bot, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id, bot_id) VALUES ('accepted-review-duty-session',$1,$2)`, project, bot)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state, session_id, bot_id)
		VALUES ($1,$2,'agent_run','running','accepted-review-duty-session',$3)`, dutyRun, project, bot)
	for i, tc := range []struct {
		name, reviewHead, repoPin                                                                                                     string
		started, active, unconfirmed, noPass, wrongBranch, ambiguous, direct, late, deadline, wantClosed, oldPass, wrongHash, isolate bool
	}{
		{name: "sweep isolates a failing Problem", reviewHead: head, wantClosed: true, isolate: true},
		{name: "direct escalation before the sweep", reviewHead: head, direct: true, wantClosed: true},
		{name: "owner deadline before the sweep", reviewHead: head, deadline: true, wantClosed: true},
		{name: "late result delivery", reviewHead: head, late: true},
		{name: "different head", reviewHead: otherHead},
		{name: "different repository", reviewHead: head, repoPin: "github:github.com/taskqorg/other"},
		{name: "started review", reviewHead: head, started: true},
		{name: "active task", reviewHead: head, active: true},
		{name: "unconfirmed run", reviewHead: head, unconfirmed: true},
		{name: "missing independent review", reviewHead: head, noPass: true},
		{name: "old pass recorded after the failed review", reviewHead: head, oldPass: true},
		{name: "artifact digest differs from receipt", reviewHead: head, wrongHash: true},
		{name: "different branch", reviewHead: head, wrongBranch: true},
		{name: "ambiguous acceptance", reviewHead: head, ambiguous: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, writerSession, writer, reviewerSession, run := newID(), newID(), newID(), newID(), newID()
			lifecycleTask(t, e, task, writerSession, writer, "succeeded")
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2 WHERE id=$1`, task, project)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, writerSession, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2, data='{"projectSnapshot":{"settings":{}}}' WHERE id=$1`, writer, project)
			lifecycleSQL(t, e, `INSERT INTO session (id,project_id,created_by_session_id,created_by_execution_id,payload)
				VALUES ($1,$2,$3,$4,$5)`, reviewerSession, project, writerSession, writer,
				jsonBytes(doc{"role": "reviewer", "access": "read", "branch": false, "reviewHead": tc.reviewHead,
					"startRepo": firstString(tc.repoPin, "github:github.com/"+repo)}))
			lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,session_id,project_id,started_at,ended_at)
				VALUES ($1,'agent_run','failed',
					CASE WHEN $4::boolean THEN 'unconfirmed'::observation ELSE 'confirmed'::observation END,$2,$3,
					CASE WHEN $5::boolean THEN now()-interval '2 hours' END,now()-interval '1 hour')`,
				run, reviewerSession, project, tc.unconfirmed, tc.started)
			lifecycleSQL(t, e, `INSERT INTO review_result_work(execution_id,status) VALUES ($1,'failed')`, run)

			pr := deliveryMergedPR{Repo: repo, Number: int64(i + 1), URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, i+1),
				Branch: "fleet/" + writerSession, HeadSHA: head, MergeSHA: otherHead,
				Stage: string(contract.DeliveryStageInstalled), ReleaseCovered: true,
				InstalledOn: []taskDeliveryHostProof{{Target: "coordinator", Version: "v1"}}}
			if tc.wrongBranch {
				pr.Branch = "fleet/elsewhere"
			}
			if !tc.noPass {
				passRun, passSession, artifact := newID(), newID(), newID()
				digest := strings.Repeat("d", 64)
				receiptDigest := digest
				if tc.wrongHash {
					receiptDigest = strings.Repeat("e", 64)
				}
				lifecycleSQL(t, e, `INSERT INTO session (id,project_id,created_by_session_id,created_by_execution_id,payload)
					VALUES ($1,$2,$3,$4,$5)`, passSession, project, writerSession, writer,
					jsonBytes(doc{"role": "reviewer", "access": "read", "branch": false, "reviewHead": head,
						"startRepo": "github:github.com/" + repo}))
				lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,session_id,project_id,review_task_id,started_at,ended_at)
					VALUES ($1,'agent_run','succeeded','confirmed',$2,$3,$4,
						now()-CASE WHEN $5::boolean THEN interval '3 hours' ELSE interval '30 minutes' END,
						now()-CASE WHEN $5::boolean THEN interval '2 hours' ELSE interval '20 minutes' END)`,
					passRun, passSession, project, task, tc.oldPass)
				lifecycleSQL(t, e, `INSERT INTO artifact (id,scope,project_id,task_id,execution_id,session_id,
						name,media_type,content_hash,size,state,role,created_at,updated_at)
					SELECT $1,'prod',$2,$3,$4,$5,'review.md','text/markdown',$6,160,'stored','original',
						started_at + interval '1 minute',started_at + interval '1 minute' FROM execution WHERE id=$4`,
					artifact, project, task, passRun, passSession, digest)
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,actor,project_id,value)
					VALUES ($1,$2,'code-review','fleet',$3,$4)`, newID(), "forge:"+repo+":"+head, project,
					jsonBytes(forgeAuditEntry{ExecutionID: writer, SessionID: writerSession, TaskID: task, Provider: "github",
						Host: "github.com", Repo: repo, Branch: pr.Branch, HeadSha: head, ArtifactID: artifact, ArtifactSha256: receiptDigest,
						ReviewExecutionID: passRun, ReviewSessionID: passSession, Independent: true}))
			}
			if !tc.active {
				lifecycleSQL(t, e, `WITH a AS (
					UPDATE task SET state='completed',accepted_at=now(),accepted_by='fleet:delivery' WHERE id=$1
					RETURNING id, project_id)
					INSERT INTO audit_log(id,target,field,actor,project_id,value,payload)
					SELECT $2,id,'delivery_reconciled','fleet',project_id,$3,'{"reason":"auto_accepted"}' FROM a`, task, newID(), jsonBytes(pr))
			}
			if tc.ambiguous {
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,actor,project_id,value,payload,at)
					SELECT $2,target,field,actor,project_id,value,payload,at FROM audit_log WHERE target=$1 AND field='delivery_reconciled'`, task, newID())
			}
			var problems, questions []string
			if !tc.late {
				for j, cause := range []string{reviewResultCause(run), reviewRequesterCause(run)} {
					problem, question := newID(), newID()
					problems, questions = append(problems, problem), append(questions, question)
					lifecycleSQL(t, e, `INSERT INTO question(id, task_id, project_id, kind, state, text, answer, cause)
						VALUES ($1,$2,$3,'operator_decision', CASE WHEN $5::boolean THEN 'answered'::question_state ELSE 'open'::question_state END,
							'Old review question', CASE WHEN $5::boolean THEN 'Prior answer' END,$4)`, question, task, project, cause, j == 1)
					lifecycleSQL(t, e, `INSERT INTO problem (id, cause, source, rule, project_id, text, owner_bot_id, question_id, data)
						VALUES ($1,$2,'review-result','test',$3,'Earlier review failed',$4,$5,
							jsonb_build_object('taskId',$6::text,'executionId',$7::text))`, problem, cause, project, bot, question, task, run)
				}
			}
			if tc.direct {
				duty := scopedRequest(e.ctx, e.app, &Person{Email: testOwnerEmail, Owner: true})
				duty.agent = "execution:" + dutyRun
				out, err := e.app.runOp(duty, "problem_escalate", jsonBytes(doc{"id": problems[0], "kind": "only-you", "text": "Obsolete escalation"}), nil)
				if err != nil {
					t.Fatal(err)
				}
				reply := out.(contract.ProblemEscalateReply)
				if reply.Problem.State != "closed" || reply.QuestionId != "" {
					t.Fatalf("stale escalation created a question: %+v", reply)
				}
			}
			if tc.deadline {
				err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					problem, err := q.db().ProblemLock(q.ctx(), problems[0])
					if err != nil {
						return err
					}
					return handOffDueProblem(q, problem)
				})
				if err != nil {
					t.Fatal(err)
				}
				var state string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM problem WHERE id=$1`, problems[0]).Scan(&state); err != nil || state != "closed" {
					t.Fatalf("owner deadline did not close stale Problem: %s, %v", state, err)
				}
			}
			if tc.late {
				if err := kitOf(e.app).runOne(e.ctx, reviewResultQueue, &kitClaim{Key: run, Guard: []any{int32(0)}}); err != nil {
					t.Fatal(err)
				}
				var delivered bool
				var open int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT delivered_at IS NOT NULL,
					(SELECT count(*) FROM problem WHERE data->>'executionId'=$1) FROM review_result_work WHERE execution_id=$1`, run).
					Scan(&delivered, &open); err != nil || !delivered || open != 0 {
					t.Fatalf("late result created a Problem or still has queued work: delivered=%v count=%d err=%v", delivered, open, err)
				}
				return
			}
			if tc.isolate {
				// Make the first row fail within its own write transaction. It stays
				// at the head of the open set while the next page clears the next row.
				lifecycleSQL(t, e, fmt.Sprintf(`CREATE FUNCTION reject_review_close() RETURNS trigger
					LANGUAGE plpgsql AS $$ BEGIN
						IF OLD.id = '%s' AND NEW.state = 'closed' THEN
							RAISE EXCEPTION 'blocked test review close';
						END IF;
						RETURN NEW;
					END $$`, problems[0]))
				lifecycleSQL(t, e, `CREATE TRIGGER reject_review_close BEFORE UPDATE ON problem
					FOR EACH ROW EXECUTE FUNCTION reject_review_close()`)
				err := reconcileAcceptedReviewProblems(e.ctx, e.app, 1)
				if err == nil || !strings.Contains(err.Error(), "blocked test review close") {
					t.Fatalf("sweep did not retain the first item error: %v", err)
				}
				cursor := e.app.acceptedReviewCursor
				if cursor.after == 0 || cursor.through == 0 {
					t.Fatalf("failed first item did not advance the pinned sweep: %+v", cursor)
				}
				if err := reconcileAcceptedReviewProblems(e.ctx, e.app, 1); err != nil {
					t.Fatal(err)
				}
				var first, second string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.state, later.state FROM problem p, problem later
					WHERE p.id=$1 AND later.id=$2`, problems[0], problems[1]).Scan(&first, &second); err != nil ||
					first != "open" || second != "closed" || e.app.acceptedReviewCursor.through != cursor.through {
					t.Fatalf("item failure blocked the next page or changed its upper bound: %s/%s (%v)", first, second, err)
				}
				lifecycleSQL(t, e, `DROP TRIGGER reject_review_close ON problem`)
			}
			for range 2 {
				if err := reconcileAcceptedReviewProblems(e.ctx, e.app, taskWakeCohort); err != nil {
					t.Fatal(err)
				}
			}
			for j, problem := range problems {
				var state, questionState, answer string
				var auditCount int
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.state, q.state, coalesce(q.answer,''),
					(SELECT count(*) FROM audit_log WHERE target='problem:' || p.id AND field='close')
					FROM problem p JOIN question q ON q.id=p.question_id WHERE p.id=$1`, problem).
					Scan(&state, &questionState, &answer, &auditCount)
				if err != nil {
					t.Fatal(err)
				}
				if (state == "closed") != tc.wantClosed || (auditCount == 1) != tc.wantClosed {
					t.Fatalf("Problem state/audit = %s/%d, want closed=%v", state, auditCount, tc.wantClosed)
				}
				wantQuestion := db.QuestionStateOpen
				if j == 1 {
					wantQuestion = db.QuestionStateAnswered
				} else if tc.wantClosed {
					wantQuestion = db.QuestionStateWithdrawn
				}
				if questionState != string(wantQuestion) || j == 1 && answer != "Prior answer" {
					t.Fatalf("question %s state/answer = %s/%s, want %s", questions[j], questionState, answer, wantQuestion)
				}
			}
		})
	}
}
