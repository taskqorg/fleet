package main

import (
	"testing"
	"time"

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
