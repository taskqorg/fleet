// The signal replay receipt: an outside Hub reader reads signals_read twice from a position Fleet fixed, and Fleet
// compares the two deliveries itself (docs/contracts/task-lifecycle.md, Signal replay receipt).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	signalReplayRead   = "signals_read"
	signalReplayPrefix = "check:" // the subscription of an observation; the rest is the saved read's id
	signalReplayEvents = 5000     // the events one delivery is compared over
)

// signalReplay: an open observation. It is dropped with the verdict, so only the result stays on the task.
type signalReplay struct {
	Person     string   `json:"person"`
	Connection string   `json:"connection"`
	Start      string   `json:"start"`
	Next       string   `json:"next,omitempty"`  // the cursor that continues the delivery being read
	Page       []string `json:"page,omitempty"`  // the delivery being read
	First      []string `json:"first,omitempty"` // the first complete delivery that holds a failure and its clearing
}

// deliveryReplayGap: a non-visual gap report whose every missing capability is signals_read.
func deliveryReplayGap(t db.Task, summary string) bool {
	if designImpactOf(t.CompletionRequirements) != "nonvisual" || minorUITask(t) {
		return false
	}
	found := false
	for _, line := range strings.Split(strings.ToLower(summary), "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || name != "missing capability" {
			continue
		}
		if strings.TrimPrefix(strings.TrimSpace(value), "tool:") != signalReplayRead {
			return false
		}
		found = true
	}
	return found
}

const signalReplayRoute = "Only an authorized outside Fleet Hub connection can observe this: call task_delivery_check, then task_delivery_check_request, through the Hub."

// signalReplayCall says what the reader of an open observation does next.
func signalReplayCall(id, project string, r *signalReplay) string {
	call := func(after string) string {
		return "signals_read {projectId: " + strconv.Quote(project) + ", subscription: " + strconv.Quote(signalReplayPrefix+id) +
			", view: \"operator\", after: " + strconv.Quote(after) + "}"
	}
	if r.Next != "" {
		return "Continue this delivery: call " + call(r.Next) + " through the Hub."
	}
	which := "After a failure and its clearing have happened, read the first delivery: call "
	if r.First != nil {
		which = "Read the same position again: call "
	}
	return which + call(r.Start) + " through the Hub, then repeat with the returned cursor while more is true. Do not call signals_ack."
}

// signalReplayState completes the reading of a signals_read gap. It starts no run and spends no attempt.
func signalReplayState(q *Request, c *deliveryCheckCase) error {
	v := &c.view
	c.replay, c.reads, v.Reads = true, []string{signalReplayRead}, []string{signalReplayRead}
	rows, err := q.db().TelemetryCheckReadByCheck(q.ctx(), db.TelemetryCheckReadByCheckParams{TaskID: c.task.ID, CheckKey: *v.CheckKey})
	if err != nil {
		return err
	}
	for _, row := range rows {
		var f telemetryMeasurementFacts
		if err := json.Unmarshal(row.Facts, &f); err != nil {
			return err
		}
		switch {
		case f.Operation != signalReplayRead:
		case f.Complete:
			v.Status = deliveryCheckReported
			v.Reason = "The signal replay receipt " + row.ID + " is saved."
			v.CountedReason = "A receipt alone is not the live check: it is one measurement of a composite check."
			v.NextAction = "Name measurement " + row.ID + " in task_live_check_attach composite with originals of an independent run."
			return nil
		case f.Replay != nil && q.hubFleet != nil && f.Replay.Person == q.person.Email && f.Replay.Connection == q.hubFleet.auth.connID:
			v.Status, v.Reason = deliveryCheckRunning, deref(f.Reason)
			v.NextAction, v.Responsible = signalReplayCall(row.ID, deref(c.task.ProjectID), f.Replay), "outside Hub reader "+f.Replay.Person
			v.CountedReason = "The two deliveries are not compared yet."
			return nil
		}
	}
	v.Status, v.Reason = deliveryCheckEligible, "An outside Fleet Hub reader can observe repeated signal reading. No run starts."
	v.NextAction = "Call task_delivery_check_request with this taskId and checkKey through the Hub."
	v.Responsible = "an authorized outside Hub reader"
	return nil
}

