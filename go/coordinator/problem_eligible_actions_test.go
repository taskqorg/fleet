package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// seedProblemsDutyRun gives the fixture one bot with the system Problems duty and a running pass of it.
func seedProblemsDutyRun(t *testing.T, e *testCoordEnv, bot, run, project string) {
	t.Helper()
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ($1,$2,$3,1)`, bot, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
		VALUES ($1,1,'Duty','Problems','pm','','','','UTC',true,'{"problems":{"system":true}}')`, bot)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,bot_id,directed_by)
		VALUES ($1,'agent_run','running','confirmed',$2,$3)`, run, bot, testOwnerEmail)
}

// problemOpAs runs a Problem operation as the given agent of the Fleet owner ("" is the signed-in owner).
func problemOpAs(e *testCoordEnv, agent, op string, body doc) (any, error) {
	var out any
	err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		q.person = &Person{Email: testOwnerEmail, Owner: true}
		q.agent = agent
		var err error
		out, err = e.app.runOp(q, op, jsonBytes(body), nil)
		return err
	})
	return out, err
}

// ownerBotEligible reads problem_get as a run of the Problem's owner bot and answers the actions listed as
// eligible to it.
func ownerBotEligible(t *testing.T, e *testCoordEnv, problemID, run string, supersede doc) []string {
	t.Helper()
	var owner *string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.owner_bot_id FROM problem p JOIN execution e ON e.bot_id=p.owner_bot_id
		WHERE p.id=$1 AND e.id=$2`, problemID, run).Scan(&owner); err != nil || owner == nil {
		t.Fatalf("run %s is not a run of the owner bot of Problem %s (%v)", run, problemID, err)
	}
	get := doc{"id": problemID}
	for k, v := range supersede {
		get[k] = v
	}
	res, err := problemOpAs(e, "execution:"+run, "problem_get", get)
	if err != nil {
		t.Fatalf("problem_get as the owner bot: %v", err)
	}
	detail := res.(contract.ProblemGetReply)
	if detail.Recovery == nil {
		t.Fatalf("problem_get as the owner bot lists no recovery for a %s Problem", detail.Problem.Source)
	}
	return recoveryActionsEligible(detail.Recovery.Actions)
}

// applyEligibleAsOwnerBot is the owner rule of 2026-12-13: an action problem_get lists as eligible to the
// Problem's owner bot is one that bot can apply. It reads eligibility as the bot's run and applies action when it
// is listed as eligible; a refusal fails the test. An applied action changes the fixture, so each action takes a
// fresh Problem. It answers whether the action was listed.
func applyEligibleAsOwnerBot(t *testing.T, e *testCoordEnv, problemID, run, action string, supersede doc) bool {
	t.Helper()
	if !slices.Contains(ownerBotEligible(t, e, problemID, run, supersede), action) {
		return false
	}
	req := doc{"id": problemID, "action": action, "reason": "Listed as eligible to the owner bot"}
	if action == "supersede" {
		for k, v := range supersede {
			req[k] = v
		}
	}
	if _, err := problemOpAs(e, "execution:"+run, "problem_recover", req); err != nil {
		t.Errorf("problem_get lists %s as eligible to the owner bot, and problem_recover refused it: %v", action, err)
	}
	return true
}

