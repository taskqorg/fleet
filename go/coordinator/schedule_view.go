package main

// schedule_view (docs/designs/fleet-triggers.md "Schedule"): everything set to happen at a time or repeatedly, one
// row shape for the page and for agents. Rows come from reads that already apply the caller's project access.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() { op("schedule_view", scheduleView) }

func scheduleView(q *Request, r *contract.ScheduleViewRequest) (contract.ScheduleViewReply, error) {
	project := deref(r.ProjectId)
	canCreate := mayWriteProject(q.person)
	if project != "" {
		canCreate = mayWriteIn(q.person, project)
	}
	out := contract.ScheduleViewReply{Rows: []contract.ScheduleRow{}, CanCreate: ptr(canCreate)}
	passIntervals.Range(func(_, _ any) bool { out.Passes++; return true })
	triggers, err := q.db().TriggerOverview(q.ctx())
	if err == nil {
		err = watchSessionsRead(q, triggers)
	}
	if err != nil {
		return out, err
	}
	// One project's rows on request. An outside agent with full access reads Fleet's own rows, which have no project, under
	// fleet (own); a trigger or a task without a project can belong to a conversation outside projects, which the hub keeps out.
	listed := func(project string, own bool) bool {
		want := deref(r.ProjectId)
		return want == "" || project == want || project == "" && own && q.hubFleetOwn
	}
	now := time.Now()
	entry := deref(r.EntryId)
	coverage := q.app.observedTriggers(now)
	from := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -6)
	latest := map[string]contract.ScheduleRun{}
	lastCalls := map[string]db.ScheduleOperationRunsRow{}
	if entry == "" {
		from := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -6)
		runs, err := q.db().ScheduleTriggerRuns(q.ctx(), db.ScheduleTriggerRunsParams{
			ProjectID: deref(r.ProjectId), LatestOnly: true, FromAt: tstz(from), ThroughAt: tstz(now),
		})
		if err != nil {
			return out, err
		}
		for _, run := range runs {
			latest[run.TriggerID] = scheduleRun(run)
		}
	}
	if triggerID, trigger := strings.CutPrefix(entry, "trigger:"); entry == "" || trigger {
		calls, err := q.db().ScheduleOperationRuns(q.ctx(), db.ScheduleOperationRunsParams{
			TriggerID: triggerID, ProjectID: deref(r.ProjectId), LatestOnly: true, FromAt: tstz(from), ThroughAt: tstz(now),
		})
		if err != nil {
			return out, err
		}
		for _, call := range calls {
			lastCalls[call.TriggerID] = call
		}
	}
	for _, tr := range triggers {
		t := tr.Trigger
		if !listed(deref(t.ProjectID), false) || entry != "" && entry != "trigger:"+t.ID {
			continue
		}
		state, evidence, err := observedTrigger(q, tr, now, coverage)
		if err != nil {
			return out, err
		}
		row := contract.ScheduleRow{
			Id: "trigger:" + t.ID, Group: contract.ScheduleGroupRepeating, Name: t.Name, Does: "Wakes " + tr.TargetName,
			When: scheduleWhen(t), State: contract.ScheduleStateOk, Evidence: optStr(evidence), ProjectId: t.ProjectID,
			LastAt: formatTimeOpt(t.LastFireAt), SetBy: optStr(t.EnabledBy), TriggerId: &t.ID, Revision: ptr(int64(t.Revision)), Enabled: &t.Enabled,
			Source: ptr("Fleet"), Target: optStr(tr.TargetName), HasHistory: ptr(true),
		}
		settings := triggerSettingsOf(t)
		row.Timing = &contract.ScheduleTiming{
			When: settings.When, EveryMs: settings.EveryMs, DailyTime: settings.DailyTime, DailyZone: settings.DailyZone,
			At: settings.At, IfChanged: settings.IfChanged,
		}
		if run, ok := latest[t.ID]; ok {
			row.LastResult = &run
		}
		call, hasCall := lastCalls[t.ID]
		if t.Op != "" { // it calls an operation and wakes nobody
			if hasCall {
				result := scheduleOperationRun(call)
				row.LastResult = &result
			}
			row.Does = triggerDoes(t)
			row.Target, row.ReadOnlyTarget = ptr("Fleet"), ptr(true)
			if t.Op == "fleet_job" && jsonPathString(json.RawMessage(t.OpInput), "job") == releaseJob {
				row.NextCheck = ptr(true)
			}
			if state == "scheduled" && valueOr(row.NextCheck) {
				queue, err := readReleaseQueue(q)
				if err != nil {
					return out, err
				}
				row.Evidence = ptr(queue.evidence(now))
			}
		}
		if t.PresetID == youtrackPreset {
			row.Group, row.Source = contract.ScheduleGroupNotify, ptr("YouTrack")
		}
		if len(t.IfChanged) > 0 && t.WhenKind != "manual" {
			row.NextCheck = ptr(true)
			if t.WhenKind == "every" {
				row.Group = contract.ScheduleGroupChange
			}
		}
		if t.SessionID != nil {
			row.Open = ptr("/conversations/" + url.PathEscape(*t.SessionID))
		} else if t.BotID != nil {
			row.Open = ptr("/library/bots/" + url.PathEscape(*t.BotID))
		}
		if t.WhenKind == "at" {
			row.Group = contract.ScheduleGroupNext
			switch _, done := onceSlot(t); {
			case !done && t.Enabled:
				row.NextAt = formatTimeOpt(t.NextAt)
			case done && t.NextAt != nil && t.LastFireAt != nil && t.Fires == 1 && ranLate(*t.NextAt, *t.LastFireAt):
				row.Evidence = ptr("Ran late.")
			case done && t.LastFireAt != nil:
				row.Evidence = ptr("Ran.")
			}
		}
		seq := int64(0)
		switch state {
		case "paused":
			row.State = contract.ScheduleStatePaused
		case "unknown":
			row.State = contract.ScheduleStateUnknown
		case "overdue":
			row.State, seq = contract.ScheduleStateLate, tr.OverdueSeq
			if due := triggerOverdueSlot(t, now); !due.IsZero() {
				row.NextAt = formatTimeOpt(&due)
			}
		case "runaway":
			row.State, seq = contract.ScheduleStateFailed, tr.RunawaySeq
		case "scheduled":
			row.NextAt = formatTimeOpt(triggerNext(t, now))
		}
		if seq > 0 {
			row.ProblemCode = ptr(problemCode(seq))
		}
		if waits := strings.HasPrefix(deref(t.LastError), triggerWaits); waits {
			row.Evidence = ptr("The last check deferred the call.")
		} else if (row.State == contract.ScheduleStateOk || row.State == contract.ScheduleStateUnknown) && deref(t.LastError) != "" {
			if t.Op == "" && row.State == contract.ScheduleStateOk || hasCall && call.Failed && !call.At.Before(t.EffectiveSince) &&
				(call.Revision == "" || call.Revision == fmt.Sprint(t.Revision)) {
				row.State, row.Evidence = contract.ScheduleStateFailed, ptr("The last firing ended with an error.")
			}
		}
		if err := scheduleTriggerReason(q, &row, t, state, now, coverage); err != nil {
			return out, err
		}
		if row.CanChange, err = triggerCanEnable(q, t); err != nil {
			return out, err
		}
		out.Rows = append(out.Rows, row)
		if entry != "" {
			if t.Op == "" {
				out.History, err = scheduleTriggerHistory(q, tr, now)
			} else {
				out.History, err = scheduleOperationHistory(q, t.ID, from, now)
			}
			if err != nil {
				return out, err
			}
			if len(out.History.Runs) > 0 {
				out.Rows[0].LastResult = &out.History.Runs[0]
			}
		}
	}
	var dates []db.ScheduleDatesRow
	if entry == "" {
		dates, err = q.db().ScheduleDates(q.ctx())
	}
	if err != nil {
		return out, err
	}
	for _, d := range dates {
		if !listed(d.ProjectID, d.Kind != "task") {
			continue
		}
		row := contract.ScheduleRow{Id: d.Kind + ":" + d.ID, Group: contract.ScheduleGroupNext, When: "Once", State: contract.ScheduleStateOk,
			ProjectId: optStr(d.ProjectID), NextAt: formatTimeOpt(&d.DueAt.Time), SetBy: optStr(d.SetBy), Source: ptr("Fleet")}
		switch d.Kind {
		case "task":
			row.Name, row.Does, row.Open = d.Title, "Starts task "+d.Code, ptr("/tasks/"+url.PathEscape(d.Code))
		case "key":
			row.Name, row.Does = "Key of connection "+d.Title+" ends", "Fleet opens a Problem 30 days before"
		case "balance":
			row.Name, row.Does = "Balancing setting "+d.Title+" ends", "The setting returns to its fallback value"
		}
		out.Rows = append(out.Rows, row)
	}
	if entry == "" {
		returns, err := scheduleReturningProblems(q, project)
		if err != nil {
			return out, err
		}
		out.Rows = append(out.Rows, returns...)
	}
	var setters []*string
	for i := range out.Rows {
		setters = append(setters, out.Rows[i].SetBy)
	}
	err = signText(q, setters...)
	for i := range out.Rows { // nobody is recorded for an old entry: the row says nothing instead of "unnamed"
		if deref(out.Rows[i].SetBy) == "unnamed" {
			out.Rows[i].SetBy = nil
		}
	}
	if err == nil && entry == "" && deref(r.ProjectId) == "" {
		out.WaitingBots, err = pausedBotRequests(q, nil, false)
	}
	return out, err
}

