package main

import (
	"testing"
	"time"
)

// Owner decision, 2026-12-13: every open Problem has an owner; an ownerless one goes to HAL0, except the
// watchdog, breaker and reader-watch Problems.
func TestAdoptOwnerlessProblems(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO bot (id, project_id, director, revision) VALUES ('hal0-owner', 'fleet', $1, 1)`, testOwnerEmail)
	exec(`INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you, duty)
	 VALUES ('hal0-owner', 1, 'HAL0', 'Ops', 'hal0', '', '', '', 'UTC', true, '{"problems":{"system":true}}')`)
	now := time.Now().UTC()
	stalled := seedUnownedProblem(t, e, "task-recovery", "fleet", `{}`, now.Add(-3*time.Hour))
	exec(`UPDATE problem SET stall_stage='owner', phase='escalated' WHERE id=$1`, stalled)
	replan := seedUnownedProblem(t, e, "review-convergence", "fleet", `{}`, now.Add(-2*time.Hour))
	exec(`UPDATE problem SET cause='review-nonconvergent:x' WHERE id=$1`, replan)
	plain := seedUnownedProblem(t, e, "rules", "fleet", `{}`, now.Add(-time.Minute))
	answered := seedUnownedProblem(t, e, "rules", "fleet", `{}`, now.Add(-time.Minute))
	exec(`INSERT INTO question (id, kind, project_id, text, state, answer, asked_at) VALUES ('q-owners-answered', 'operator_decision', 'fleet', 'Done?', 'answered', 'yes', now())`)
	exec(`UPDATE problem SET question_id='q-owners-answered', wake_reason=NULL WHERE id=$1`, answered)
	exempt := map[string]string{}
	for _, s := range []string{"reader-watch", "watchdog", "breaker"} {
		exempt[s] = seedUnownedProblem(t, e, s, "fleet", `{}`, now.Add(-2*time.Hour))
	}
	if err := e.app.store.Write(e.ctx, nil, []string{"problems:watch"}, adoptOwnerlessProblems); err != nil {
		t.Fatal(err)
	}
	owner := func(id string) *string {
		var o *string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT owner_bot_id FROM problem WHERE id=$1`, id).Scan(&o); err != nil {
			t.Fatal(err)
		}
		return o
	}
	for _, id := range []string{stalled, replan, plain} {
		if o := owner(id); o == nil || *o != "hal0-owner" {
			t.Fatalf("problem %s owner = %v, want hal0-owner", id, o)
		}
	}
	for s, id := range exempt {
		if o := owner(id); o != nil && *o != "" {
			t.Fatalf("%s Problem was routed to %v", s, *o)
		}
	}
	var wake *string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT wake_reason FROM problem WHERE id=$1`, answered).Scan(&wake); err != nil || deref(wake) != "changed" {
		t.Fatalf("a recorded answer wakes the new owner: %v %v", deref(wake), err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT wake_reason FROM problem WHERE id=$1`, replan).Scan(&wake); err != nil || wake != nil {
		t.Fatalf("a replan without a restart is adopted but not woken: %v %v", deref(wake), err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT wake_reason FROM problem WHERE id=$1`, stalled).Scan(&wake); err != nil || wake != nil {
		t.Fatalf("a stall at the owner stage is not woken: %v %v", deref(wake), err)
	}
}
