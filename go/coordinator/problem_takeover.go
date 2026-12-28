package main

import (
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

func readProblemTakeover(q *Request, p db.Problem) (*contract.ProblemTakeover, error) {
	if p.State != "open" || p.HeldAt == nil || problemMayAct(q, p) != nil {
		return nil, nil
	}
	status, err := q.db().ProblemTakeoverStatus(q.ctx(), p.ID)
	if err != nil || status.Reference == "" {
		return nil, err
	}
	return &contract.ProblemTakeover{Reference: status.Reference, Accepted: status.Accepted}, nil
}

// Check and record under the same Problem lock and transaction as the action.
func checkProblemTakeover(q *Request, p db.Problem, expected *string, returning bool) error {
	if expected == nil {
		return nil
	}
	takeover, err := readProblemTakeover(q, p)
	if err != nil {
		return err
	}
	if takeover == nil || *expected != takeover.Reference {
		return fail(409, "The Problem transfer changed. Read problem_get and problem_history before acting.")
	}
	if takeover.Accepted && !returning {
		return fail(409, "This Problem transfer was already accepted. Read problem_get and problem_history before acting.")
	}
	return nil
}

func recordProblemTakeover(q *Request, p db.Problem, expected *string, action, wait string) error {
	if expected == nil {
		return nil
	}
	hold, _, _ := strings.Cut(*expected, "/")
	value := map[string]string{"hold": hold, "action": action}
	if wait != "" {
		value["wait"] = wait
	}
	return audit(q, "problem:"+problemCode(p.Seq), "takeover", *expected, value, auditExtra{ProjectID: p.ProjectID})
}

func recordProblemTakeoverUpdate(q *Request, before db.Problem, r *contract.ProblemUpdateRequest) error {
	if r.Close != nil {
		return recordProblemTakeover(q, before, r.Takeover, "close", "")
	}
	wait, err := q.db().ProblemTakeoverWait(q.ctx(), before.ID)
	if err != nil {
		return err
	}
	if r.DecisionSettlement != nil {
		return recordProblemTakeover(q, before, r.Takeover, "decision", wait)
	}
	if wait != "" {
		return recordProblemTakeover(q, before, r.Takeover, "wait", wait)
	}
	current, err := q.db().ProblemGet(q.ctx(), before.ID)
	if err != nil {
		return err
	}
	if current.Work != before.Work && current.Work != "" {
		return recordProblemTakeover(q, before, r.Takeover, "work", "")
	}
	return fail(400, "Accept a Problem transfer with an action or a current wait. A note alone does not count.")
}
