package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/projectpublisher"
)

// The production replan paths (reviewReplanResume) with an answered, applied Narrow decision: a continuation parked
// behind a pending workspace release survives its caller and is fulfilled by promotion; an offline original host makes
// the replan pick the other form, and the decision admits one writer under either (docs/contracts/task-lifecycle.md#run-budget).
func TestReplanAutomaticParksNothing(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, ownerSession, ownerExecution := seedWriterTask(t, e, "Automatic replan", "Keep the exact existing head.")
	hostID := "auto-replan-writer"
	e.registerHost(t, hostID)
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', ended_at=now(), host_id=$2 WHERE id=$1`, ownerExecution, hostID)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason=$2 WHERE id=$1`, taskID, awaitingReviewReplan)
	lifecycleSQL(t, e, `INSERT INTO host_observation(id, last_seen_at, payload) VALUES ($1,now(),'{"capabilities": []}'::jsonb)`, hostID)
	lifecycleSQL(t, e, `INSERT INTO command(id, session_id, execution_id, kind, status, payload)
		VALUES ($1,$2,$3,'teardown','pending','{"payload":{"releaseWorkspace":"true"}}'::jsonb)`, newID(), ownerSession, ownerExecution)
	head := strings.Repeat("a", 40)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		change := reviewConvergenceData{WriterSessionID: ownerSession, PRProvider: "github", PRHost: "github.com",
			PRRepo: projectpublisher.Repo, PRBranch: "fleet/" + ownerSession, PRHead: head, PRNumber: 1929, PRBaseBranch: "main"}
		if err := audit(q, "publishing:"+projectpublisher.Repo, "publish_draft", nil, contract.PublishingHostRecord{
			Provider: change.PRProvider, Host: change.PRHost, Repo: change.PRRepo, Number: change.PRNumber,
			Branch: change.PRBranch, HeadSha: head, BaseBranch: &change.PRBaseBranch, State: "OPEN", SourceExecutionId: &ownerExecution,
		}, auditExtra{ProjectID: task.ProjectID}); err != nil {
			return err
		}
		plan := reviewReplan{TaskID: taskID, Change: change, AppliedAt: ptr(time.Now()), Proposal: &contract.TaskReviewReplanProposal{KeepHead: &head}}
		id, err := problemRaiseID(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet", Text: "Auto", Data: plan})
		if err != nil {
			return err
		}
		problem, err := problemFind(q, id, "")
		if err != nil {
			return err
		}
		q.reviewReplanWake = &kitClaim{Result: replanLiveHead{Binding: replanHeadBindingOf(change), Matches: true}}
		return reviewReplanResume(q, task, problem, &plan)
	}); err != nil {
		t.Fatal(err)
	}
	var queued int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM queued_message WHERE task_id=$1 AND request_id LIKE 'review-replan:%'`, taskID).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("an automatic replan parked a continuation: %d %v", queued, err)
	}
}

func TestReplanNarrowProductionPaths(t *testing.T) {
	for _, tc := range []struct {
		name          string
		hostOnline    bool
		releasePend   bool
		wantLead      string
		wantRunsAfter int
	}{
		{"workspace release pending: nothing persists, the retry admits once", true, true, replanContinueKeptHead, 2},
		{"original host offline: the other form", false, false, replanContinueNarrowed, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			seedFleetReviewProject(t, e)
			taskID, ownerSession, ownerExecution := seedWriterTask(t, e, "Narrow path", "Keep the exact existing head.")
			hostID := "narrow-path-writer"
			e.registerHost(t, hostID)
			lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', ended_at=now(), host_id=$2 WHERE id=$1`, ownerExecution, hostID)
			lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason=$2 WHERE id=$1`, taskID, awaitingReviewReplan)
			if tc.hostOnline {
				lifecycleSQL(t, e, `INSERT INTO host_observation(id, last_seen_at, payload) VALUES ($1,now(),'{"capabilities": []}'::jsonb)`, hostID)
			}
			if tc.releasePend {
				lifecycleSQL(t, e, `INSERT INTO command(id, session_id, execution_id, kind, status, payload)
					VALUES ($1,$2,$3,'teardown','pending','{"payload":{"releaseWorkspace":"true"}}'::jsonb)`, newID(), ownerSession, ownerExecution)
			}
			qid := newID()
			head := strings.Repeat("a", 40)
			var pid string
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				task, err := taskLoad(q, taskID)
				if err != nil {
					return err
				}
				change := reviewConvergenceData{WriterSessionID: ownerSession, PRProvider: "github", PRHost: "github.com",
					PRRepo: projectpublisher.Repo, PRBranch: "fleet/" + ownerSession, PRHead: head, PRNumber: 1929, PRBaseBranch: "main",
					AuthorizedActorEmail: testOwnerEmail}
				if err := audit(q, "publishing:"+projectpublisher.Repo, "publish_draft", nil, contract.PublishingHostRecord{
					Provider: change.PRProvider, Host: change.PRHost, Repo: change.PRRepo, Number: change.PRNumber,
					Branch: change.PRBranch, HeadSha: head, BaseBranch: &change.PRBaseBranch, State: "OPEN", SourceExecutionId: &ownerExecution,
				}, auditExtra{ProjectID: task.ProjectID}); err != nil {
					return err
				}
				plan := reviewReplan{TaskID: taskID, Change: change, AppliedAt: ptr(time.Now()), RestartKey: qid,
					Proposal: &contract.TaskReviewReplanProposal{KeepHead: &head}}
				pid, err = problemRaiseID(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet", Text: "Narrow", Data: plan})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, pid, qid)
			lifecycleSQL(t, e, `INSERT INTO question (id, kind, state, text, project_id, task_id, session_id, options, answer, answered_by, answered_at, data)
				VALUES ($1,'operator_decision','answered','Narrow?','fleet',$2,$3,'[]'::jsonb,$4,$5,now(),$6::jsonb)`,
				qid, taskID, ownerSession, reviewReplanNarrow, testOwnerEmail, `{"reviewConvergence":{"replanProblemId":"`+pid+`"}}`)
			matches := true
			resume := func() {
				t.Helper()
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					task, err := taskLoad(q, taskID)
					if err != nil {
						return err
					}
					p, plan, err := reviewReplanLoad(q, taskID)
					if err != nil {
						return err
					}
					claim := &kitClaim{Result: replanLiveHead{Binding: replanHeadBindingOf(plan.Change), Matches: matches}}
					q.reviewReplanWake = claim
					return reviewReplanResume(q, task, p, &plan)
				}); err != nil {
					t.Fatal(err)
				}
			}
			stored := func() (done bool) {
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((data->>'finished')::bool,false) FROM problem WHERE id=$1`, pid).Scan(&done); err != nil {
					t.Fatal(err)
				}
				return
			}
			count := func(where string) (n int) {
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM `+where, taskID).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return
			}
			resume()
			if tc.releasePend {
				// The writer's workspace is still releasing: no continuation is left queued (nothing a promotion could
				// admit against a stale head) and the replan stays open for its retry.
				if stored() || count(`queued_message WHERE task_id=$1 AND request_id LIKE 'review-replan:%'`) != 0 {
					t.Fatalf("a refused continuation persisted: finished=%v", stored())
				}
				lifecycleSQL(t, e, `DELETE FROM command WHERE session_id=$1 AND kind='teardown'`, ownerSession)
				resume()
			}
			if !stored() {
				t.Fatalf("decision not fulfilled")
			}
			if tc.releasePend {
				if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
					_, plan, err := reviewReplanLoad(q, taskID)
					if err == nil && !plan.Change.PRRetained {
						t.Errorf("the finished Problem lost the branch continuation's binding")
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if n := count(`execution WHERE task_id=$1 AND kind='agent_run'`); n != tc.wantRunsAfter {
				t.Fatalf("runs = %d, want %d", n, tc.wantRunsAfter)
			}
			if n := count(`execution WHERE task_id=$1 AND kind='agent_run' AND data::text LIKE '%` + tc.wantLead[44:60] + `%'`); n != 1 {
				t.Fatalf("the replan did not admit its form (%q): %d", tc.wantLead[44:60], n)
			}
			resume()
			if n := count(`execution WHERE task_id=$1 AND kind='agent_run'`); n != tc.wantRunsAfter {
				t.Fatalf("a second resume started another writer: %d", n)
			}
		})
	}
}
