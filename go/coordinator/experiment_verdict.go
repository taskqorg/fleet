package main

import (
	"regexp"
	"strings"

	"fleet/coordinator/db"
)

var (
	contentWord     = regexp.MustCompile(`[\p{L}\p{N}]+`)
	linkDestination = regexp.MustCompile(`\]\([^)]*\)`)
	verdictStatus   = map[string]bool{"confirmed": true, "refuted": true, "inconclusive": true}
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
	// Only letters and digits count as content: punctuation and Markdown around a value are not evidence.
	words := func(label string) []string {
		v, _ := field(label)
		return contentWord.FindAllString(strings.ToLower(v), -1)
	}
	var missing []string
	// A Markdown link destination is not text, and a second status word is not evidence.
	v, _ := field("Verdict")
	verdict := contentWord.FindAllString(strings.ToLower(linkDestination.ReplaceAllString(v, "]")), -1)
	status, evidence := "", 0
	for i, w := range verdict {
		if i == 0 {
			status = w
		} else if !verdictStatus[w] {
			evidence++
		}
	}
	switch status {
	case "confirmed", "refuted", "inconclusive":
		if evidence == 0 {
			missing = append(missing, "evidence against the decision rule on the Verdict line")
		}
		if status == "inconclusive" && len(words("Missing evidence")) == 0 {
			missing = append(missing, "Missing evidence: line (what is missing and how to get it)")
		}
	default:
		missing = append(missing, "Verdict: confirmed, refuted or inconclusive, with evidence against the decision rule")
	}
	if len(words("Recommendation")) == 0 {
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
	// The latest succeeded agent work report: a later reportless or failed turn, or a reportless pipeline run, does not hide it.
	if latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &taskID, ImplementationReport: true, Earlier: true}); err == nil {
		if e, err := getExecution(q, latest.ID); err == nil && e.Report != nil && e.Report.Outcome == "succeeded" {
			summary = deref(e.Report.Summary)
		}
	}
	if missing := experimentVerdictMissing(summary); len(missing) > 0 {
		return fail(409, "This is an experiment task: no verdict, no close. The latest work report lacks: "+strings.Join(missing, "; ")+".")
	}
	return nil
}
