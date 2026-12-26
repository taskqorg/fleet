package main

import (
	"time"

	"fleet/contract"
)

func balanceRoles(q *Request, r *contract.BalanceRolesRequest) (contract.BalanceRolesReply, error) {
	const days = 14
	out := contract.BalanceRolesReply{Workers: map[string][]contract.BalanceRoleWorker{}, Revisions: map[string]contract.BalanceRoleRevision{}}
	if r.Project != nil {
		if _, err := balanceProjects(q, r.Project); err != nil {
			return out, err
		}
	}

	add := func(role string, c contract.ModelClassCandidate) {
		for _, worker := range out.Workers[role] {
			if worker.Harness == string(c.Harness) {
				return // Each row counts the harness across all its models in this role.
			}
		}
		out.Workers[role] = append(out.Workers[role], contract.BalanceRoleWorker{
			Harness: string(c.Harness), Model: c.Model, Effort: c.Effort, Days: make([]int64, days),
		})
	}
	for _, id := range []string{codingClass, "coding-recovery", "strong"} {
		head, err := headOf(q, "model-class", id, false)
		if err != nil {
			return out, err
		}
		if head == nil {
			return out, fail(404, "Unknown model class "+id)
		}
		class, err := contract.ParseModelClass(head.Content)
		if err != nil {
			return out, fail(400, "Invalid model class "+id+": "+err.Error())
		}
		if architect(q) && id != "coding-recovery" {
			out.Revisions[id] = contract.BalanceRoleRevision{
				Head: head.Head, Message: head.Message, Synced: head.state() == contract.DefinitionStateSynced,
			}
		}
		for _, c := range class.Candidates {
			add(id, c)
		}
	}
	for _, id := range []string{codexReviewProfile, claudeReviewProfile, designProfileID} {
		raw, err := readTrustedProfile(q, id)
		if err != nil {
			return out, err
		}
		profile, err := contract.ParseProfile(jsonBytes(raw))
		if err != nil {
			return out, err
		}
		role := "reviewer"
		if id == designProfileID {
			role = "designer"
		}
		harness := contract.ProfileHarnessCodex
		if profile.Harness != nil {
			harness = *profile.Harness
		}
		add(role, contract.ModelClassCandidate{Harness: harness, Model: deref(profile.Model), Effort: profile.Effort})
	}

	now := time.Now().UTC()
	first := now.Truncate(24*time.Hour).AddDate(0, 0, 1-days)
	dateIndex := make(map[string]int, days)
	for i := range days {
		date := first.AddDate(0, 0, i).Format(time.DateOnly)
		out.Dates = append(out.Dates, date)
		dateIndex[date] = i
	}
	query := contract.AnalyticsQueryRequest{
		Window:    contract.AnalyticsWindow{From: jsonBytes(first.UnixMilli()), To: jsonBytes(now.UnixMilli())},
		ProjectId: r.Project,
		Filters: &contract.AnalyticsFilter{
			Kind:      []string{"agent_run"},
			ProfileId: []string{"coding-worker", codexReviewProfile, claudeReviewProfile, designProfileID, "pm"},
		},
		Dimensions: []contract.AnalyticsDimension{analyticsWorkRole, contract.AnalyticsDimensionHarness},
		Measures:   []contract.AnalyticsMeasure{contract.AnalyticsMeasureExecutions, contract.AnalyticsMeasureWallMsP50},
	}
	totals, err := analyticsQuery(q, &query)
	if err != nil {
		return out, err
	}
	query.Dimensions = append(query.Dimensions, contract.AnalyticsDimensionDay)
	query.Measures = query.Measures[:1]
	daily, err := analyticsQuery(q, &query)
	if err != nil {
		return out, err
	}
	apply := func(rows []contract.AnalyticsBucketRow, perDay bool) {
		for _, row := range rows {
			role := row.Dimensions[string(analyticsWorkRole)]
			for i := range out.Workers[role] {
				worker := &out.Workers[role][i]
				if worker.Harness != row.Dimensions["harness"] {
					continue
				}
				runs := row.Measures["executions"].Value
				if runs == nil {
					continue
				}
				if perDay {
					if day, ok := dateIndex[row.Dimensions["day"]]; ok {
						worker.Days[day] = int64(*runs)
					}
				} else {
					worker.Runs, worker.UsualMs = int64(*runs), row.Measures["wall_ms_p50"].Value
				}
			}
		}
	}
	apply(totals.Rows, false)
	apply(daily.Rows, true)
	return out, nil
}
