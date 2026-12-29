package main

import (
	"encoding/json"
	"fmt"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Read a page of observations in the same snapshot as the corresponding Problem rows.
func problemResponsibilities(q *Request, ids []string) (map[string]db.ProblemResponsibilityRowsRow, error) {
	out := make(map[string]db.ProblemResponsibilityRowsRow, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	err := requestPhase(q, "problems.responsibility", func(q *Request) error {
		excludeDecisions := delegatedProblemDecisionRead(q)
		rows, err := q.db().ProblemResponsibilityRows(q.ctx(), db.ProblemResponsibilityRowsParams{
			Ids: ids, ExcludeProblemDecisions: excludeDecisions, OutsideProject: outsideQuestionProject(q),
			ScopeWork: !problemUnscoped(q) || excludeDecisions,
		})
		for _, row := range rows {
			out[row.ID] = row
		}
		return err
	})
	return out, err
}

func problemUnscoped(q *Request) bool {
	if !fullAccess(q.person) {
		return false
	}
	scope := requestDatabaseScope(q)
	return scope == nil || scope.ProjectIDs == "*"
}

func applyProblemResponsibility(q *Request, p db.Problem, evidence db.ProblemResponsibilityRowsRow, row *contract.ProblemRow) error {
	if evidence.ID == "" {
		return fmt.Errorf("missing responsibility snapshot for %s", row.Code)
	}
	if !evidence.VisibleWork {
		row.Work = ""
	}
	if !evidence.VisibleQuestion {
		row.QuestionId = nil
	}
	if p.State != "open" {
		return nil
	}
	var exits []contract.ProblemWaitExit
	if err := json.Unmarshal(evidence.Subjects, &exits); err != nil {
		return err
	}
	hiddenWait := evidence.VisibleWaits != deref(row.WaitsFor)
	row.WaitsFor = optStr(evidence.VisibleWaits)
	if hiddenWait {
		// Work can contain the same inaccessible reference as the legacy wait label.
		row.Work = ""
		exits = append(exits, contract.ProblemWaitExit{Kind: "unknown"})
	}
	view := &contract.ProblemResponsibility{
		Next:            "unknown",
		Activity:        firstString(evidence.Activity, "idle"),
		CoordinatorHold: p.HeldAt != nil,
		WakePending:     p.HeldAt == nil && p.WakeReason != nil && p.OwnerBotID != nil,
		CanUpdate:       problemMayAct(q, p) == nil,
		Exits:           exits,
	}
	row.Responsibility = view
	if view.CoordinatorHold {
		view.RecordedAction = ptr("held")
		view.ActionAt = formatTimePtr(p.HeldAt)
		if problemTaken(p) == nil {
			view.RecordedAction = ptr("handed_up")
		} else if row.Held != nil {
			view.ActionAt = &row.Held.Since
		}
		view.Exits = append(view.Exits, contract.ProblemWaitExit{Kind: "give_back"})
	} else {
		view.RunId = optStr(evidence.RunID)
		if p.GivenTo != nil {
			view.RecordedAction = ptr("delivered")
		}
	}
	// A hold removes the delivery's authority over this Problem, even if its turn still runs.
	if view.CoordinatorHold && view.Activity != "unknown" {
		view.Activity = "idle"
	}
	if view.Activity == "idle" && (hiddenWait || evidence.Unconfirmed) ||
		(view.Activity == "idle" || view.Activity == "waiting_to_start") && evidence.Holder == "run" && !view.CoordinatorHold {
		view.Activity = "unknown"
	}
	switch p.Phase {
	case "watching":
		deadline := p.PhaseAt.Add(problemWatchTerm())
		view.Exits = append(view.Exits, contract.ProblemWaitExit{Kind: "watch", Deadline: formatTimePtr(&deadline)})
		if !time.Now().Before(deadline) && view.Activity == "idle" {
			view.Activity = "unknown"
		}
	case "snoozed":
		view.Exits = append(view.Exits, contract.ProblemWaitExit{Kind: "snooze", Deadline: formatTimePtr(p.SnoozedUntil)})
	}
	if problemClearing(p) {
		closes := p.SeenAt.Add(problemQuiet)
		view.Exits = append(view.Exits, contract.ProblemWaitExit{Kind: "watch", Deadline: formatTimePtr(&closes)})
	}
	view.Next = problemNextActor(p, evidence.Holder, hiddenWait, *view)
	return nil
}

func problemNextActor(p db.Problem, holder string, hiddenWait bool, view contract.ProblemResponsibility) string {
	if !view.CoordinatorHold && (view.Activity == "running" || view.Activity == "waiting" || view.Activity == "preparing") {
		return "run"
	}
	if hiddenWait {
		return "unknown"
	}
	questionActor := ""
	hasDependency := false
	for _, exit := range view.Exits {
		switch exit.Kind {
		case "owner_question", "question":
			actor := "question_recipient"
			if exit.Kind == "owner_question" {
				actor = "owner"
			}
			if questionActor != "" && questionActor != actor {
				questionActor = "dependency"
			} else {
				questionActor = actor
			}
		case "task", "run":
			hasDependency = true
		}
	}
	switch {
	case questionActor != "":
		return questionActor
	case p.Phase == "watching" || p.Phase == "snoozed" && p.SnoozedUntil != nil || problemClearing(p):
		return "observation"
	case view.CoordinatorHold || holder == "coordinator":
		return "coordinator"
	case hasDependency:
		return "dependency"
	case holder == "bot" && view.WakePending:
		return "duty"
	default:
		return "unknown"
	}
}
