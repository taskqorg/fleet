package main

import (
	"encoding/json"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

// readRefusedDeliveryCheck runs after the ordinary read, under the director's original project scope.
func readRefusedDeliveryCheck(q *Request, task db.Task, key string) (*contract.TaskRefusedDeliveryCheck, error) {
	project := deref(task.ProjectID)
	reports, err := q.db().TaskRefusedDeliveryCheckReports(q.ctx(), db.TaskRefusedDeliveryCheckReportsParams{
		TaskID: task.ID, ProjectID: project, Director: q.person.Email, CheckKey: key,
	})
	if err != nil {
		return nil, err
	}
	var original contract.WorkerReport
	var executionID string
	for _, row := range reports {
		if !executionEnds(string(row.State)) {
			continue
		}
		var report contract.WorkerReport
		if err := json.Unmarshal(row.Report, &report); err != nil {
			return nil, err
		}
		gap := deliveryWorkReportGap(task, deref(report.Summary))
		if report.Outcome != "failed" || !slices.Contains(strings.Split(gap, ", "), "project-browser") {
			continue
		}
		if report.At <= 0 {
			return nil, nil // a matching report without a recorded time could be the original
		}
		if original.At == 0 || report.At < original.At {
			original, executionID = report, row.ID
		} else if report.At == original.At {
			executionID = ""
		}
	}
	if executionID == "" {
		return nil, nil
	}
	expected := historicalRefusedCheckSignature(deref(original.Summary))
	rows, err := q.db().TaskRefusedDeliveryCheckBreakers(q.ctx(), db.TaskRefusedDeliveryCheckBreakersParams{
		TaskID: task.ID, ProjectID: project, CheckKey: key, ExecutionID: executionID, ExpectedSignature: expected,
	})
	if err != nil {
		return nil, err
	}
	out := &contract.TaskRefusedDeliveryCheck{ExecutionId: executionID, SignatureMatch: "unverifiable"}
	switch len(rows) {
	case 0:
		out.State = "missing"
	case 1:
		out.State = "open"
		if rows[0].Consumed {
			out.State = "consumed"
		}
		if expected != "" {
			out.SignatureMatch = "mismatch"
			if rows[0].SignatureMatches {
				out.SignatureMatch = "matches"
			}
		}
	default:
		out.State = "ambiguous"
	}
	return out, nil
}

func historicalRefusedCheckSignature(summary string) string {
	platform, capability := deliveryDeclaredCheckConstraints(summary)
	if tool, ok := strings.CutPrefix(capability, "tool:"); platform != "" && ok && tool != "" {
		// In a mixed gap the legacy writer had no role or picture override. A declared
		// tool signs identically with and without a historical host mismatch.
		return deliveryCheckSignature(platform, contract.ToolCapability(tool))
	}
	return ""
}