// startSignalReplay fixes the position both deliveries start at. The caller's rights and the delivery were just read.
func startSignalReplay(q *Request, now time.Time, c deliveryCheckCase) error {
	if q.hubFleet == nil || q.agentRunTask != "" {
		return fail(409, signalReplayRoute)
	}
	return unscopedNoVal(q, func() error {
		d, ctx := q.db(), q.ctx()
		if err := d.StreamActivityCopy(ctx); err != nil {
			return err
		}
		head, err := d.SignalHead(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			head, err = db.SignalHeadRow{XidText: "0"}, nil
		}
		if err != nil {
			return err
		}
		xid, err := strconv.ParseUint(head.XidText, 10, 64)
		if err != nil {
			return err
		}
		s, err := liveCheckSubjectFor(q, c.task)
		if err != nil {
			return err
		}
		project := deref(c.task.ProjectID)
		filter := signalFilter(&contract.SignalsReadRequest{ProjectIds: []string{project}}, contract.SignalViewOperator)
		at, key, pr := now.UTC(), *c.view.CheckKey, s.delivery
		stamp := at.Format(time.RFC3339Nano)
		f := telemetryMeasurementFacts{Director: q.person.Email, Request: jsonBytes(map[string]string{"operation": signalReplayRead, "view": "operator", "projectId": project}),
			Replay: &signalReplay{Person: q.person.Email, Connection: q.hubFleet.auth.connID,
				Start: signalCursor{xid: xid, seq: head.Seq, at: at, filter: filter}.String()},
			TelemetryMeasurement: contract.TelemetryMeasurement{Operation: signalReplayRead, Unit: "event", CheckKey: &key,
				From: &stamp, ObservedAt: &stamp, Release: strPtr(pr.Release), HeadSha: strPtr(pr.HeadSHA), MergeSha: strPtr(pr.MergeSHA),
				InstalledAt: ptr(s.installedAt.UTC().Format(time.RFC3339Nano)), Reason: ptr("The position is fixed; no delivery is read yet.")}}
		return d.TelemetryCheckReadInsert(ctx, db.TelemetryCheckReadInsertParams{ID: newID(), ExecutionID: c.gap.ID, ProjectID: project,
			TaskID: c.task.ID, CheckKey: key, ObservedAt: at, Facts: jsonBytes(f)})
	})
}

// signalReplayMark keeps of an event only what the comparison needs: whether it failed or cleared, and its id.
func signalReplayMark(e contract.SignalEvent) string {
	switch {
	case e.Consequence == contract.SignalConsequenceFailed:
		return "f" + e.Id
	// Waiting and held are not cleared, and cancelled work only ended.
	case e.Consequence == contract.SignalConsequenceResolved, e.Consequence == contract.SignalConsequenceSucceeded,
		e.Consequence == contract.SignalConsequenceProgress && e.State != "cancelled":
		return "r" + e.Id
	}
	return "-" + e.Id
}

// signalReplayCleared counts the episodes that failed and later cleared, in order.
func signalReplayCleared(marks []string) int {
	failed, cleared := map[string]bool{}, map[string]bool{}
	for _, m := range marks {
		episode, _, _ := strings.Cut(m[1:], "#")
		switch m[0] {
		case 'f':
			failed[episode] = true
		case 'r':
			if failed[episode] {
				cleared[episode] = true
			}
		}
	}
	return len(cleared)
}

// signalReplayRepeats: the second delivery starts with the first, unchanged, and holds no event twice. What follows
// is the new tail.
func signalReplayRepeats(first, second []string) bool {
	if len(second) < len(first) || !slices.Equal(first, second[:len(first)]) {
		return false
	}
	seen := map[string]bool{}
	for _, m := range second {
		if seen[m[1:]] {
			return false
		}
		seen[m[1:]] = true
	}
	return true
}

