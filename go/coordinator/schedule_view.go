package main

// schedule_view (docs/designs/fleet-triggers.md "Schedule"): everything set to happen at a time or repeatedly, one
// row shape for the page and for agents. Rows come from reads that already apply the caller's project access.

import (
	"fmt"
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
	if err != nil {
		return out, err
	}
	now := time.Now()
	coverage := q.app.observedTriggers(now)
	var setters []*string
	for _, tr := range triggers {
		t := tr.Trigger
		if want := deref(r.ProjectId); want != "" && deref(t.ProjectID) != want {
			continue
		}
		state, evidence, err := observedTrigger(q, tr, now, coverage)
		if err != nil {
			return out, err
		}
		row := contract.ScheduleRow{
			Id: "trigger:" + t.ID, Group: contract.ScheduleGroupRepeating, Name: t.Name, Does: "Wakes " + tr.TargetName,
			When: scheduleWhen(t), State: contract.ScheduleStateOk, Evidence: optStr(evidence), ProjectId: t.ProjectID,
			LastAt: formatTimeOpt(t.LastFireAt), SetBy: optStr(t.EnabledBy), TriggerId: &t.ID, Revision: ptr(int64(t.Revision)),
		}
		if len(t.IfChanged) > 0 {
			row.Group = contract.ScheduleGroupChange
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
		if row.CanChange, err = triggerCanEnable(q, t); err != nil {
			return out, err
		}
		out.Rows, setters = append(out.Rows, row), append(setters, row.SetBy)
	}
	return out, signText(q, setters...)
}

// scheduleWhen: a trigger's schedule in words, as a row shows it.
func scheduleWhen(t db.Trigger) string {
	every := time.Duration(ms(t.EveryMs)) * time.Millisecond
	words := fmt.Sprintf("%d s", every/time.Second)
	for _, u := range []struct {
		d    time.Duration
		name string
	}{{24 * time.Hour, "d"}, {time.Hour, "h"}, {time.Minute, "min"}} {
		if every >= u.d && every%u.d == 0 {
			words = fmt.Sprintf("%d %s", every/u.d, u.name)
			break
		}
	}
	switch {
	case t.WhenKind == "manual":
		return "On demand"
	case t.WhenKind == "daily":
		return strings.TrimSpace("Every day " + t.DailyTime + " " + t.DailyZone)
	case len(t.IfChanged) > 0:
		return "Checks every " + words + ", wakes on a change of " + strings.Join(t.IfChanged, ", ")
	}
	return "Every " + words
}
