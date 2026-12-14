package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func seedStuckSystemStall(t *testing.T, e *testCoordEnv, stage, phase string, phaseAt time.Time) string {
	t.Helper()
	id := newID()
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,text,data,stall_since,stall_stage,phase,phase_at)
		VALUES ($1,$2,'work-stall','No open task moved for an hour while work was eligible',
		'{"stallKind":"system","reason":"No open task moved for an hour while work was eligible"}',$3,$4,$5,$6)`,
		id, systemWorkStallCause, phaseAt.Add(-2*time.Hour), stage, phase, phaseAt)
	return id
}

func advanceSeededStall(t *testing.T, e *testCoordEnv, id string, now time.Time) (stage string, question bool) {
	t.Helper()
	var rows []db.OpenWorkStallsRow
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) {
		rows, err = q.db().OpenWorkStalls(q.ctx())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID != id {
			continue
		}
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			return advanceWorkStall(q, now, row, false, true)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(stall_stage,''), question_id IS NOT NULL
		FROM problem WHERE id=$1`, id).Scan(&stage, &question); err != nil {
		t.Fatal(err)
	}
	return stage, question
}

// A diagnosis that ended stuck had no limit: the Problem stayed there with no
// actor. One more stage window later the owner gets the card.
func TestWorkStallStuckDiagnosisReachesOwner(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	fresh := seedStuckSystemStall(t, e, "diagnosis", "stuck", now.Add(-10*time.Minute))
	if stage, card := advanceSeededStall(t, e, fresh, now); stage != "diagnosis" || card {
		t.Fatalf("stuck inside its window: stage=%q card=%v, want diagnosis without a card", stage, card)
	}
	lifecycleSQL(t, e, `UPDATE problem SET phase_at=$2 WHERE id=$1`, fresh, now.Add(-workStallPassWindow-time.Minute))
	if stage, _ := advanceSeededStall(t, e, fresh, now); stage != "owner" {
		t.Fatalf("stuck past its window: stage=%q, want owner", stage)
	}
}

// A diagnosis stage without any bot cannot be admitted: it goes to the owner
// at once instead of waiting out a window nobody works in.
func TestWorkStallDiagnosisWithoutBotGoesToOwner(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	id := seedStuckSystemStall(t, e, "system", "working", now.Add(-time.Hour))
	lifecycleSQL(t, e, `UPDATE problem SET stall_deadline=$2 WHERE id=$1`, id, now.Add(-time.Minute))
	if stage, card := advanceSeededStall(t, e, id, now); stage != "owner" || !card {
		t.Fatalf("system stage expired without a bot: stage=%q card=%v, want an owner card", stage, card)
	}
}

// A stuck diagnosis that predates the coordinator counts from its start.
func TestWorkStallStuckCountsFromDeploy(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now().UTC()
	id := seedStuckSystemStall(t, e, "diagnosis", "stuck", now.Add(-48*time.Hour))
	if stage, _ := advanceSeededStall(t, e, id, now); stage != "diagnosis" {
		t.Fatalf("a deploy moved an old stuck stall at once: stage=%q", stage)
	}
	if stage, _ := advanceSeededStall(t, e, id, coordinatorStart.Add(workStallPassWindow+time.Minute)); stage != "owner" {
		t.Fatalf("one window after the deploy: stage=%q, want owner", stage)
	}
}