// observeSignalReplay records a reply the Hub is about to return for an observation's subscription. A read with
// another caller, connection, project, view, filter or position is an ordinary read and records nothing.
func (a *App) observeSignalReplay(ctx context.Context, r *http.Request, call *hubFleetCall, project string, args json.RawMessage, reply any) error {
	out, ok := reply.(contract.SignalsReadReply)
	var in contract.SignalsReadRequest
	if !ok || json.Unmarshal(args, &in) != nil || in.After == nil {
		return nil
	}
	id, ok := strings.CutPrefix(in.Subscription, signalReplayPrefix)
	if !ok || !idOK(id) || in.View != contract.SignalViewOperator || len(in.Channels) > 0 || len(in.Consequences) > 0 {
		return nil
	}
	person := call.auth.person
	q := &Request{app: a, r: r.WithContext(ctx), person: person, hubProject: project, hubFleet: call}
	return a.store.Write(ctx, q, nil, func(q *Request) error {
		return unscopedNoVal(q, func() error {
			row, err := q.db().TelemetryCheckRead(q.ctx(), id)
			if errors.Is(err, pgx.ErrNoRows) || err == nil && row.ProjectID != project {
				return nil
			}
			if err != nil {
				return err
			}
			if err := q.db().TaskLifecycleLock(q.ctx(), row.TaskID); err != nil {
				return err
			}
			if row, err = q.db().TelemetryCheckRead(q.ctx(), id); err != nil {
				return err
			}
			var f telemetryMeasurementFacts
			if err := json.Unmarshal(row.Facts, &f); err != nil {
				return err
			}
			open := f.Replay
			if f.Operation != signalReplayRead || open == nil || open.Person != person.Email || open.Connection != call.auth.connID ||
				isViewer(person) || !mayAccessProjectID(person, project) {
				return nil
			}
			switch *in.After {
			case open.Start:
				open.Page = nil
			case open.Next:
			default:
				return nil
			}
			return advanceSignalReplay(q, row, f, out)
		})
	})
}

func advanceSignalReplay(q *Request, row db.TelemetryCheckRead, f telemetryMeasurementFacts, out contract.SignalsReadReply) error {
	open, at, sample := f.Replay, time.Now().UTC(), (*string)(nil)
	stamp := at.Format(time.RFC3339Nano)
	final := func(reason string) {
		f.Replay, f.Reason, f.To, f.ObservedAt = nil, ptr(reason), &stamp, &stamp
	}
	pending := func(reason string) {
		open.Page, open.Next, f.Reason = nil, "", ptr(reason)
	}
	for _, e := range out.Events {
		open.Page = append(open.Page, signalReplayMark(e))
	}
	t, err := taskLoad(q, row.TaskID)
	if err != nil {
		return err
	}
	s, err := liveCheckSubjectFor(q, t)
	if err != nil {
		return err
	}
	switch {
	case s.checkKey != row.CheckKey || s.installedAt.UTC().Format(time.RFC3339Nano) != deref(f.InstalledAt):
		final("The delivery, installation or criterion changed during the observation.")
	case out.Gap != nil:
		final("The history from the fixed position expired. Start a new observation.")
	case len(open.Page) > signalReplayEvents:
		final("The position holds more events than one observation compares. Start a new observation.")
	case out.More:
		open.Next = out.Cursor
	case open.First == nil:
		if signalReplayCleared(open.Page) == 0 || !signalReplayRepeats(open.Page, open.Page) {
			pending("The delivery holds no failure and later clearing of one episode yet. Read the same position again.")
		} else {
			open.First = open.Page
			pending("The first delivery is recorded; the repeated one is not read yet.")
		}
	case !signalReplayRepeats(open.First, open.Page):
		final("The repeated delivery lost, added, reordered or doubled events of the first.")
	default:
		// The whole result is in the facts every reader of the task gets; the composite check also wants a kept sample.
		final(fmt.Sprintf("Two deliveries from one position held the same %d events in the same order. Failed and later cleared episodes: %d. New tail: %d. A cleared episode does not show that its cause is removed.",
			len(open.First), signalReplayCleared(open.First), len(open.Page)-len(open.First)))
		f.Complete, f.Count, sample = true, int64(len(open.First)), ptr("{}")
	}
	return q.db().TelemetryCheckReadUpdate(q.ctx(), db.TelemetryCheckReadUpdateParams{ID: row.ID, ObservedAt: at, Facts: jsonBytes(f), Sample: sample})
}