// seedReplanAwaitingRestart: a review replan whose run ended, confirmed, without a proposal. Fleet gives the
// Problem to the Problems duty with the Restart replan control.
func seedReplanAwaitingRestart(t *testing.T, e *testCoordEnv, bot, run string) (taskID, problemID string) {
	t.Helper()
	seedFleetReviewProject(t, e)
	seedReplanStore(t, e)
	seedProblemsDutyRun(t, e, bot, run, fleetReviewProject)
	taskID, plan := admitReplanForDeadline(t, e)
	lifecycleSQL(t, e, `UPDATE execution SET state='failed', observation='confirmed', ended_at=now() WHERE id=$1`, plan.ExecutionID)
	if got := replanDeadlineStep(t, e, taskID, time.Now().UTC()); got != "review replan awaits restart" {
		t.Fatalf("step after the replan ended without a proposal = %q", got)
	}
	var owner *string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, owner_bot_id FROM problem WHERE cause=$1 AND state='open'`,
		reviewReplanCause(taskID)).Scan(&problemID, &owner); err != nil || deref(owner) != bot {
		t.Fatalf("replan Problem owner = %q (%v), want the Problems duty %s", deref(owner), err, bot)
	}
	return taskID, problemID
}

func TestOwnerBotAppliesEligibleReplanRestart(t *testing.T) {
	e := openTestCoordinator(t, false)
	const bot, run = "replan-restart-duty", "replan-restart-duty-run"
	_, problemID := seedReplanAwaitingRestart(t, e, bot, run)
	if !applyEligibleAsOwnerBot(t, e, problemID, run, restartReviewReplan, nil) {
		t.Fatalf("%s is not listed as eligible to the owner bot", restartReviewReplan)
	}
}

// P-2654: Restart replan answered 403 to the owner's own local agent and to the system Problems duty when the
// row had no owner bot. Assigned duty, the system duty and a project operator apply it; another bot does not.
func TestReplanRestartCallers(t *testing.T) {
	e := openTestCoordinator(t, false)
	const bot, run = "replan-callers-duty", "replan-callers-duty-run"
	_, problemID := seedReplanAwaitingRestart(t, e, bot, run)
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ('replan-callers-worker',$1,$2,1)`, fleetReviewProject, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
		VALUES ('replan-callers-worker',1,'Worker','Other work','pm','','','','UTC',true,'{}')`)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,bot_id,directed_by)
		VALUES ('replan-callers-worker-run','agent_run','running','confirmed','replan-callers-worker',$1)`, testOwnerEmail)
	restart := doc{"id": problemID, "action": restartReviewReplan, "reason": "The replan ended without a proposal"}
	// An applied restart changes the row; each caller meets the same offer.
	var offered string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT to_jsonb(p)::text FROM problem p WHERE id=$1`, problemID).Scan(&offered); err != nil {
		t.Fatal(err)
	}
	offer := func() {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE problem p SET data=r.data, phase=r.phase, text=r.text, note=r.note, owner_bot_id=r.owner_bot_id
			FROM jsonb_populate_record(NULL::problem, $2::jsonb) r WHERE p.id=$1`, problemID, offered)
	}
	listed := func(agent string) string {
		t.Helper()
		res, err := problemOpAs(e, agent, "problem_get", doc{"id": problemID})
		if err != nil {
			t.Fatalf("problem_get as %q: %v", agent, err)
		}
		recovery := res.(contract.ProblemGetReply).Recovery
		if recovery == nil || len(recovery.Actions) != 1 || recovery.Actions[0].Action != restartReviewReplan {
			t.Fatalf("recovery listed to %q = %+v", agent, recovery)
		}
		return recovery.Actions[0].Status
	}
	for _, tc := range []struct{ name, agent string }{
		{"the owner's local agent", "agent-connection:replan-callers"},
		{"the signed-in owner", ""},
		{"the assigned duty bot", "execution:" + run},
	} {
		if got := listed(tc.agent); got != "eligible" {
			t.Errorf("Restart replan listed to %s = %s, want eligible", tc.name, got)
		}
		if _, err := problemOpAs(e, tc.agent, "problem_recover", restart); err != nil {
			t.Errorf("Restart replan by %s: %v", tc.name, err)
		}
		offer()
	}
	var refusal *HTTPError
	if got := listed("execution:replan-callers-worker-run"); got != "blocked" {
		t.Errorf("Restart replan listed to another bot = %s, want blocked", got)
	}
	if _, err := problemOpAs(e, "execution:replan-callers-worker-run", "problem_recover", restart); !errors.As(err, &refusal) || refusal.Code != 403 {
		t.Errorf("Restart replan by another bot = %v, want 403", err)
	}
	// The row lost its owner bot: the system Problems duty still applies what is listed to it.
	lifecycleSQL(t, e, `UPDATE problem SET owner_bot_id=NULL WHERE id=$1`, problemID)
	if got := listed("execution:" + run); got != "eligible" {
		t.Errorf("Restart replan listed to the system duty on an unowned row = %s, want eligible", got)
	}
	if _, err := problemOpAs(e, "execution:"+run, "problem_recover", restart); err != nil {
		t.Errorf("Restart replan by the system duty on an unowned row: %v", err)
	}
	offer()
	// No restart on offer: the duty reads a state refusal that names the route, not an authority refusal.
	lifecycleSQL(t, e, `UPDATE problem SET data=data-'restartState' WHERE id=$1`, problemID)
	if _, err := problemOpAs(e, "execution:"+run, "problem_recover", restart); !errors.As(err, &refusal) || refusal.Code != 409 {
		t.Errorf("Restart replan with none on offer = %v, want 409", err)
	}
	retry := doc{"id": problemID, "action": "retry", "reason": "Unblock the task"}
	if _, err := problemOpAs(e, "execution:"+run, "problem_recover", retry); !errors.As(err, &refusal) || refusal.Code != 409 ||
		!strings.Contains(refusal.Msg, "Restart replan control or an owner decision") {
		t.Errorf("retry on a review replan Problem = %v, want a 409 naming its route", err)
	}
}
