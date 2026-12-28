package main

import (
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func problemHistoryOp(q *Request, r *contract.ProblemHistoryRequest) (contract.ProblemHistoryReply, error) {
	if !idOK(r.Id) || r.Before != nil && *r.Before < 1 || r.Limit != nil && (*r.Limit < 1 || *r.Limit > 500) {
		return contract.ProblemHistoryReply{}, fail(400, "Expected a Problem id or code, a positive before cursor and a limit from 1 to 500")
	}
	p, err := problemFind(q, r.Id, "")
	if err != nil {
		return contract.ProblemHistoryReply{}, err
	}
	code := problemCode(p.Seq)
	rows, err := q.db().ProblemAuditHistory(q.ctx(), db.ProblemAuditHistoryParams{
		CodeTarget: "problem:" + code, IDTarget: "problem:" + p.ID, ProjectID: p.ProjectID,
	})
	if err != nil {
		return contract.ProblemHistoryReply{}, err
	}

	limit := 100
	if r.Limit != nil {
		limit = int(*r.Limit)
	}
	out := contract.ProblemHistoryReply{
		Code: code, OpenedAt: p.OpenedAt.UTC().Format(time.RFC3339Nano),
		ClosedAt: formatTimePtr(p.ClosedAt), Openings: 1 + int64(p.Reopened),
		Events: make([]contract.ProblemHistoryEvent, 0, min(limit, len(rows))),
	}
	events, openings := problemHistoryEvents(rows)
	out.MissingOpenings = max(0, out.Openings-openings)
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if r.Before != nil && event.Seq >= *r.Before {
			continue
		}
		if len(out.Events) == limit {
			out.NextBefore = ptr(out.Events[limit-1].Seq)
			break
		}
		out.Events = append(out.Events, event)
	}
	return out, nil
}

// A card's counters cannot date missing historical openings. Only a retained
// boundary establishes an episode. Read the boundaries before slicing a page,
// so events keep their meaning when the opening is on a different page.
func problemHistoryEvents(rows []db.ProblemAuditHistoryRow) ([]contract.ProblemHistoryEvent, int64) {
	type copies struct{ code, internal int }
	seen := make(map[string]copies, len(rows))
	events := make([]contract.ProblemHistoryEvent, 0, len(rows))
	deliveries := make(map[string]int64)
	var opening *int64
	var openings int64
	for _, row := range rows {
		// Match copies one-for-one and keep the earliest occurrence. A
		// repeated receipt under a single spelling is a separate event.
		count := seen[row.Signature]
		duplicate := false
		if row.Canonical {
			count.code++
			duplicate = count.code <= count.internal
		} else {
			count.internal++
			duplicate = count.internal <= count.code
		}
		seen[row.Signature] = count
		if duplicate {
			continue
		}
		kind, state := problemHistoryKind(row)
		if kind == "" {
			continue
		}
		if kind == "opened" || kind == "reopened" {
			opening = ptr(row.Seq)
			openings++
			clear(deliveries)
		}
		event := contract.ProblemHistoryEvent{
			Seq: row.Seq, At: row.At.UTC().Format(time.RFC3339Nano),
			Kind: kind, State: optStr(state), Opening: opening,
		}
		switch kind {
		case "delivered":
			event.Delivery = ptr(row.Seq)
			if opening != nil && row.Value != "" {
				deliveries["execution:"+row.Value] = row.Seq
			}
		case "returned":
			if seq, ok := deliveries[row.Previous]; ok {
				event.Delivery = ptr(seq)
				delete(deliveries, row.Previous)
			}
		case "phase", "wait_changed", "work_changed", "handed_up", "recovery", "closed":
			if seq, ok := deliveries[row.Actor]; ok {
				event.Delivery = ptr(seq)
			}
		}
		events = append(events, event)
		if kind == "closed" {
			opening = nil
			clear(deliveries)
		}
	}
	return events, openings
}

// Project audit values can contain names, text and links even on known fields.
// Project only classifications supported by their writers.
func problemHistoryKind(row db.ProblemAuditHistoryRow) (kind, state string) {
	switch row.Field {
	case "open":
		switch row.Value {
		case "new":
			return "opened", ""
		case "back":
			return "reopened", ""
		}
	case "close":
		return "closed", historyState(row.Value, "cleared", "fixed", "duplicate", "tracked", "nothing-to-do", "quiet-watch", "suppressed")
	case "stall-stage":
		return "stage", historyState(row.Value, "manager", "system", "diagnosis", "stuck", "owner")
	case "owner_bot_id":
		return "owner_changed", ""
	case "holder":
		switch {
		case row.Previous == "coordinator" && row.Value == "":
			return "given_back", ""
		case row.Value == "coordinator" && row.Transition == "taken":
			return "taken", ""
		case row.Value == "coordinator" && row.HasReason:
			return "handed_up", ""
		case row.Value == "coordinator":
			return "held", ""
		}
	case "stall-pass":
		return "delivered", historyState(row.Previous, "manager", "system", "diagnosis")
	case "given":
		return "delivered", ""
	case "returned":
		return "returned", historyState(row.Value, wakeReturned, wakeInterrupted, wakeInterrupted2, wakeIdle)
	case "phase":
		return "phase", historyState(row.Value, "new", "working", "review", "watching", "stuck", "escalated", "snoozed")
	case "snoozedUntil":
		return "wait_changed", ""
	case "work":
		return "work_changed", ""
	case "recovery":
		return "recovery", historyState(row.Value, requestReviewAgain)
	case "owner-deadline":
		rung, _, _ := strings.Cut(row.Value, ":")
		return "routing", historyState(rung, "question", "duty", "owner", "takeover", "coordinator")
	case "wake-filter":
		return "wake_filter", ""
	}
	return "", ""
}

func historyState(value string, allowed ...string) string {
	if slices.Contains(allowed, value) {
		return value
	}
	return ""
}
