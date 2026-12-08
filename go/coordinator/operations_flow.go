package main

import (
	"fmt"
	"log"
	"strings"
	"time"

	"fleet/coordinator/db"
)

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

// readFlow reads the flow values under a savepoint: a failed read leaves the flow unknown and the transaction
// usable for the other digest rules. A savepoint statement that fails leaves the transaction unusable and is the error.
func readFlow(q *Request, at time.Time, project *string) (db.RulesFlowRow, bool, error) {
	if err := exec(q, "SAVEPOINT digest_flow"); err != nil {
		return db.RulesFlowRow{}, false, err
	}
	row, err := q.db().RulesFlow(q.ctx(), db.RulesFlowParams{ObservedAt: tstz(at), ProjectID: project})
	if err != nil {
		log.Printf("rules: flow read: %v", err)
		if rollbackErr := exec(q, "ROLLBACK TO SAVEPOINT digest_flow"); rollbackErr != nil {
			return db.RulesFlowRow{}, false, fmt.Errorf("flow digest: %w", rollbackErr)
		}
	}
	if releaseErr := exec(q, "RELEASE SAVEPOINT digest_flow"); releaseErr != nil {
		return db.RulesFlowRow{}, false, fmt.Errorf("flow digest: %w", releaseErr)
	}
	if err != nil {
		return db.RulesFlowRow{}, false, nil
	}
	return row, true, nil
}

// digestProblemsSync syncs the digest findings' Problems. An unknown flow has no observation of the flow rules:
// their open Problems stay and their clean-pass sequence breaks.
func digestProblemsSync(q *Request, current []Problem, flowKnown bool) error {
	return problemsSyncExcept(q, "digest-rules", current, func(cause string) (*Problem, bool) {
		return nil, !flowKnown && strings.HasPrefix(cause, digestCausePrefix+"flow-")
	})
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
