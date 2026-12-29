package main

// schedule_view (docs/designs/fleet-triggers.md "Schedule"): everything set to happen at a time or repeatedly, one
// row shape for the page and for agents. Rows come from reads that already apply the caller's project access.

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() { op("schedule_view", scheduleView) }

func scheduleView(q *Request, r *contract.ScheduleViewRequest) (contract.ScheduleViewReply, error) {
	out := contract.ScheduleViewReply{Rows: []contract.ScheduleRow{}}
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
	coverage := q.app.observedTriggers(now)
	var setters []*string
	for _, tr := range triggers {
		t := tr.Trigger
		if !listed(deref(t.ProjectID), false) && !(t.TaskProjectID != nil && listed(*t.TaskProjectID, false)) { // or it creates its task there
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
		}
		if t.TaskProjectID != nil { // it creates a task and wakes nobody; the row stands under the task's project
			row.Does, row.ProjectId = "Creates a task in "+*t.TaskProjectID, t.TaskProjectID
		}
		if len(t.IfChanged) > 0 && t.WhenKind == "every" {
			row.Group = contract.ScheduleGroupChange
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
			case done && (t.NextAt == nil || t.LastFireAt == nil || now.Sub(*t.LastFireAt) > 24*time.Hour):
				continue // it ran: shown for one day, then left out
			case done && t.Fires == 1 && ranLate(*t.NextAt, *t.LastFireAt): // a later run by hand is not a late one
				row.Evidence = ptr("Ran late.")
			case done:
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
		if row.State == contract.ScheduleStateOk && deref(t.LastError) != "" {
			row.State, row.Evidence = contract.ScheduleStateFailed, ptr("The last firing ended with an error.")
		}
		if row.CanChange, err = triggerCanEnable(q, t); err != nil {
			return out, err
		}
		out.Rows, setters = append(out.Rows, row), append(setters, row.SetBy)
	}
	dates, err := q.db().ScheduleDates(q.ctx())
	if err != nil {
		return out, err
	}
	for _, d := range dates {
		if !listed(d.ProjectID, d.Kind != "task") {
			continue
		}
		row := contract.ScheduleRow{Id: d.Kind + ":" + d.ID, Group: contract.ScheduleGroupNext, When: "Once", State: contract.ScheduleStateOk,
			ProjectId: optStr(d.ProjectID), NextAt: formatTimeOpt(&d.DueAt.Time), SetBy: optStr(d.SetBy)}
		switch d.Kind {
		case "task":
			row.Name, row.Does, row.Open = d.Title, "Starts task "+d.Code, ptr("/tasks/"+url.PathEscape(d.Code))
		case "problem":
			row.Name, row.Does, row.Open = d.Code+" returns to its owner", "The Problem's snooze ends", ptr("/problems/"+url.PathEscape(d.Code))
		case "key":
			row.Name, row.Does = "Key of connection "+d.Title+" ends", "Fleet opens a Problem 30 days before"
		case "balance":
			row.Name, row.Does = "Balancing setting "+d.Title+" ends", "The setting returns to its fallback value"
		}
		out.Rows, setters = append(out.Rows, row), append(setters, row.SetBy)
	}
	// Fleet's own daily jobs have no project. They are rows here until they become entries (docs/designs/fleet-triggers.md).
	// The last run comes from what the job itself stored, never from the pass clock, which a release resets.
	if q.hubFleetOwn || deref(r.ProjectId) == "" && fullAccess(q.person) {
		summary := contract.ScheduleRow{Id: "job:daily-summary", Group: contract.ScheduleGroupNotify, Name: "Daily summary",
			Does: "Sends the owner the day's summary in Telegram", When: fmt.Sprintf("Every day %02d:00, the owner's time zone", dailySummaryHour),
			State: contract.ScheduleStateUnknown, Evidence: ptr("No summary was sent yet.")}
		if email := ownerEmail(q); email != "" {
			settings, err := personSettings(q, email)
			if err != nil {
				return out, err
			}
			// The Telegram tables open only to an unlimited scope; the hub narrows it. Only the time leaves.
			sentAt, err := unscoped(q, func() (time.Time, error) {
				_, at, err := dailySummaryLastSent(q, email)
				return at, err
			})
			if err != nil {
				return out, err
			}
			_, slot := dailySummarySlotAt(now, dailySummaryLocation(settings))
			if now.Before(slot) {
				slot = slot.AddDate(0, 0, -1)
			}
			summary.NextAt = formatTimeOpt(ptr(slot.AddDate(0, 0, 1)))
			if !sentAt.IsZero() {
				summary.LastAt, summary.State, summary.Evidence = formatTimeOpt(&sentAt), contract.ScheduleStateOk, nil
				if sentAt.Before(slot) { // still due today: the sender tries again when quiet hours end
					summary.State, summary.NextAt, summary.Evidence = contract.ScheduleStateLate, formatTimeOpt(&slot), ptr("Not sent since its last time; quiet hours move it.")
				}
			}
		}
		out.Rows = append(out.Rows, summary)
		for _, job := range [][3]string{
			{"price-refresh", "Price refresh", "Reads the providers' prices; a changed price waits in a Problem"},
			{"paid-check", "Paid use check", "Keeps one Problem per service whose billed use lacks an amount or a price"},
		} {
			due, ok := passDue.Load(job[0])
			if !ok { // registered in production only
				continue
			}
			row := contract.ScheduleRow{Id: "job:" + job[0], Group: contract.ScheduleGroupRepeating, Name: job[1], Does: job[2], When: "Every day",
				State: contract.ScheduleStateUnknown, Evidence: ptr("This job stores nothing that shows it ran.")}
			if _, running, ok := passSince(job[0]); ok && !running { // the timer's own time: right after a restart too
				row.NextAt = formatTimeOpt(ptr(due.(time.Time)))
			}
			out.Rows = append(out.Rows, row)
		}
	}
	err = signText(q, setters...)
	for i := range out.Rows { // nobody is recorded for an old entry: the row says nothing instead of "unnamed"
		if deref(out.Rows[i].SetBy) == "unnamed" {
			out.Rows[i].SetBy = nil
		}
	}
	return out, err
}

// scheduleWhen: a trigger's schedule in words, as a row shows it.
func scheduleWhen(t db.Trigger) string {
	every := time.Duration(ms(t.EveryMs)) * time.Millisecond
	var parts []string // 40516 s reads "11 h 15 min 16 s"
	rest := every
	for _, u := range []struct {
		d    time.Duration
		name string
	}{{24 * time.Hour, "d"}, {time.Hour, "h"}, {time.Minute, "min"}, {time.Second, "s"}} {
		if n := rest / u.d; n > 0 {
			parts, rest = append(parts, fmt.Sprintf("%d %s", n, u.name)), rest%u.d
		}
	}
	words := strings.Join(parts, " ")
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
		return strings.TrimSpace("Every day "+t.DailyTime+" "+t.DailyZone) + condition
	case condition != "":
		return "Checks every " + words + condition
	}
	return "Every " + words
}
