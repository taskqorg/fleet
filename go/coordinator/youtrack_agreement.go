package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
	"github.com/jackc/pgx/v5"
)

const youtrackAgreementSource = "youtrack-done-agreement"

type youtrackAgreementVerdict string
type youtrackAgreementReason string

const (
	youtrackAgreementDiscrepancy youtrackAgreementVerdict = "discrepancy"
	youtrackAgreementResolved    youtrackAgreementVerdict = "resolved"
	youtrackAgreementUnknown     youtrackAgreementVerdict = "unknown"

	youtrackDoneUnconfirmed youtrackAgreementReason = "done_unconfirmed"
	youtrackPlanConfirmed   youtrackAgreementReason = "agreement_confirmed"
	youtrackPlanException   youtrackAgreementReason = "approved_exception"
	youtrackIssueReturned   youtrackAgreementReason = "issue_returned"
	youtrackStateUnknown    youtrackAgreementReason = "state_unavailable"
	youtrackOtherClosed     youtrackAgreementReason = "other_closed_state"
	youtrackPlanUnknown     youtrackAgreementReason = "plan_unavailable"
	youtrackPlanReadFailed  youtrackAgreementReason = "read_failed"
)

type youtrackAgreementReplacementV1 struct {
	ItemID      string `json:"itemId"`
	SuccessorID string `json:"successorId"`
}

type youtrackAgreementObservationV1 struct {
	Version          int                              `json:"version"`
	IssueID          string                           `json:"issueId"`
	IssueKey         string                           `json:"issueKey"`
	IssueUpdated     int64                            `json:"issueUpdated"`
	IssueState       string                           `json:"issueState,omitempty"`
	PlanID           string                           `json:"planId,omitempty"`
	AgreementVersion int32                            `json:"agreementVersion,omitempty"`
	PlanRevision     int32                            `json:"planRevision,omitempty"`
	BasisKey         string                           `json:"basisKey,omitempty"`
	Verdict          youtrackAgreementVerdict         `json:"verdict"`
	Reason           youtrackAgreementReason          `json:"reason"`
	DecisionLink     string                           `json:"decisionLink,omitempty"`
	Replacements     []youtrackAgreementReplacementV1 `json:"replacements,omitempty"`
	OpenItems        []string                         `json:"openItems,omitempty"`
	Goal             string                           `json:"goal,omitempty"`
}

// The provider can resolve issues for reasons other than Done. An absent
// State is unknown and does not close a previously observed discrepancy.
func youtrackIssueState(issue youtrackIssue) string {
	for _, field := range issue.Fields {
		if field.Name == "State" {
			return field.Value.Name
		}
	}
	return ""
}

