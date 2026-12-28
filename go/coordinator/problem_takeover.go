package main

import (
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

func recordProblemTakeover(q *Request, p db.Problem, expected *string, action string) error {
	if expected == nil {
		return nil
	}
	return audit(q, "problem:"+problemCode(p.Seq), "takeover", *expected, action, auditExtra{ProjectID: p.ProjectID})
}

func problemTakeoverUpdateAction(q *Request, before db.Problem, r *contract.ProblemUpdateRequest) (string, error) {
	switch {
	case r.Close != nil:
		return "close", nil
	case r.DecisionSettlement != nil:
		return "decision", nil
	}
	current, err := q.db().ProblemGet(q.ctx(), before.ID)
	if err != nil {
		return "", err
	}
	waits, err := q.db().ProblemHasActionableWait(q.ctx(), before.ID)
	if err != nil {
		return "", err
	}
	if current.Phase == "watching" || current.Phase == "snoozed" && current.SnoozedUntil != nil {
		return "observation", nil
	}
	if waits {
		return "wait", nil
	}
	if current.Work != before.Work && current.Work != "" {
		return "work", nil
	}
	return "", fail(400, "Accept a Problem transfer with an action or a current wait. A note alone does not count.")
}
