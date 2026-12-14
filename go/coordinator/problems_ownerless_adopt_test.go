package main

import (
	"testing"
	"time"

	"fleet/coordinator/db"
)

// Owner decision 2026-12-13 (A): a watchdog pass gives ownerless Problems to a permitted duty bot,
// a person-only stage keeps its owner without waking it, and duty health does not count that wait.
func TestProblemsAdoptOwnerlessAndHumanWait(t *testing.T) {
	e := openTestCoordinator(t, false)
	const hal0 = "invented-hal0"
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ($1,'hello-world',$2,1)`, hal0, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,duty)
		VALUES ($1,1,$1,'Duty','pm','','','{"problems":{"system":true}}')`, hal0)
	replan, direct, waiting := newID(), newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO problem (id,cause,source,text,data) VALUES ($1,'review-nonconvergent:t1','review-convergence','Invented replan','{}')`, replan)
	lifecycleSQL(t, e, `INSERT INTO problem (id,cause,source,text,data) VALUES ($1,'problem:invented:direct','direct','Invented direct','{}')`, direct)
	lifecycleSQL(t, e, `INSERT INTO problem (id,cause,source,text,data,owner_bot_id,stall_stage,phase,opened_at)
		VALUES ($1,'problem:invented:wait','work-stall','Invented person wait','{}',$2,'owner','new',now()-interval '3 hours')`, waiting, hal0)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, problemsAdoptOwnerless); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{replan, direct} {
		var owner *string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT owner_bot_id FROM problem WHERE id=$1`, id).Scan(&owner); err != nil {
			t.Fatal(err)
		}
		if deref(owner) != hal0 {
			t.Fatalf("problem %s owner %q, want %q", id, deref(owner), hal0)
		}
	}
	var batch []string
	var health bool
	err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		rows, err := q.db().ProblemDutyHealth(q.ctx())
		for _, r := range rows {
			if r.ID == hal0 && r.OldestNew.Valid {
				// The replan and direct rows are new now; the 3-hour person wait must not be the oldest.
				if r.OldestNew.Time.Before(time.Now().Add(-2 * time.Hour)) {
					health = true
				}
			}
		}
		if err != nil {
			return err
		}
		ids, err := q.db().ProblemsLockWakeBatch(q.ctx(), db.ProblemsLockWakeBatchParams{Bot: hal0, BatchAt: tstz(time.Now())})
		for _, r := range ids {
			batch = append(batch, r.ID)
		}
		return err
	})
	for _, id := range batch {
		if id == replan {
			t.Fatalf("wake batch holds %s while the replan reducer works alone", id)
		}
	}
	if err != nil || health {
		t.Fatalf("duty health counted a person wait: %v %v", health, err)
	}
}