func scheduleReturningProblems(q *Request, project string) ([]contract.ScheduleRow, error) {
	problems, err := q.db().ScheduleReturningProblems(q.ctx(), db.ScheduleReturningProblemsParams{
		ProjectID: project, IncludeSystem: q.hubFleetOwn,
	})
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, item := range problems {
		p := item.Problem
		if p.OwnerBotID != nil && !(q.hubFleetOwn && p.ProjectID == nil) {
			ids = append(ids, *p.OwnerBotID)
		}
	}
	owners := make(map[string]db.ProblemOwnerInfoRow)
	if len(ids) != 0 {
		rows, err := q.db().ProblemOwnerInfo(q.ctx(), ids)
		if err != nil {
			return nil, err
		}
		for _, owner := range rows {
			owners[owner.ID] = owner
		}
	}
	out := make([]contract.ScheduleRow, 0, len(problems))
	for _, item := range problems {
		p := item.Problem
		code := problemCode(p.Seq)
		row := contract.ScheduleRow{
			Id: "problem:" + p.ID, Group: contract.ScheduleGroupReturning, Name: code,
			Does: "Snooze ends", When: "Snooze ends", State: contract.ScheduleStateOk,
			ProjectId: p.ProjectID, NextAt: formatTimeOpt(p.SnoozedUntil), Source: ptr("Fleet"),
			ProblemCode: &code,
		}
		if !(q.hubFleetOwn && p.ProjectID == nil) {
			text, _ := problemVisibleContent(q, p)
			row.Name, row.Target = firstString(text, code), problemOwnerName(p, owners[deref(p.OwnerBotID)])
		}
		out = append(out, row)
	}
	return out, nil
}

