package main

import (
	"slices"
	"testing"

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
