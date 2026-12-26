package main

import (
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

type problemLifecycle string

const (
	problemCondition       problemLifecycle = "condition"
	problemIncident        problemLifecycle = "incident"
	problemWorkflowBlocker problemLifecycle = "workflow_blocker"

	deliveryVerificationDefect = "delivery-verification"
	deliveryGapSource          = "delivery-verification-gap"
)

type problemTarget struct {
	Kind   string
	ID     string
	Defect string
}

func (p Problem) asCondition() Problem {
	p.Lifecycle = problemCondition
	return p
}

func (p Problem) withLifecycle(source string, data []byte) Problem {
	if p.Lifecycle == "" {
		p.Lifecycle = problemIncident
	}
	if p.Target.ID != "" {
		return p
	}
	p.Target = problemTarget{Kind: "signal", ID: p.Cause, Defect: p.Cause}
	switch source {
	case "":
		if host, ok := strings.CutPrefix(p.Cause, "route:"); ok {
			if host, ok = strings.CutSuffix(host, ":down"); ok && host != "" {
				p.Lifecycle = problemCondition
				p.Target = problemTarget{Kind: "host", ID: host, Defect: "route-down"}
			}
		}
	case "task-recovery", "work-stall", deliveryGapSource, publishingBlockerSource:
		p.Lifecycle = problemWorkflowBlocker
		task := jsonPathString(data, "taskId")
		if source == publishingBlockerSource {
			if jsonPathString(data, "delivery.reason") == contract.ForgePermissionDenied {
				p.Target.Kind = "repository"
				return p
			}
			task = jsonPathString(data, "delivery.taskId")
		}
		if task != "" {
			p.Target.Kind, p.Target.ID = "task", task
			if kind, ok := strings.CutPrefix(p.Cause, taskRecoveryCause(task, "")); ok {
				p.Target.Defect = kind
			}
		} else if session := jsonPathString(data, "sessionId"); session != "" {
			p.Target.Kind, p.Target.ID = "session", session
		}
		if source == deliveryGapSource || p.Target.Defect == "delivery" || p.Target.Defect == deliveryProofStall {
			p.Target.Defect = deliveryVerificationDefect
		}
	case routeProblemSrc:
		if host := jsonPathString(data, "hostId"); host != "" {
			p.Target.Kind, p.Target.ID = "host", host
		}
	}
	if issue := jsonPathString(data, "issueId"); issue != "" && strings.HasPrefix(p.Cause, bugsinkCause) {
		p.Target.Kind, p.Target.ID = "bugsink_issue", issue
	}
	return p
}

func deliveryGapHasWork(q *Request, p db.Problem) (bool, error) {
	if strings.TrimSpace(p.Work) != "" {
		return true, nil
	}
	if p.QuestionID == nil {
		return false, nil
	}
	return q.db().ProblemQuestionOpen(q.ctx(), *p.QuestionID)
}

func retireDeliveryGapBlockers(q *Request, taskID string) error {
	rows, err := q.db().OpenDeliveryVerificationBlockers(q.ctx(), taskID)
	if err != nil {
		return err
	}
	var ids []string
	for _, row := range rows {
		if row.Source != deliveryGapSource {
			continue
		}
		busy, err := deliveryGapHasWork(q, row)
		if err != nil {
			return err
		}
		if busy {
			continue
		}
		ids = append(ids, row.ID)
	}
	return problemsClear(q, ids, "Task recovery now tracks the delivery verification blocker.")
}

func taskDeliveryRecoveryBlocker(rows []db.Problem) (db.Problem, bool) {
	for _, row := range rows {
		if row.Source == "task-recovery" {
			return row, true
		}
	}
	return db.Problem{}, false
}