// The read derives attention from scheduler and Problem records, never from error strings.
// A triggerPass can confirm a missed wake. Operation calls run in triggerCallPass, so this
// inventory provides no evidence that an operation missed its check.
func scheduleTriggerReason(q *Request, row *contract.ScheduleRow, t db.Trigger, state contract.TriggerMonitorState, now time.Time, coverage *triggerPassCoverage) error {
	if t.Op == "" && row.State == contract.ScheduleStateOk && state == "scheduled" && coverage != nil &&
		coverage.through.Sub(coverage.from) < triggerMonitorGrace() {
		due := triggerOverdueSlot(t, now)
		if !due.IsZero() && coverage.from.After(due) && coverage.through.Sub(due) >= triggerMonitorGrace() {
			busy, err := triggerBusy(q, t)
			if err != nil {
				return err
			}
			if !busy {
				row.State, row.NextAt = contract.ScheduleStateUnknown, nil
				row.Reason = &contract.ScheduleReason{
					Kind: contract.ScheduleReasonKindRequiredCheckMissed, Text: "Required check missed",
					ObservedAt: *formatTimeOpt(&coverage.completed), Revision: row.Revision,
					DueAt: formatTimeOpt(&due), GraceMs: ptr(triggerMonitorGrace().Milliseconds()),
				}
				row.Evidence = &row.Reason.Text
				return nil
			}
		}
	}
	var kind contract.ScheduleReasonKind
	var text string
	switch row.State {
	case contract.ScheduleStateFailed:
		kind, text = contract.ScheduleReasonKindFailure, "Last firing failed"
		if state == "runaway" {
			text = "Too many automatic firings"
		}
	case contract.ScheduleStateLate:
		kind, text = contract.ScheduleReasonKindLate, "Expected check is overdue"
		if deref(t.LastError) == triggerPermissionWait {
			text = "Waiting for permission"
		}
	case contract.ScheduleStateUnknown:
		kind, text = contract.ScheduleReasonKindUnavailable, "No current scheduler observation"
	default:
		return nil
	}
	reason := &contract.ScheduleReason{Kind: kind, Text: text, ObservedAt: *formatTimeOpt(&now), Revision: row.Revision}
	if kind == contract.ScheduleReasonKindLate && state == "overdue" && deref(t.LastError) != triggerPermissionWait {
		if due := triggerOverdueSlot(t, now); !due.IsZero() {
			reason.DueAt = formatTimeOpt(&due)
		}
	}
	row.Reason = reason
	row.Evidence = &reason.Text
	if kind != contract.ScheduleReasonKindUnavailable {
		return nil
	}
	fresh := now.Add(-triggerMonitorGrace())
	if t.LastFireAt != nil && t.LastFireAt.After(fresh) {
		fresh = *t.LastFireAt
	}
	problem, err := q.db().ScheduleActionableProblem(q.ctx(), db.ScheduleActionableProblemParams{
		TriggerID: t.ID, Revision: fmt.Sprint(t.Revision), FreshSince: tstz(fresh),
	})
	if err == nil {
		reason.Kind, reason.Text = contract.ScheduleReasonKindActionableProblem, "Open Problem needs action"
		reason.ObservedAt, row.ProblemCode = *formatTimeOpt(&problem.SeenAt), ptr(problemCode(problem.Seq))
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return nil
}

func scheduleTriggerHistory(q *Request, tr db.TriggerOverviewRow, now time.Time) (*contract.ScheduleHistory, error) {
	day := now.UTC().Truncate(24 * time.Hour)
	from := day.AddDate(0, 0, -6)
	out := &contract.ScheduleHistory{
		From: from.Format(time.DateOnly), Through: *formatTimeOpt(&now), Complete: true, Runs: []contract.ScheduleRun{},
	}
	runs, err := q.db().ScheduleTriggerRuns(q.ctx(), db.ScheduleTriggerRunsParams{TriggerID: tr.Trigger.ID, FromAt: tstz(from), ThroughAt: tstz(now)})
	if err != nil {
		return nil, err
	}
	for _, r := range runs {
		out.Runs = append(out.Runs, scheduleRun(r))
	}
	rows, err := triggerUsageRows(q, from, day.AddDate(0, 0, 1), []db.TriggerOverviewRow{tr}, contract.AnalyticsDimensionDay)
	if err != nil {
		out.Complete = false // Retain readable execution rows if accounting is unavailable.
		return out, nil
	}
	out.Week, out.Today, out.Yesterday = newTriggerUsage(), newTriggerUsage(), newTriggerUsage()
	today, yesterday := day.Format(time.DateOnly), day.AddDate(0, 0, -1).Format(time.DateOnly)
	for _, bucket := range rows {
		addTriggerUsage(out.Week, bucket)
		switch bucket.Dimensions["day"] {
		case today:
			addTriggerUsage(out.Today, bucket)
		case yesterday:
			addTriggerUsage(out.Yesterday, bucket)
		}
	}
	out.Complete = out.Week.Runs == int64(len(out.Runs))
	return out, nil
}

func scheduleOperationHistory(q *Request, id string, from, now time.Time) (*contract.ScheduleHistory, error) {
	out := &contract.ScheduleHistory{
		From: from.Format(time.DateOnly), Through: *formatTimeOpt(&now), Complete: true, Runs: []contract.ScheduleRun{},
	}
	calls, err := q.db().ScheduleOperationRuns(q.ctx(), db.ScheduleOperationRunsParams{
		TriggerID: id, FromAt: tstz(from), ThroughAt: tstz(now),
	})
	for _, call := range calls {
		out.Runs = append(out.Runs, scheduleOperationRun(call))
	}
	return out, err
}

func scheduleOperationRun(r db.ScheduleOperationRunsRow) contract.ScheduleRun {
	out := contract.ScheduleRun{Id: r.RunID, At: *formatTimeOpt(&r.At), State: "completed"}
	if r.Failed {
		out.State, out.Reason = "failed", ptr("Operation call failed")
	}
	return out
}

func scheduleRun(r db.ScheduleTriggerRunsRow) contract.ScheduleRun {
	out := contract.ScheduleRun{
		Id: r.ExecutionID, At: deref(formatTimeOpt(r.StartedAt)), EndedAt: formatTimeOpt(r.EndedAt), State: r.State,
		Observation: optStr(r.Observation), Verdict: &r.Verdict, Host: r.HostID, Session: optStr(r.SessionCode),
		Open: ptr("/executions/" + url.PathEscape(r.ExecutionID)),
	}
	if failure := contract.PlainCause(r.Problem, ""); failure != nil {
		out.Reason = &failure.Text
	}
	return out
}

// scheduleWhen: a trigger's schedule in words, as a row shows it.
func scheduleWhen(t db.Trigger) string {
	if t.PresetID == youtrackPreset {
		return "YouTrack activity"
	}
	every := scheduleDuration(time.Duration(ms(t.EveryMs)) * time.Millisecond)
	daily := strings.TrimSpace("Every day " + t.DailyTime + " " + t.DailyZone)
	if t.Op == "fleet_job" {
		switch jsonPathString(json.RawMessage(t.OpInput), "job") {
		case releaseJob:
			if t.WhenKind == "every" {
				return "Merged change · " + scheduleDuration(releasePatience) + " wait"
			}
		case "daily-summary":
			if t.WhenKind == "daily" {
				return "Owner via Telegram · " + daily
			}
		case "paid-check":
			if t.WhenKind == "daily" {
				return "Missing amount or price · " + daily
			}
		case "price-refresh":
			if t.WhenKind == "daily" {
				return "Price changes → Problem · " + daily
			}
		}
	}
	condition := ""
	if len(t.IfChanged) > 0 {
		condition = ", wakes on a change of " + strings.Join(t.IfChanged, ", ")
	}
	switch {
	case t.WhenKind == "manual":
		return "On demand"
	case t.WhenKind == "at" && t.NextAt != nil:
		return "Once, " + t.NextAt.UTC().Format("2 Jan 2006 15:04 UTC") + condition
	case t.WhenKind == "daily":
		return daily + condition
	case condition != "":
		return "Checks every " + every + condition
	}
	return "Every " + every
}

func scheduleDuration(rest time.Duration) string {
	var parts []string // 40516 s reads "11 h 15 min 16 s"
	for _, u := range []struct {
		d    time.Duration
		name string
	}{{24 * time.Hour, "d"}, {time.Hour, "h"}, {time.Minute, "min"}, {time.Second, "s"}} {
		if n := rest / u.d; n > 0 {
			parts, rest = append(parts, fmt.Sprintf("%d %s", n, u.name)), rest%u.d
		}
	}
	return strings.Join(parts, " ")
}
