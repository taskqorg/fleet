package main

import (
	"regexp"
	"strings"

	"fleet/coordinator/db"
)

// experimentVerdictMissing: the parts an experiment task's hand-in lacks (specq engineering/task-planning.md#experiment-tasks).
// The one owner of this decision; worker_done calls it for a task whose completionRequirements.experiment is true.
func experimentVerdictMissing(summary string) []string {
	// A field's value stays on its own line: a blank field never takes the next line.
	field := func(label string) (string, bool) {
		m := regexp.MustCompile(`(?im)^[ \t*_>#-]*` + label + `[ \t*_]*:[ \t*_]*(.*)$`).FindStringSubmatch(summary)
		if m == nil {
			return "", false
		}
		return strings.TrimSpace(m[1]), true
	}
	line := func(label string) string { v, _ := field(label); return v }
	var missing []string
	verdict := strings.ToLower(line("Verdict"))
	word, _, _ := strings.Cut(verdict, " ")
	word = strings.Trim(word, ".,;:—-*_`")
	switch word {
	case "confirmed", "refuted", "inconclusive":
		if strings.Trim(strings.TrimPrefix(verdict, word), " \t.,;:—-*_`") == "" {
			missing = append(missing, "evidence against the decision rule on the Verdict line")
		}
		if word == "inconclusive" && line("Missing evidence") == "" {
			missing = append(missing, "Missing evidence: line (what is missing and how to get it)")
		}
	default:
		missing = append(missing, "Verdict: confirmed, refuted or inconclusive, with evidence against the decision rule")
	}
	if line("Recommendation") == "" {
		missing = append(missing, "Recommendation: line")
	}
	if _, ok := field("Next tasks"); !ok { // present and empty is an empty list
		missing = append(missing, "Next tasks: line (none is allowed)")
	}
	return missing
}

// experimentAcceptanceRefusal: acceptance and completion of an experiment task need the verdict on the latest work report.
func experimentAcceptanceRefusal(q *Request, taskID string) error {
	t, err := taskLoad(q, taskID)
	if err != nil {
		return err
	}
	if req, _ := taskAcceptancePolicy(t); !req.Experiment {
		return nil
	}
	var summary string
	if latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &taskID}); err == nil {
		if e, err := getExecution(q, latest.ID); err == nil && e.Report != nil && e.Report.Outcome == "succeeded" {
			summary = deref(e.Report.Summary)
		}
	}
	if missing := experimentVerdictMissing(summary); len(missing) > 0 {
		return fail(409, "This is an experiment task: no verdict, no close. The latest work report lacks: "+strings.Join(missing, "; ")+".")
	}
	return nil
}
