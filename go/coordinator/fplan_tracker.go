package main

import (
	"errors"
	"fmt"
	"html"
	"net/url"
	"strings"

	"fleet/coordinator/db"
	"github.com/jackc/pgx/v5"
)

func fplanSummaryNeeded(mode string, plan fplanSnapshot) bool {
	if mode == "off" {
		return false
	}
	if mode == "always" || plan.Handoff || plan.SeparateCheck || plan.RequestSummary {
		return true
	}
	tasks, owners := map[string]bool{}, map[string]bool{}
	for _, item := range plan.Items {
		if deref(item.ReplacedBy) != "" {
			continue
		}
		owners[item.Responsible] = true
		for _, id := range item.TaskIds {
			tasks[id] = true
		}
	}
	return len(tasks) > 1 || len(owners) > 1
}

func fplanSummaryMode(q *Request, project string) string {
	return fplanSummarySetting(projectSettingsOf(q, project))
}

func fplanSummarySetting(settings rawObject) string {
	return firstString(rawText(recOf(settings["integration"])["fplanSummary"]), "auto")
}

var fplanSummaryPlainText = strings.NewReplacer(
	"\\", "\\\\", "`", "\\`", "*", "\\*", "_", "\\_", "[", "\\[", "]", "\\]", "@", "&#64;",
)

func fplanSummaryText(task db.Task, plan fplanSnapshot) string {
	var text strings.Builder
	code := firstString(deref(task.Code), task.ID)
	fmt.Fprintf(&text, "Fleet agreement [%s](https://fleet.ufobe.com/tasks/%s) · version %d\n\n",
		code, url.PathEscape(code), plan.AgreementVersion)
	for _, item := range plan.Items {
		box := " "
		if item.Status == "confirmed" {
			box = "x"
		}
		fmt.Fprintf(&text, "- [%s] `%s` · %s", box, item.Id, item.Status)
		if item.StatusReason != "" {
			text.WriteString(" · " + item.StatusReason)
		}
		for _, taskID := range item.TaskIds {
			fmt.Fprintf(&text, " · [work task](https://fleet.ufobe.com/tasks/%s)", url.PathEscape(taskID))
		}
		if item.Status != "confirmed" {
			next := strings.Join(strings.Fields(item.NextStep), " ")
			fmt.Fprintf(&text, " · %s", fplanSummaryPlainText.Replace(html.EscapeString(next)))
		}
		text.WriteByte('\n')
	}
	if plan.Confirmed {
		text.WriteString("\nGoal confirmed.")
	} else {
		text.WriteString("\nOpen the Fleet plan for the remaining checks, owners and next steps.")
	}
	return text.String()
}

func addFplanTrackerPreview(q *Request, task db.Task, plan fplanSnapshot, view map[string]any) error {
	mode := fplanSummaryMode(q, deref(task.ProjectID))
	previews := map[string]any{}
	for _, option := range []string{"always", "auto", "off"} {
		if fplanSummaryNeeded(option, plan) {
			previews[option] = fplanSummaryText(task, plan)
		} else {
			previews[option] = nil
		}
	}
	view["summaryMode"], view["summaryPreview"] = mode, previews
	row, err := q.db().FplanTrackerGet(q.ctx(), task.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	view["summarySync"] = map[string]any{"issue": row.IssueKey, "lastError": row.LastError, "pendingSince": row.SentAt}
	return nil
}
