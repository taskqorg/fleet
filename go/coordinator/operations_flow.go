package main

import (
	"fmt"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() {
	op("flow_receipt_rates", flowReceiptRates)
}

func flowReceiptRates(q *Request, r *contract.FlowReceiptRatesRequest) (contract.FlowReceiptRatesReply, error) {
	var reply contract.FlowReceiptRatesReply
	if r.ProjectId == nil {
		if !fullAccess(q.person) {
			return reply, fail(403, "System receipt rates require full access")
		}
	} else if !mayAccessProjectID(q.person, *r.ProjectId) {
		return reply, fail(404, "Unknown project")
	}
	from, fromErr := time.Parse(time.RFC3339, r.From)
	until, untilErr := time.Parse(time.RFC3339, r.Until)
	if fromErr != nil || untilErr != nil || !from.Before(until) {
		return reply, fail(400, "Expected an increasing RFC 3339 from and until window")
	}
	rows, err := readFlowReceiptRates(q, from, until, r.ProjectId)
	if err != nil {
		return reply, err
	}
	reply.Rows = make([]contract.FlowReceiptRate, 0, len(rows))
	for _, row := range rows {
		reply.Rows = append(reply.Rows, contract.FlowReceiptRate{
			Day: row.Day, HostId: row.HostID, Ended: row.Ended, Confirmed: row.Confirmed,
			Relabelled: row.Relabelled, Restored: row.Restored, Rate: float64(row.Confirmed) / float64(row.Ended),
		})
	}
	return reply, nil
}

func readFlowReceiptRates(q *Request, from, until time.Time, project *string) ([]db.RulesFlowReceiptRatesRow, error) {
	return q.db().RulesFlowReceiptRates(q.ctx(), db.RulesFlowReceiptRatesParams{
		WinFrom: tstz(from), WinTo: tstz(until), ProjectID: project,
	})
}

func (s operationsSignals) receiptSummary() string {
	if !s.receiptsKnown {
		return "receipts unknown"
	}
	var ended, confirmed, relabelled, restored int64
	for _, row := range s.receipts {
		ended += row.Ended
		confirmed += row.Confirmed
		relabelled += row.Relabelled
		restored += row.Restored
	}
	if ended == 0 {
		return "no ended runs for receipt rate"
	}
	return fmt.Sprintf("receipts %d/%d (%.1f%%), %d relabelled, %d restored late", confirmed, ended,
		100*float64(confirmed)/float64(ended), relabelled, restored)
}

// Flow rules (docs/designs/fleet-telemetry.md §6, Flow of work): whether work moves, from PostgreSQL state alone.
const (
	flowIdleRule      = "flow-idle"
	flowSlowdownRule  = "flow-slowdown"
	flowWaitShareRule = "flow-wait-share"
	flowFailedRule    = "flow-failed-backlog"
	flowOwnerWaitRule = "flow-owner-wait"

	flowIdleActive    = 3   // tasks queued or in progress
	flowIdleHours     = 0.5 // agent run hours in the last 3 hours
	flowBaselineHours = 8.0 // a 7-day daily average below this is no baseline
	flowSlowdownRatio = 0.5 // of the 7-day daily average
	// flow-wait-share: a project with at least 3 tasks closed in 24 hours whose median share of time without an
	// agent run is over 75%. Both thresholds are in RulesFlow (queries/rules.sql).
	flowFailedStale = 5 // failed tasks whose triage decision has been open for over 24 hours
)

type flowFinding struct {
	rule, text string
	value      float64
}

// Trend digest rules stay in the digest line and daily summary without opening Problems (D1).
func isTrendDigestRule(rule string) bool {
	return rule == flowSlowdownRule || rule == flowWaitShareRule
}

func flowFindings(f db.RulesFlowRow) []flowFinding {
	var out []flowFinding
	day, week, recent := f.RunSecsDay/3600, f.RunSecsWeek/3600/7, f.RunSecs3h/3600
	// A run its host confirmed in the last 10 minutes, preparing or running, is work in motion.
	if f.Active >= flowIdleActive && recent < flowIdleHours && f.LiveRuns == 0 {
		out = append(out, flowFinding{flowIdleRule, fmt.Sprintf(
			"%d tasks are queued or in progress, and agents ran %.1fh in the last 3h.", f.Active, recent), recent})
	}
	if week >= flowBaselineHours && day < flowSlowdownRatio*week && f.Active+f.Waiting+f.Failed > 0 {
		out = append(out, flowFinding{flowSlowdownRule, fmt.Sprintf(
			"Agents ran %.1fh in the last 24h against a 7-day daily average of %.1fh, with %d tasks open and %d failed.",
			day, week, f.Active+f.Waiting, f.Failed), day})
	}
	if f.WaitProjects > 0 {
		noun := "projects"
		if f.WaitProjects == 1 {
			noun = "project"
		}
		out = append(out, flowFinding{flowWaitShareRule, fmt.Sprintf(
			"In %d %s the tasks closed in the last 24h spent most of their time without an agent run: the median share is %.0f%% in the worst one.",
			f.WaitProjects, noun, 100*f.WaitWorstShare), 100 * f.WaitWorstShare})
	}
	if f.FailedStale >= flowFailedStale {
		out = append(out, flowFinding{flowFailedRule, fmt.Sprintf(
			"%d failed tasks have waited for triage (acknowledge or retry) for over 24h; %d wait in total.",
			f.FailedStale, f.Failed), float64(f.FailedStale)})
	}
	if f.AskedStale > 0 {
		out = append(out, flowFinding{flowOwnerWaitRule, fmt.Sprintf(
			"%d questions to a person have been open for over 4h; the oldest for %.1fh.",
			f.AskedStale, f.AskedOldestSecs/3600), float64(f.AskedStale)})
	}
	return out
}

// flowSummary: the digest's Flow line.
func (s operationsSignals) flowSummary() string {
	if !s.flowKnown {
		return "unknown"
	}
	f := s.flow
	wait := "unknown"
	if f.ClosedWaitShare >= 0 {
		wait = fmt.Sprintf("%.0f%%", 100*f.ClosedWaitShare)
		if f.WaitWorstShare > f.ClosedWaitShare {
			wait += fmt.Sprintf(" (worst project %.0f%%)", 100*f.WaitWorstShare)
		}
	}
	return fmt.Sprintf("agents %.1fh (7d avg %.1fh), closed %d (7d avg %.1f), median wait share %s, open %d, failed untriaged %d (%d over 24h), questions over 4h %d",
		f.RunSecsDay/3600, f.RunSecsWeek/3600/7, f.ClosedDay, float64(f.ClosedWeek)/7, wait,
		f.Active+f.Waiting, f.Failed, f.FailedStale, f.AskedStale)
}