// An idle technical PR with no confirmed owner-only blocker stays with duty
// after bounded diagnosis instead of generating an owner card. A confirmed
// owner-only blocker still escalates to the owner.
func TestWorkStallTechnicalDeliveryRouting(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	project := installedRecoveryTestProject(t, e)
	headers := e.ownerHeaders()
	const hal0 = "d2222222-2222-4333-8444-555555555555"
	e.opInto(t, "bot_settings_save", doc{
		"botId": hal0, "projectId": project, "baseRevision": 0,
		"settings": doc{
			"name": "HAL0", "purpose": "fixture", "profileId": "pm",
			"instructions": "fixture", "soul": "fixture",
			"duty": doc{"problems": doc{"system": true}},
		},
	}, headers, &doc{})

	seedIdlePRTask := func(t *testing.T, ownerOnly OwnerOnlyReason) (taskID, problemID string, now time.Time) {
		t.Helper()
		taskID, sid, run := newID(), newID(), newID()
		now = time.Now().UTC()
		lifecycleTask(t, e, taskID, sid, run, "failed")
		lifecycleSQL(t, e, `UPDATE task SET project_id=$2, state='waiting', wait_reason=$3, title='Idle technical PR task' WHERE id=$1`,
			taskID, project, awaitingDeliveryProof)
		lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
		lifecycleSQL(t, e, `UPDATE execution SET project_id=$2, ended_at=$3 WHERE id=$1`, run, project, now.Add(-2*time.Hour))
		deadline := now.Add(-time.Hour)

		branch := "fleet/" + sid
		pr := installedRecoveryTestPR(sid, now.Add(-time.Hour))
		pr.Stage, pr.Delivered = string(contract.DeliveryStagePrOpen), false
		pr.MergedAt, pr.MergeSHA, pr.DeliveredAt = "", "", ""
		pr.HeadSHA = strings.Repeat("a", 40)
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			task, err := taskLoad(q, taskID)
			if err != nil {
				return err
			}
			if err := q.db().TaskRecoveryStart(q.ctx(), db.TaskRecoveryStartParams{
				TaskID: taskID, ProjectID: &project, Deadline: deadline,
			}); err != nil {
				return err
			}
			if err := retainTaskDelivery(q, task, pr); err != nil {
				return err
			}
			return recordWorkStall(q, now, deadline, project, firstString(deref(task.Code), task.Title), workStallEvidence{
				TaskID:          taskID,
				TaskCode:        deref(task.Code),
				ExecutionID:     run,
				RecoveryKind:    recoveryExhaustedStall,
				Kind:            recoveryExhaustedStall,
				OwnerOnlyReason: ownerOnly,
				Reason:          "The 90-minute recovery lease expired without an eligible result. PR pending exact-head review.",
			})
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM problem WHERE cause=$1 AND state='open'`,
			taskRecoveryCause(taskID, recoveryExhaustedStall)).Scan(&problemID); err != nil {
			t.Fatal(err)
		}
		observed := &deliveryRepo{
			projects: []string{project},
			items: []contract.DeliveryItem{{
				Repo: pr.Repo, Number: pr.Number, Branch: &branch,
				Stage: contract.DeliveryStagePrOpen, HeadSha: ptr(pr.HeadSHA),
			}},
			ci: deliveryEvidence{ReadAt: now, OpenListComplete: true, OpenListReadAt: now},
		}
		deliveryMu.Lock()
		previous := deliveryLast
		deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"github:github.com/" + strings.ToLower(pr.Repo): observed}}
		deliveryMu.Unlock()
		t.Cleanup(func() {
			deliveryMu.Lock()
			deliveryLast = previous
			deliveryMu.Unlock()
		})
		return taskID, problemID, now
	}

	t.Run("idle technical PR stays with duty after bounded diagnosis", func(t *testing.T) {
		taskID, problemID, now := seedIdlePRTask(t, ownerOnlyNone)
		if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
			t.Fatal(err)
		}
		var passID string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(stall_pass_id,'') FROM problem WHERE id=$1`, problemID).Scan(&passID); err != nil || passID == "" {
			t.Fatalf("missing system pass execution: %q (%v)", passID, err)
		}
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', observation='confirmed', ended_at=$2 WHERE id=$1`, passID, now.Add(time.Minute))
		if err := auditWorkStalls(e.ctx, e.app, now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		var stage, diagPassID string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(stall_stage,''), coalesce(stall_pass_id,'') FROM problem WHERE id=$1`, problemID).Scan(&stage, &diagPassID); err != nil || stage != "diagnosis" || diagPassID == "" {
			t.Fatalf("expected diagnosis pass, got stage=%q pass=%q (%v)", stage, diagPassID, err)
		}
		// Duty finishes diagnosis without escalating to owner.
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', observation='confirmed', ended_at=$2 WHERE id=$1`, diagPassID, now.Add(3*time.Minute))
		if err := auditWorkStalls(e.ctx, e.app, now.Add(4*time.Minute)); err != nil {
			t.Fatal(err)
		}
		// Advance past the stuck window through the normal stall reconciliation entry point.
		lifecycleSQL(t, e, `UPDATE problem SET phase_at=$2 WHERE id=$1`, problemID, now.Add(-workStallPassWindow-time.Minute))
		if err := auditWorkStalls(e.ctx, e.app, now.Add(5*time.Minute)); err != nil {
			t.Fatal(err)
		}
		var phase, ownerBot, afterPassID string
		var hasQuestion bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(stall_stage,''), phase, coalesce(owner_bot_id,''), coalesce(stall_pass_id,''), question_id IS NOT NULL FROM problem WHERE id=$1`,
			problemID).Scan(&stage, &phase, &ownerBot, &afterPassID, &hasQuestion); err != nil {
			t.Fatal(err)
		}
		if stage != "diagnosis" || phase != "stuck" || ownerBot != hal0 || afterPassID != diagPassID || hasQuestion {
			t.Fatalf("idle technical PR escalated out of duty: stage=%q phase=%q ownerBot=%q pass=%q (want %q) hasQuestion=%v",
				stage, phase, ownerBot, afterPassID, diagPassID, hasQuestion)
		}
		var taskState, taskWait string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, coalesce(wait_reason,'') FROM task WHERE id=$1`, taskID).Scan(&taskState, &taskWait); err != nil {
			t.Fatal(err)
		}
		if taskState != "waiting" || taskWait != awaitingDeliveryProof {
			t.Fatalf("task changed unexpectedly: state=%q wait=%q", taskState, taskWait)
		}
	})

	t.Run("confirmed owner-only blocker still escalates to owner", func(t *testing.T) {
		_, problemID, now := seedIdlePRTask(t, ownerOnlyAccess)
		if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
			t.Fatal(err)
		}
		var stage string
		var hasQuestion bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(stall_stage,''), question_id IS NOT NULL FROM problem WHERE id=$1`,
			problemID).Scan(&stage, &hasQuestion); err != nil {
			t.Fatal(err)
		}
		if stage != "owner" || !hasQuestion {
			t.Fatalf("confirmed owner-only blocker did not escalate: stage=%q hasQuestion=%v", stage, hasQuestion)
		}
	})
}
