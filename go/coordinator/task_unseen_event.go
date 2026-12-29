package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// watchedEvent: something an installed result was accepted without, because it had not happened yet
// (docs/contracts/task-lifecycle.md, Event not seen). FollowUp names the one task that followed it.
type watchedEvent struct {
	Event    string `json:"event"`
	Rule     string `json:"rule"`
	FollowUp string `json:"followUp,omitempty"`
}

// eventRules: the Problem rules that can show an event, by the constants they raise with. A renamed rule leaves this list
// under its old name, and TaskEventsDue then follows up at once an event that still waits for it.
var eventRules = []string{diskCapacityRule, hostSaturationRule, hostCPUHogRule, hostSwapThrashRule, hostHealthRule, programSilentRule,
	inboxReadBudgetRule, subscriptionStallRule, flowIdleRule, flowFailedRule, flowOwnerWaitRule}

func (w watchedEvent) text() string {
	if w.FollowUp != "" {
		return "event followed up in " + w.FollowUp + ": " + w.Event
	}
	return "not yet occurred: " + w.Event + " (when a Problem of rule " + w.Rule + " opens, a worker gets one follow-up task)"
}

// unseenEvents reads what an acceptance says has not happened yet. waits: no rule shows an event, so the task stays open
// and its latest run's wait names the event and the next look.
func unseenEvents(q *Request, t db.Task, r *contract.TaskSettleResultRequest) (watch []watchedEvent, waits bool, err error) {
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, err
	}
	e, err := executionMaybe(q, latest.ID)
	if err != nil {
		return nil, false, err
	}
	reported := e != nil && e.Report != nil && (valueOr(e.Report.LiveCheckGap) == contract.LiveCheckGapMissingFixture ||
		valueOr(e.Report.LiveCheckGap) == contract.LiveCheckGapExpiredObservationWindow)
	refusal := fail(409, "Say in notOccurred what has not happened yet. {event, rule}: Fleet accepts, and one follow-up task starts when a Problem of that rule opens (rules: "+
		strings.Join(eventRules, ", ")+"). {event, nextLookAt} when no rule shows it: the task stays open with its agent until that look. An empty list: no unchecked part is such an event.")
	if reported && len(r.NotOccurred) == 0 || r.NotOccurred == nil && r.VisualReview != nil && strings.TrimSpace(r.VisualReview.NotChecked) != "" {
		return nil, false, refusal
	}
	for _, x := range r.NotOccurred {
		event, look := strings.TrimSpace(x.Event), deref(x.NextLookAt)
		switch {
		case event != "" && slices.Contains(eventRules, deref(x.Rule)):
			watch = append(watch, watchedEvent{Event: event, Rule: *x.Rule})
		case event != "" && deref(x.Rule) == "" && look != "" && e != nil && t.AcceptedAt == nil:
			facts := &contract.WaitFacts{Condition: truncateRunes("Not yet occurred: "+event, 80), NextAction: ptr("Look again, then accept or repair"), ReviewAt: &look}
			if err := checkWaitFacts(facts); err != nil {
				return nil, false, err
			}
			if err := stateTaskWait(q, e.ID, "event:"+event+":"+look, "", facts); err != nil {
				return nil, false, err
			}
			waits = true
		default:
			return nil, false, refusal
		}
	}
	return watch, waits, nil
}

// watchAccepted gives a result accepted without a watch its events; events once stored stay as they are.
func watchAccepted(q *Request, t db.Task, r *contract.TaskSettleResultRequest) error {
	if len(r.NotOccurred) == 0 {
		return nil
	}
	watch, _, err := unseenEvents(q, t, r)
	if err != nil {
		return err
	}
	if n, err := q.db().TaskEventsAdd(q.ctx(), db.TaskEventsAddParams{Events: jsonBytes(watch), TaskID: t.ID}); err != nil || n == 0 {
		return err
	}
	return audit(q, "task:"+t.ID, "not_occurred", nil, watch, auditExtra{ProjectID: t.ProjectID})
}

var errEventFollowed = errors.New("another pass followed the event")

// followUpEvents ends a rules pass: each accepted event that has happened now gets its one follow-up task.
func followUpEvents(ctx context.Context, a *App) error {
	var due []db.TaskEventsDueRow
	errs := []error{a.store.Read(ctx, nil, func(q *Request) (err error) {
		due, err = q.db().TaskEventsDue(q.ctx(), eventRules)
		return err
	})}
	for _, w := range due {
		if err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error { return followUpEvent(q, w) }); !errors.Is(err, errEventFollowed) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// followUpEvent creates the task and writes it into the event only while none stands there. That row update is the key of
// "once": a second writer finds the first one's task, and its own is rolled back.
func followUpEvent(q *Request, w db.TaskEventsDueRow) error {
	t, err := taskLoad(q, w.TaskID)
	if err != nil {
		return err
	}
	what := "It had not happened when the result was accepted, and Problem rule " + w.Rule + " shows it now"
	if w.Unwatched {
		what = "Fleet has no Problem rule " + w.Rule + " any more, so nothing watches it: find what shows it now"
	}
	t.CompletionRequirements = []byte(`{"visualImpact":"nonvisual"}`) // a look at the installed result needs no design
	follow, err := remainderFollowUp(q, t, []string{fmt.Sprintf("%s. %s. Look at the installed result while the event lasts, and repair it if it is wrong.", w.Event, what)})
	if err != nil {
		return err
	}
	n, err := q.db().TaskEventFollowed(q.ctx(), db.TaskEventFollowedParams{Position: w.Position, FollowUp: firstString(deref(follow.Code), follow.ID), TaskID: w.TaskID})
	if err == nil && n == 0 {
		err = errEventFollowed
	}
	return err
}
