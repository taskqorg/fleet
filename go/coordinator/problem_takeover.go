package main

import (
	"regexp"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

func readProblemTakeover(q *Request, p db.Problem) (*contract.ProblemTakeover, error) {
	if p.State != "open" || p.HeldAt == nil || problemMayAct(q, p) != nil {
		return nil, nil
	}
	if bot, _ := problemCaller(q); bot != "" {
		return nil, nil // a bot that goes on with its hand-up takes nothing over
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
	refusal := "This Problem transfer was already accepted."
	if takeover == nil || *expected != takeover.Reference {
		refusal = "The Problem transfer changed."
	} else if !takeover.Accepted || returning {
		return nil
	}
	if hold := problemHold(q, p, map[string]db.ProblemOwnerInfoRow{}); hold != nil {
		refusal += " " + hold.Reason
	}
	return fail(409, refusal+" Read problem_get and problem_history before acting.")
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

// What problem_wait_subjects reads from work: a task, a question or a run.
var problemWaitRef = regexp.MustCompile(`(?i)\b(?:[TQ]-[A-Z0-9]+-[0-9]+|[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12})\b`)

// namedWaits returns the references of a work that holds nothing else: it names what the Problem waits for and says
// nothing that was done. Any other text is a described action and returns nil.
func namedWaits(work string) []string {
	if strings.Trim(problemWaitRef.ReplaceAllString(work, ""), " \t\r\n,;+·.") != "" {
		return nil
	}
	return problemWaitRef.FindAllString(work, -1)
}

func recordProblemTakeoverUpdate(q *Request, before db.Problem, r *contract.ProblemUpdateRequest) error {
	if r.Close != nil {
		return recordProblemTakeover(q, before, r.Takeover, "close", "")
	}
	current, err := q.db().ProblemGet(q.ctx(), before.ID)
	if err != nil {
		return err
	}
	// A watch or a dated snooze is a wait of its own, so its work may name a finished fix.
	var refs []string
	if r.DecisionSettlement == nil && r.Work != nil && current.Phase != "watching" &&
		(current.Phase != "snoozed" || current.SnoozedUntil == nil) {
		refs = namedWaits(*r.Work)
	}
	// The dependency may have ended after the caller read the transfer, whose reference could not see it yet.
	wait, err := unscoped(q, func() (string, error) {
		return q.db().ProblemTakeoverWait(q.ctx(), db.ProblemTakeoverWaitParams{ID: before.ID, Refs: refs})
	})
	if err != nil {
		return err
	}
	if r.DecisionSettlement != nil {
		return recordProblemTakeover(q, before, r.Takeover, "decision", wait)
	}
	if wait != "" {
		return recordProblemTakeover(q, before, r.Takeover, "wait", wait)
	}
	if len(refs) > 0 {
		return fail(409, "Work names something that the Problem does not wait for now: "+strings.Join(refs, ", ")+
			". The transfer stays open. Read problem_get and problem_history, then act or name a current wait.")
	}
	if current.Work != before.Work && current.Work != "" {
		return recordProblemTakeover(q, before, r.Takeover, "work", "")
	}
	return fail(400, "Accept a Problem transfer with an action or a current wait. A note alone does not count.")
}