func youtrackReconcileAgreement(q *Request, b db.YoutrackBinding, issue youtrackIssue) (observations []youtrackAgreementObservationV1, err error) {
	base := youtrackAgreementObservationV1{Version: 1, IssueID: issue.ID, IssueKey: issue.Key,
		IssueUpdated: issue.Updated, IssueState: youtrackIssueState(issue), Verdict: youtrackAgreementUnknown}
	defer func() {
		if err != nil {
			base.Reason = youtrackPlanReadFailed
			observations = []youtrackAgreementObservationV1{base}
		}
	}()
	if base.IssueState == "" {
		base.Reason = youtrackStateUnknown
		return []youtrackAgreementObservationV1{base}, nil
	}
	if base.IssueState != "Done" && issue.Resolved != nil {
		base.Reason = youtrackOtherClosed
		return []youtrackAgreementObservationV1{base}, nil
	}
	prefix := youtrackAgreementSource + ":" + b.ID + ":" + issue.ID + ":"
	// Both reconciliation paths already hold the binding bot's lock while
	// checking current agreements and writing Problems.
	held, err := q.db().YoutrackEarlyProblems(q.ctx(), db.YoutrackEarlyProblemsParams{Source: youtrackAgreementSource, Prefix: prefix})
	if err != nil {
		return nil, err
	}
	plans, err := q.db().YoutrackCardPlans(q.ctx(), db.YoutrackCardPlansParams{BindingID: b.ID, IssueID: issue.ID})
	if err != nil {
		return nil, err
	}
	if len(plans) == 0 {
		base.Reason = youtrackPlanUnknown
		return []youtrackAgreementObservationV1{base}, nil
	}
	var gone []string
	for _, row := range plans {
		var plan fplanSnapshot
		if err := json.Unmarshal(row.Snapshot, &plan); err != nil {
			return nil, err
		}
		if err := fplanProjectStatus(q, &plan); err != nil {
			return nil, err
		}
		observation := youtrackAgreementObservation(base, prefix, plan, issue.Resolved)
		observations = append(observations, observation)
		var openCause string
		for _, previous := range held {
			if strings.HasPrefix(previous.Cause, observation.BasisKey+":") {
				openCause = previous.Cause
				if observation.Verdict != youtrackAgreementDiscrepancy {
					gone = append(gone, previous.ID)
				}
			}
		}
		if observation.Verdict != youtrackAgreementDiscrepancy {
			continue
		}
		text := fmt.Sprintf("YouTrack %s is Done. Fleet agreement %s version %d (revision %d) has open items %s. Goal %s. Responsible: %s. MASTER: review the missing evidence or record the applicable decision in the agreement.",
			issue.Key, firstString(deref(row.Code), row.ID), plan.AgreementVersion, plan.Revision,
			firstString(strings.Join(observation.OpenItems, ", "), "none"), observation.Goal, plan.Responsible)
		data := map[string]any{"issue": issue.Key, "taskId": row.ID,
			"agreementVersion": plan.AgreementVersion, "revision": plan.Revision, "responsible": plan.Responsible,
			"agreementReconciliation": observation}
		if openCause != "" {
			if err := q.db().DeliveryProblemRefresh(q.ctx(), db.DeliveryProblemRefreshParams{Cause: openCause, Text: text, Data: jsonBytes(data)}); err != nil {
				return nil, err
			}
			continue
		}
		fingerprint := observation
		fingerprint.IssueUpdated = 0
		legacyCause := observation.BasisKey + ":" + sha256hex(jsonBytes([]any{issue.Resolved, fingerprint}))
		fingerprint.PlanRevision = 0
		cause := observation.BasisKey + ":" + sha256hex(jsonBytes([]any{issue.Resolved, fingerprint}))
		_, err := q.db().ProblemLatestSeqForCause(q.ctx(), cause)
		if errors.Is(err, pgx.ErrNoRows) {
			_, err = q.db().ProblemLatestSeqForCause(q.ctx(), legacyCause)
		}
		if err == nil {
			continue // the same observation already reached MASTER
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		id, err := problemRaiseID(q, youtrackAgreementSource, Problem{
			Cause: cause, Rule: youtrackAgreementSource, ProjectID: b.ProjectID,
			Lifecycle: problemIncident, Severity: contract.ProblemSeverityInfo, Unowned: true,
			Text: text, Data: data,
		})
		if err != nil {
			return nil, err
		}
		if id != "" {
			p, err := q.db().ProblemGet(q.ctx(), id)
			if err != nil {
				return nil, err
			}
			if _, err := handUpProblem(q, p, &contract.ProblemEscalateRequest{Text: "MASTER: reconcile the retained agreement evidence."}, ""); err != nil {
				return nil, err
			}
		}
	}
	return observations, problemsClear(q, gone, "The latest issue and agreement observation supersedes this discrepancy.")
}

func youtrackAgreementObservation(base youtrackAgreementObservationV1, prefix string, plan fplanSnapshot, resolvedAt *int64) youtrackAgreementObservationV1 {
	base.PlanID, base.AgreementVersion, base.PlanRevision = plan.TaskID, plan.AgreementVersion, plan.Revision
	base.BasisKey = prefix + plan.TaskID
	for _, item := range plan.Items {
		switch item.Status {
		case "replaced":
			base.Replacements = append(base.Replacements, youtrackAgreementReplacementV1{ItemID: item.Id, SuccessorID: deref(item.ReplacedBy)})
		case "confirmed":
		default:
			base.OpenItems = append(base.OpenItems, item.Id+" ("+item.Status+")")
		}
	}
	slices.Sort(base.OpenItems)
	base.Goal = "confirmed"
	if !plan.goalConfirmed {
		base.Goal = "unverified"
		if plan.GoalEvidence != nil && plan.GoalEvidence.Outcome == "failed" {
			base.Goal = "failed"
		}
	}
	base.Verdict = youtrackAgreementResolved
	switch {
	case base.IssueState != "Done":
		base.Reason = youtrackIssueReturned
	case plan.Confirmed:
		base.Reason = youtrackPlanConfirmed
	// Alex approved closing FLT-135 with these two gaps in version one.
	// A new criterion or failure needs a new decision.
	case base.IssueKey == "FLT-135" && plan.TaskID == "db6b6f02-88e9-4e0c-a83a-32ec2d585a1b" &&
		resolvedAt != nil && *resolvedAt == 1798569383919 &&
		plan.AgreementVersion == 1 && plan.GoalVersion == 1 && plan.GoalEvidence == nil &&
		slices.Equal(base.OpenItems, []string{"LIFECYCLE (unverified)", "QUALIFY (awaiting_work)"}):
		base.Reason = youtrackPlanException
		base.DecisionLink = "https://youtrack.ufobe.com/issue/FLT-135#focus=Comments-7-5612.0-0"
	default:
		base.Verdict, base.Reason = youtrackAgreementDiscrepancy, youtrackDoneUnconfirmed
	}
	return base
}
