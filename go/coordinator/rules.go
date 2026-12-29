// Rules pass (docs/designs/fleet-telemetry.md §6, stage 1): once a minute, each rule reads spans (ClickHouse) or state
// (Postgres) and returns its findings; findings become problem: cause questions through problemsSync, absence causes
// absorb the findings that depend on them, and telemetry_findings shows the last pass.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

const (
	coordinatorSpikePrefix = "problem:error-spike:coordinator:http:"
	requestLatencyPrefix   = "problem:latency:coordinator:"
	outboxStallPrefix      = "problem:host-outbox:"
	outboxStallAge         = 5 * time.Minute
	// A person does not notice a shorter wait, so twice a fast baseline alone is noise.
	requestLatencyFloorMs = 100
)

const (
	inboxReadBudgetRule    = "inbox-read-budget"
	inboxReadBudgetPrefix  = "problem:" + inboxReadBudgetRule + ":"
	inboxReadBudgetSamples = 200
)

var inboxReadBudgets = map[string]time.Duration{
	"questions_list":     100 * time.Millisecond,
	"home_view":          300 * time.Millisecond,
	"daily_summary_view": 500 * time.Millisecond,
	"projects_view":      300 * time.Millisecond,
	"nav_counts":         150 * time.Millisecond,
}

// Rule factors (settings rules.<rule>.*; these are the defaults, tuned from the first week of data).
var (
	rulesEvery          = time.Minute
	ruleHostSilent      = 3 * time.Minute
	ruleStoreAbsent     = 10 * time.Minute // the longest recovering miss of P-4378 lasted about 6 min at most
	rulePassMisses      = 3
	ruleStuck           = 30 * time.Minute
	ruleProgramSilent   = 30 * time.Minute // the longest run of fleet-update in the week to 2026-12-29 took 11 min
	ruleSpikeRatio      = 0.5
	ruleSpikeCalls      = 10
	ruleSpikeWindow     = 5 * time.Minute
	ruleSaturationBeats = 5
	ruleMemFreeShare    = 0.05
	ruleSwapUsedShare   = 0.8
	liveSwapGrowth      = 0.1 // of the capacity within Live's hour: at that pace an empty swap is full in a working day
	telemetryStale      = 3 * time.Minute
	ruleDroppedFor      = 10 * time.Minute
	problemCleanRuns    = 2                // problems.cleanRuns
	problemQuiet        = 30 * time.Minute // a cause of the rules or the reader watch stays away this long before its Problem closes
)

var (
	rulesMu         sync.Mutex
	rulesLast       time.Time
	rulesIncomplete bool
	rulesFindings   []contract.Finding
	rulesDigests    map[string]string
	rulesDigestAt   time.Time
	rulesSince      = map[string]string{} // cause to when it first fired, while it keeps firing
	passIntervals   sync.Map              // pass name to its period, filled by every
)

// payloadStorageAbsenceRead is the latest SELECT, guarded by rulesMu.
var payloadStorageAbsenceRead *contract.PayloadStorageAbsenceRead

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "rules", envMs("FLEET_RULES_TICK_MS", int(rulesEvery/time.Millisecond)), func(ctx context.Context) error { return rulesPass(ctx, a) })
	})
	op("telemetry_findings", telemetryFindings)
}

// rulesPass runs every rule, groups the findings and syncs them as questions. With no span store the span rules are
// skipped; with the store refusing, every rule is skipped (problem:telemetry:clickhouse covers it).
func rulesPass(ctx context.Context, a *App) (passErr error) {
	defer func() {
		if passErr != nil {
			rulesMu.Lock()
			rulesIncomplete = true
			rulesMu.Unlock()
		}
	}()
	digestFindings, digestErr := digestStateRules(ctx, a, time.Now())
	// The Postgres rules run even when the span store fails; its own question (problem:telemetry:clickhouse) covers that.
	outboxKnown := map[string]bool{}
	history := &passHistory{usual: map[string]float64{}}
	more, active, err := stateRules(ctx, a, outboxKnown, history)
	if err != nil {
		return err
	}
	var fs []contract.Finding
	var spanErr, latencyErr, inboxBudgetErr, healthErr error
	var spanEvaluated, latencyEvaluated bool
	if spanStore != nil {
		fs, spanErr = spanRules(ctx, history)
		spanEvaluated = spanErr == nil
		if spanEvaluated {
			var c []contract.Finding
			c, spanErr = cleanupSpanRules(ctx)
			fs = append(fs, c...)
		}
	}
	cleanup, holders, err := cleanupStateRules(ctx, a)
	if err != nil {
		return err
	}
	more = append(more, cleanup...)
	if spanErr != nil {
		// The span rules could not run: their findings of the last pass stand, so the sync neither closes their
		// questions nor resets their since; the Postgres rules still apply.
		rulesMu.Lock()
		for _, f := range rulesFindings {
			if spanRule[f.Rule] && (!spanEvaluated || f.Rule == "disk-growth" || f.Rule == "orphan") {
				fs = append(fs, f)
			}
		}
		rulesMu.Unlock()
	}
	if spanStore != nil {
		var latency []contract.Finding
		latency, latencyEvaluated, latencyErr = requestLatencyFindings(ctx)
		if latencyErr == nil {
			fs = append(fs, latency...)
		} else {
			rulesMu.Lock()
			for _, f := range rulesFindings {
				if f.Rule == "latency" {
					fs = append(fs, f)
				}
			}
			rulesMu.Unlock()
		}
	}
	var inboxBudgetEvaluated map[string]bool
	if spanStore != nil {
		var budgets []contract.Finding
		budgets, inboxBudgetEvaluated, inboxBudgetErr = inboxReadBudgetFindings(ctx)
		fs = append(fs, budgets...)
	}
	var healthRecovered map[string]bool
	if spanStore != nil {
		var health []contract.Finding
		health, healthRecovered, healthErr = readHostHealthFindings(ctx, time.Now())
		fs = append(fs, health...)
	}
	var diskReadings map[string]contract.HostDiskCapacity
	var diskErr error
	if spanStore != nil {
		now := nowMs()
		rows, err := readDiskHeartbeats(ctx, now)
		diskErr = err
		if err == nil {
			var diskFindings []contract.Finding
			diskReadings, diskFindings = diskCapacityByHost(rows, now)
			for i := range diskFindings {
				if held := holders[diskFindings[i].Subject]; held != "" {
					text(&diskFindings[i], *diskFindings[i].Text+" "+held)
				}
			}
			fs = append(fs, diskFindings...)
		}
	}
	rulesMu.Lock()
	diskCapacityReadOK = diskReadings != nil
	if diskCapacityReadOK {
		diskCapacityReadings = diskReadings
	}
	rulesMu.Unlock()
	stalled, waits, err := recordedWaits(ctx, a)
	if err != nil {
		return err
	}
	fs = groupFindings(append(append(fs, more...), stalled...), active, waits, history.hostSilence)
	rulesMu.Lock()
	now := time.Now().UTC().Format(time.RFC3339)
	since := map[string]string{}
	for i := range fs {
		s := rulesSince[fs[i].Cause]
		if s == "" {
			s = now
		}
		since[fs[i].Cause], fs[i].Since = s, s
	}
	rulesSince = since
	rulesMu.Unlock()
	holdRequest := func(cause string) bool {
		if alert, offline := history.hostSilence[cause]; offline {
			return alert && !spanEvaluated
		}
		return !spanEvaluated && strings.HasPrefix(cause, "problem:error-spike:coordinator:") ||
			spanErr != nil && spanProblemHeld(cause, spanEvaluated, active) ||
			!latencyEvaluated && strings.HasPrefix(cause, requestLatencyPrefix) ||
			strings.HasPrefix(cause, inboxReadBudgetPrefix) && !inboxBudgetEvaluated[cause]
	}
	var ps []Problem
	for _, f := range fs {
		if f.GroupCause != nil || holdRequest(f.Cause) {
			continue
		}
		txt := f.Cause
		if f.Text != nil {
			txt = *f.Text
		}
		data := ruleProblemData{Exemplars: f.Exemplars, Value: &f.Value, HostID: f.HostId, StoreID: f.StoreId, ExecutionID: f.ExecutionId, DiskGrowth: f.DiskGrowth}
		p := Problem{Cause: f.Cause, Text: txt, Rule: f.Rule, Severity: ruleProblemSeverity(f.Rule, diskReadings[f.Subject]), RefreshText: true, RefreshData: true, Opening: openingOf(f), Data: data}
		if f.ProjectId != nil {
			p.ProjectID = *f.ProjectId
		}
		ps = append(ps, p)
	}
	database, waiting := a.store.meter.databaseTime(), waitsText(stalled)
	if err := a.store.Write(ctx, nil, []string{"problems:rules"}, func(q *Request) error {
		before, err := q.db().ProblemsSlow(q.ctx(), slowRules)
		if err != nil {
			return err
		}
		if err := problemsSyncExcept(q, "rules", ps, func(cause string) (*Problem, bool) {
			if holdRequest(cause) {
				return nil, true
			}
			if host := hostHealthProblemHost(cause); host != "" && active[host] && !healthRecovered[cause] {
				return nil, true
			}
			if host, ok := strings.CutPrefix(cause, outboxStallPrefix); ok {
				if known, observed := outboxKnown[host]; observed && !known {
					return nil, true
				}
			}
			p := holdDiskCapacityProblem(cause, active, diskReadings)
			return p, p != nil
		}); err != nil {
			return err
		}
		return setDatabaseText(q, before, database, waiting)
	}); err != nil {
		return err
	}
	passErr = errors.Join(spanErr, history.err, latencyErr, inboxBudgetErr, healthErr, diskErr, digestErr)
	rulesMu.Lock()
	rulesIncomplete = passErr != nil || spanStore == nil
	if !rulesIncomplete {
		rulesLast = time.Now()
	}
	rulesFindings = append(fs, digestFindings...)
	sort.Slice(rulesFindings, func(i, j int) bool { return rulesFindings[i].Cause < rulesFindings[j].Cause })
	rulesMu.Unlock()
	return passErr
}

// digestStateRules has a separate sync source so an unavailable digest observation
// cannot clear its Problems or interrupt the other PostgreSQL and span rules.
func digestStateRules(ctx context.Context, a *App, at time.Time) ([]contract.Finding, error) {
	var signals operationsSignals
	snapshots := map[string]string{}
	err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		signals, err = readOperationsSignals(q, at, nil)
		if err != nil {
			return err
		}
		duties, err := problemDuties(q)
		if err != nil {
			return err
		}
		for _, duty := range duties {
			if !duty.system || snapshots[duty.project] != "" {
				continue
			}
			scoped, err := readOperationsSignals(q, at, &duty.project)
			if err != nil {
				return err
			}
			snapshots[duty.project] = scoped.digest()
		}
		return nil
	})
	rulesMu.Lock()
	if err != nil {
		rulesDigests = nil
		rulesMu.Unlock()
		return nil, err
	}
	rulesDigests, rulesDigestAt = snapshots, at
	since := make(map[string]string)
	for _, f := range rulesFindings {
		since[f.Cause] = f.Since
	}
	rulesMu.Unlock()
	findings := signals.findings()
	current := make([]Problem, 0, len(findings))
	for i := range findings {
		f := &findings[i]
		f.Since = firstString(since[f.Cause], at.UTC().Format(time.RFC3339))
		if isTrendDigestRule(f.Rule) {
			continue
		}
		message := *f.Text
		if f.Rule == "activity-flood" {
			// The system Problem can be delivered into a project conversation.
			// Cross-project activity labels stay in the full-access findings.
			message = fmt.Sprintf("Activity flood: %d patterns exceed 50 rows and 25%% of system activity over 3h. See telemetry_findings for the grouped evidence.", int(f.Value))
		}
		data := ruleProblemData{Exemplars: f.Exemplars, Value: &f.Value}
		p := Problem{
			Cause: f.Cause, Rule: f.Rule, Text: message, ProjectID: deref(f.ProjectId),
			Severity:    ruleProblemSeverity(f.Rule, contract.HostDiskCapacity{}),
			RefreshText: true, RefreshData: true, Opening: openingOf(*f),
			AutoHeldTask: strings.HasPrefix(f.Cause, digestCausePrefix),
		}
		if f.Rule == ownerQuestionRule {
			data.QuestionIDs = signals.questions.questionIDs
			data.QuestionCodes = signals.questions.questionCodes
			data.Questions = signals.questions.instances
			p.PreserveDataKey = ptr("coveredQuestionIds")
		}
		if f.Rule == indexCoverageRule {
			data.IndexCoverageFirst = signals.indices.evidence
			data.IndexCoverage = signals.indices.evidence
			p.PreserveDataKey = ptr(indexCoverageFirstKey)
		}
		p.Data = data
		current = append(current, p)
	}
	err = a.store.Write(ctx, nil, []string{"problems:rules"}, func(q *Request) error {
		dispatch := a.subscriptionStalls.Load()
		stalls := dispatch.subscriptionFindings()
		runs, err := dispatch.waitingRuns(q)
		if err != nil {
			return err
		}
		observed := make([]Problem, 0, len(current)+len(stalls))
		questionsKnown := signals.questions.known
		// Recheck owner-question coverage inside the write transaction so a concurrent close
		// between the read snapshot and sync cannot be reopened by stale question IDs.
		freshQuestions, err := readOwnerQuestionSignals(q, at, nil)
		if err != nil {
			return err
		}
		questionsKnown = freshQuestions.known
		for _, p := range current {
			if p.Rule == ownerQuestionRule {
				continue
			}
			observed = append(observed, p)
		}
		if len(freshQuestions.findings) > 0 {
			f := freshQuestions.findings[0]
			f.Since = firstString(since[f.Cause], at.UTC().Format(time.RFC3339))
			data := ruleProblemData{
				Exemplars:     f.Exemplars,
				Value:         &f.Value,
				QuestionIDs:   freshQuestions.questionIDs,
				QuestionCodes: freshQuestions.questionCodes,
				Questions:     freshQuestions.instances,
			}
			observed = append(observed, Problem{
				Cause: f.Cause, Rule: f.Rule, Text: *f.Text, ProjectID: deref(f.ProjectId),
				Severity:    ruleProblemSeverity(f.Rule, contract.HostDiskCapacity{}),
				RefreshText: true, RefreshData: true, Opening: openingOf(f), AutoHeldTask: true,
				PreserveDataKey: ptr("coveredQuestionIds"), Data: data,
			})
		}
		legacy := make([]string, 0, len(stalls))
		for i := range stalls {
			f := &stalls[i]
			f.Since = firstString(since[f.Cause], at.UTC().Format(time.RFC3339))
			legacy = append(legacy, strings.TrimPrefix(f.Cause, "problem:"))
			observed = append(observed, Problem{Cause: f.Cause, Rule: f.Rule, Text: *f.Text, Severity: contract.ProblemSeverityCritical,
				RefreshText: true, RefreshData: true, Opening: openingOf(*f), Data: subscriptionStallEvidence{Name: f.Subject, Value: &f.Value, ValueIsLowerBound: f.ValueIsLowerBound, Runs: runs[f.Cause]}})
		}
		if err := problemsClose(q, legacy); err != nil {
			return err
		}
		afterCommit(q, func() { findings = append(findings, stalls...) })
		return digestProblemsSync(q, observed, signals.flowKnown, questionsKnown, dispatch != nil && !dispatch.skipped)
	})
	return findings, err
}

func ruleProblemSeverity(rule string, disk contract.HostDiskCapacity) contract.ProblemSeverity {
	switch rule {
	case "leftovers", "youtrack-stale-open", "disk-growth":
		return contract.ProblemSeverityInfo
	case flowIdleRule:
		return contract.ProblemSeverityCritical
	case diskCapacityRule:
		if disk.Warning != nil && *disk.Warning == contract.HostDiskCapacityLevelFailure {
			return contract.ProblemSeverityCritical
		}
	}
	return contract.ProblemSeverityNormal
}

// ruleProblemData: the data of a rule finding's problem (Problem.Data, problems.go, is still a map).
type ruleProblemData struct {
	Exemplars          []string                     `json:"exemplars"`
	Value              *float64                     `json:"value,omitempty"`
	HostID             *string                      `json:"hostId,omitempty"`
	StoreID            *string                      `json:"storeId,omitempty"`
	ExecutionID        *string                      `json:"executionId,omitempty"`
	QuestionIDs        []string                     `json:"questionIds,omitempty"`
	QuestionCodes      []string                     `json:"questionCodes,omitempty"`
	Questions          []ownerQuestionInstance      `json:"questions,omitempty"`
	DiskGrowth         *contract.DiskGrowthEvidence `json:"diskGrowth,omitempty"`
	IndexCoverageFirst *digestIndexEvidence         `json:"indexCoverageFirst,omitempty"`
	IndexCoverage      *digestIndexEvidence         `json:"indexCoverage,omitempty"`
}

func text(f *contract.Finding, s string) { f.Text = &s }

// problemOpening is what a rule measured when its Problem opened (data.opening): the value and what it was compared with.
type problemOpening struct {
	Value    float64  `json:"value"`
	Baseline *float64 `json:"baseline,omitempty"`
}

func openingOf(f contract.Finding) *problemOpening { return &problemOpening{f.Value, f.Baseline} }

// readOpening is nil for a Problem that has no opening value.
func readOpening(raw []byte) *problemOpening {
	var o *problemOpening
	_ = json.Unmarshal(raw, &o)
	return o
}

// slowRules are the rules whose cards say what the database does, also a card whose own rule could not run.
var slowRules = []string{"absence-pass", "latency", inboxReadBudgetRule, "work-stalled"}

const (
	databaseMark = "\n\nDatabase now:\n" // between the own text of such a card and what the database does
	pastRiseMark = "Largest rise while this card was open: "
)

// setDatabaseText writes the present answer below each open slowness card. A card judges an hour or a day and the answer ten
// minutes, so the card keeps the largest rise that its own text named (before: the cards as the last pass left them) until a
// larger one comes.
func setDatabaseText(q *Request, before []db.ProblemsSlowRow, database, waiting string) error {
	old := map[string]string{}
	for _, p := range before {
		_, old[p.ID], _ = strings.Cut(p.Text, databaseMark)
	}
	cards, err := q.db().ProblemsSlow(q.ctx(), slowRules)
	if err != nil {
		return err
	}
	_, now := largestRise(database)
	for _, p := range cards {
		own, _, _ := strings.Cut(p.Text, databaseMark)
		text := own + databaseMark + database
		if p.Rule != "work-stalled" { // its own text has the waits
			text += "\n\n" + waiting
		}
		if past, by := largestRise(old[p.ID]); by > now {
			text += "\n\n" + pastRiseMark + past
		}
		if err := q.db().ProblemSetText(q.ctx(), db.ProblemSetTextParams{ID: p.ID, Text: text}); err != nil {
			return err
		}
	}
	return nil
}

// largestRise finds the part of a card's database text, present or past, whose first statement rose the most, and by how much
// of each minute; "" and 0 for none.
func largestRise(below string) (rise string, by time.Duration) {
	for _, part := range strings.Split(below, "\n\n") {
		_, after, _ := strings.Cut(part, databaseRose)
		size, _, _ := strings.Cut(after, " ")
		if d, _ := time.ParseDuration(size); d > by {
			rise, by = part[strings.Index(part, databaseHead):], d
		}
	}
	return rise, by
}

// waitsText says who waits on whom, from the wait findings of this pass.
func waitsText(stalled []contract.Finding) string {
	var out []string
	for _, f := range stalled {
		out = append(out, "Waiting: "+cutRunes(oneLine(deref(f.Text)), 300))
	}
	if len(out) == 0 {
		return "Waiting: no wait of " + minutesText(kitBusyStallAfter) + " or longer is recorded."
	}
	return strings.Join(out, "\n")
}

// sinceOpening keeps the opening value of the stored Problem and says in the text what it was and what it is now.
func (p Problem) sinceOpening(stored []byte) Problem {
	now := p.Opening
	if p.Opening = readOpening(stored); p.Opening == nil {
		return p
	}
	if was := ruleValueText(p.Rule, p.Opening.Value); was == "" {
		return p
	} else if now == nil {
		p.Text += " At opening: " + was + "."
	} else if is := ruleValueText(p.Rule, now.Value); is != was {
		p.Text += " At opening: " + was + ". Now: " + is + "."
	}
	return p
}

// ruleValueText is a finding's value in the unit of its rule, or "" when the rule alone does not tell the unit.
func ruleValueText(rule string, v float64) string {
	switch rule {
	case "absence-host", "absence-pass", programSilentRule, "stuck", "host-outbox":
		return ruleDuration(v)
	case "latency", inboxReadBudgetRule:
		return fmt.Sprintf("%.0f ms", v)
	case "error-spike":
		return fmt.Sprintf("%.0f%%", v*100)
	case "store-fill", "disk-growth", diskCapacityRule:
		return fmt.Sprintf("%.3g GB", v/1e9)
	case "absence-store", "resource-failing", "orphan", "leftovers", "personal-output", "cleanup-failing", "unknown":
		return fmt.Sprintf("%.0f", v)
	}
	return ""
}

// ruleDuration is in minutes from two minutes on, so a refreshed text changes at most once a minute.
func ruleDuration(seconds float64) string {
	if seconds < 120 {
		return fmt.Sprintf("%d seconds", int(seconds))
	}
	return fmt.Sprintf("%d minutes", int(seconds/60))
}

var spanRule = map[string]bool{"absence-host": true, "absence-pass": true, programSilentRule: true, "error-spike": true, hostSaturationRule: true, hostCPUHogRule: true, hostSwapThrashRule: true, "disk-growth": true, "orphan": true}

// spanCause: the causes of the rules in spanRule, with the host and the two rules of cleanupSpanRules apart.
var spanCause = regexp.MustCompile(`^problem:(?:host:([^:]+):(?:silent|saturated|cpu-hog|swap-thrash|(disk-growth))|execution:[^:]+:(orphans)|absence:.+|error-spike:.+)$`)

// spanProblemHeld: the span rule of an open Problem did not run, so the Problem stays. The findings of the last pass do
// not say so after a restart. The Problem of a removed or paused host closes as usual.
func spanProblemHeld(cause string, evaluated bool, active map[string]bool) bool {
	m := spanCause.FindStringSubmatch(cause)
	return m != nil && (!evaluated || m[2]+m[3] != "") && (m[1] == "" || active[m[1]])
}

const programSilentRule = "absence-program"

// expectedPrograms are the programs beside the coordinator and its executors that report all the time on the machine where
// fleet-update runs as root: each writes a telemetry.drops reading, also when it has nothing else to tell.
var expectedPrograms = []string{"fleet-update", "gateway", "publisher"}

// silentPrograms: an expected program without a reading, also one that has none in the table. An empty answer about it says
// nothing about its health.
func silentPrograms(ctx context.Context, lag time.Duration) ([]contract.Finding, error) {
	if _, err := os.Stat(updateSpanDir); err != nil {
		return nil, nil // not that machine
	}
	const days = 7
	var rows []struct {
		Service string
		Age     float64
	}
	if err := spanStore.Query(ctx, `SELECT service AS Service, dateDiff('second', max(start), now64()) AS Age FROM span
	WHERE service IN {programs:Array(String)} AND name = 'telemetry.drops' AND start >= now64() - toIntervalDay({days:UInt32}) GROUP BY service`,
		map[string]string{"programs": clickhouseStrings(expectedPrograms), "days": strconv.Itoa(days)}, &rows); err != nil {
		return nil, err
	}
	age := map[string]float64{}
	for _, r := range rows {
		age[r.Service] = r.Age
	}
	var out []contract.Finding
	for _, program := range expectedPrograms {
		seconds, found := age[program]
		silence := ruleDuration(seconds)
		if !found {
			seconds, silence = days*24*3600, fmt.Sprintf("at least %d days", days)
		}
		if seconds-lag.Seconds() < ruleProgramSilent.Seconds() {
			continue
		}
		f := contract.Finding{Rule: programSilentRule, Subject: program, Value: seconds, Cause: "problem:absence:program." + program, Exemplars: []string{}}
		text(&f, fmt.Sprintf("Program %s has sent no telemetry for %s. Until it reports again, no recorded errors does not mean that it works.", program, silence))
		out = append(out, f)
	}
	return out, nil
}

// spanRules: absence-host, absence-pass, absence-program, error-spike and host pressure rules over the span table.
// Silence of a host is measured up to the moment the table is complete to (spanLag). history is what
// the absence-pass Problems tell of earlier runs.
func spanRules(ctx context.Context, history *passHistory) ([]contract.Finding, error) {
	lag, err := spanLag()
	if err != nil {
		return nil, err
	}
	var out []contract.Finding
	// absence-host: a host that ever sent a heartbeat and none for ruleHostSilent. Removed and paused hosts
	// are dropped in stateRules' host filter (hostsActive).
	var hosts []struct {
		HostID string
		Age    float64
	}
	if err := spanStore.Query(ctx, `SELECT host_id AS HostID, dateDiff('second', max(start), now64()) AS Age FROM span
	WHERE service = 'executor' AND name = 'host.heartbeat' GROUP BY host_id`, nil, &hosts); err != nil {
		return nil, err
	}
	for _, h := range hosts {
		if h.Age-lag.Seconds() >= ruleHostSilent.Seconds() {
			f := contract.Finding{Rule: "absence-host", Subject: h.HostID, Value: h.Age, Cause: hostSilenceCause(h.HostID), HostId: ptr(h.HostID), Exemplars: []string{}}
			text(&f, fmt.Sprintf("Host %s has sent no heartbeat for %d minutes.", h.HostID, int(h.Age/60)))
			out = append(out, f)
		}
	}
	programs, err := silentPrograms(ctx, lag)
	if err != nil {
		return nil, err
	}
	out = append(out, programs...)
	// The span table knows the passes and how long their runs take, the scheduler (passRuns) what each does now.
	var passes []struct {
		Name, TraceID     string
		ClickHouseClockUs int64
	}
	read := &contract.PayloadStorageAbsenceRead{DispatchUs: time.Now().UnixMicro()}
	err = spanStore.Query(ctx, `SELECT name AS Name, argMax(trace_id, start) AS TraceID,
	if(name = {payloadPass:String}, toUnixTimestamp64Micro(now64()), 0) AS ClickHouseClockUs FROM span
	WHERE service = 'coordinator' AND name LIKE 'pass.%' AND kind = 'pass' AND host_id = {h:String} GROUP BY name`,
		map[string]string{"h": obs.HostID, "payloadPass": obs.PayloadStoragePass}, &passes)
	read.ReturnUs, read.Ok = time.Now().UnixMicro(), err == nil
	if read.Ok {
		for _, p := range passes {
			if p.Name == obs.PayloadStoragePass {
				read.SelectedTraceId, read.ClickHouseClockUs = ptr(p.TraceID), ptr(p.ClickHouseClockUs)
				break
			}
		}
	}
	rulesMu.Lock()
	payloadStorageAbsenceRead = read
	rulesMu.Unlock()
	if err != nil {
		return nil, err
	}
	longestRuns, err := passLongestRuns(ctx, history)
	history.err = err
	for _, p := range passes {
		d, ok := passIntervals.Load(strings.TrimPrefix(p.Name, "pass."))
		if !ok || p.Name == "pass.rules" {
			continue
		}
		// A waiting pass is overdue against its interval, a running one against its own longest run of the last 7 days.
		// An open Problem keeps the longest run it was opened against, so slow runs do not become usual while it lasts.
		// A restart starts the clock anew (2026-11-24: each release opened pass.dispatch, pass.lost and pass.watch
		// questions).
		since, running, ok := passSince(strings.TrimPrefix(p.Name, "pass."))
		if !ok {
			continue
		}
		f := contract.Finding{Rule: "absence-pass", Subject: p.Name, Value: since.Seconds(), Cause: "problem:absence:" + p.Name, Exemplars: []string{p.TraceID}}
		period, longest := d.(time.Duration), longestRuns[p.Name]
		if kept := history.usual[f.Cause]; kept > 0 {
			longest = kept
		}
		limit := period.Seconds() * float64(rulePassMisses)
		if longest > 0 {
			f.Baseline = &longest
			if running {
				limit = longest
			}
		}
		if period <= 0 || f.Value < limit {
			continue
		}
		if running {
			text(&f, fmt.Sprintf("Coordinator pass %s has been running for %s.", p.Name, ruleDuration(f.Value)))
		} else {
			text(&f, fmt.Sprintf("Coordinator pass %s last completed %s ago.", p.Name, ruleDuration(f.Value)))
		}
		out = append(out, f)
	}
	// error-spike: error ratio above ruleSpikeRatio over ruleSpikeWindow with at least ruleSpikeCalls calls; client spans
	// are per server.address. Spans hosts post are grouped per host, so a spike is the reporting host's and folds into its
	// absence.
	var spikes []struct {
		Service, Name, HostID string
		Calls, Errors         uint64
		CoordinatorHTTP       uint8
		Exemplars             []string
	}
	if err := spanStore.Query(ctx, `SELECT service AS Service, if(kind = 'client', concat(name, ' ', attrs['server.address']), name) AS Name,
	(service = 'coordinator' AND kind = 'server') AS CoordinatorHTTP,
	if(service = 'coordinator', '', host_id) AS HostID, count() AS Calls, countIf(outcome = 'error') AS Errors, groupUniqArrayIf(5)(trace_id, outcome = 'error') AS Exemplars
	FROM span WHERE start >= now64() - toIntervalSecond({w:UInt32}) AND kind IN ('server', 'client', 'internal', 'pass')
	AND NOT (service = 'coordinator' AND kind = 'server' AND name = 'GET /mcp' AND attrs['http.response.status_code'] = '405')
	GROUP BY service, Name, HostID, CoordinatorHTTP HAVING Calls >= {n:UInt32} AND Errors / Calls > {r:Float64}`,
		map[string]string{"w": strconv.Itoa(int(ruleSpikeWindow.Seconds())), "n": strconv.Itoa(ruleSpikeCalls), "r": strconv.FormatFloat(ruleSpikeRatio, 'f', -1, 64)}, &spikes); err != nil {
		return nil, err
	}
	for _, s := range spikes {
		ratio := float64(s.Errors) / float64(s.Calls)
		name := cleanName(s.Name)
		cause := "problem:error-spike:" + s.Service + ":" + name
		if s.CoordinatorHTTP != 0 {
			cause = coordinatorSpikePrefix + name
		}
		where := ""
		if s.HostID != "" {
			cause, where = cause+"@"+s.HostID, " on "+s.HostID
		}
		f := contract.Finding{Rule: "error-spike", Subject: s.Service + " " + name, Value: ratio, Baseline: ptr(ruleSpikeRatio), Cause: cause, Exemplars: s.Exemplars}
		if s.HostID != "" {
			f.HostId = ptr(s.HostID)
		}
		text(&f, fmt.Sprintf("%s %s%s: %d of %d calls failed in the last %d minutes.", s.Service, name, where, s.Errors, s.Calls, int(ruleSpikeWindow.Minutes())))
		out = append(out, f)
	}
	pressure, err := readHostPressureFindings(ctx)
	if err != nil {
		return nil, err
	}
	return append(out, pressure...), nil
}

// Read the seven-day baseline from merge states. Look back into raw spans only
// for the recent exemplar traces of operations that crossed the threshold.
func requestLatencyFindings(ctx context.Context) ([]contract.Finding, bool, error) {
	if _, err := spanLag(); err != nil {
		return nil, false, fmt.Errorf("request latency: %w", err)
	}
	var rows []struct {
		Name          string
		P95, Baseline float64
		Exemplars     []string
		Ready         uint8
	}
	err := spanStore.Query(ctx, `WITH
		toStartOfMinute(now64()) AS through,
		through - INTERVAL 1 HOUR AS recent,
		recent - INTERVAL 7 DAY AS baseline_start,
		ifNull((SELECT minute FROM coordinator_request_minute ORDER BY minute LIMIT 1) <= baseline_start, 0) AS ready,
		regressed AS (
			SELECT name,
				quantileTDigestMergeIf(0.95)(duration, minute >= recent) / 1e6 AS p95_ms,
				quantileTDigestMergeIf(0.95)(duration, minute < recent) / 1e6 AS baseline_ms
			FROM coordinator_request_minute
			WHERE minute >= baseline_start AND minute < through
				AND ready
			GROUP BY name
			HAVING countMergeIf(calls, minute >= recent) >= 20
				AND countMergeIf(calls, minute < recent) > 0
				AND p95_ms > 2 * baseline_ms
				AND p95_ms > {floor:Float64}
		)
		SELECT r.name AS Name, r.p95_ms AS P95, r.baseline_ms AS Baseline,
			groupUniqArrayIf(5)(s.trace_id, s.latency_ns / 1e6 > 2 * r.baseline_ms) AS Exemplars, toUInt8(1) AS Ready
		FROM regressed AS r LEFT JOIN (
			SELECT name, trace_id, latency_ns FROM span
			WHERE service = 'coordinator' AND kind = 'server' AND outcome IN ('ok', 'error')
				AND start >= recent AND start < through
		) AS s ON s.name = r.name
		GROUP BY r.name, r.p95_ms, r.baseline_ms
		UNION ALL
		SELECT '' AS Name, 0 AS P95, 0 AS Baseline, [] AS Exemplars, toUInt8(ready) AS Ready`,
		map[string]string{"floor": strconv.Itoa(requestLatencyFloorMs)}, &rows)
	if err != nil {
		return nil, false, fmt.Errorf("request latency: %w", err)
	}
	var findings []contract.Finding
	var ready bool
	for _, row := range rows {
		// A row without a name reports coverage even when no operation regressed.
		if row.Name == "" {
			ready = row.Ready != 0
			continue
		}
		name := cleanName(row.Name)
		f := contract.Finding{Rule: "latency", Subject: "coordinator " + name, Value: row.P95,
			Baseline: &row.Baseline, Cause: requestLatencyPrefix + name, Exemplars: row.Exemplars}
		text(&f, fmt.Sprintf("Coordinator %s: last-hour p95 was %.1f ms, above twice its seven-day p95 of %.1f ms.", name, row.P95, row.Baseline))
		findings = append(findings, f)
	}
	return findings, ready, nil
}

// Read the span table by its (service, name, start) key. The general request
// rollup combines list and detail calls for questions_list.
func inboxReadBudgetFindings(ctx context.Context) ([]contract.Finding, map[string]bool, error) {
	if _, err := spanLag(); err != nil {
		return nil, nil, fmt.Errorf("inbox read budgets: %w", err)
	}
	names := make([]string, 0, len(inboxReadBudgets))
	for name := range inboxReadBudgets {
		names = append(names, "'"+name+"'")
	}
	sort.Strings(names)
	var rows []struct {
		Name      string
		Calls     uint64
		P95       float64
		Exemplars []string
	}
	err := spanStore.Query(ctx, `WITH toStartOfMinute(now64()) AS through
		SELECT name AS Name, count() AS Calls,
			quantileExact(0.95)(duration_ns) / 1e6 AS P95,
			arrayMap(x -> toString(x.2), groupArraySorted(5)((-toInt64(duration_ns), trace_id))) AS Exemplars
		FROM span
		WHERE service = 'coordinator' AND name IN {ops:Array(String)}
			AND start >= through - INTERVAL 24 HOUR AND start < through
			AND kind = 'server' AND outcome IN ('ok', 'error')
			AND (name != 'questions_list' OR attrs['fleet.questions.read'] = 'list')
		GROUP BY name`, map[string]string{"ops": "[" + strings.Join(names, ",") + "]"}, &rows)
	if err != nil {
		return nil, nil, fmt.Errorf("inbox read budgets: %w", err)
	}
	// The read worked, so an operation without calls is judged too and has no finding.
	evaluated := make(map[string]bool, len(inboxReadBudgets))
	for name := range inboxReadBudgets {
		evaluated[inboxReadBudgetPrefix+name] = true
	}
	var findings []contract.Finding
	for _, row := range rows {
		budget, ok := inboxReadBudgets[row.Name]
		if !ok {
			continue
		}
		cause := inboxReadBudgetPrefix + row.Name
		target := float64(budget.Milliseconds())
		if row.Calls < inboxReadBudgetSamples {
			if row.P95 > target {
				delete(evaluated, cause) // too few calls to open a Problem, but no sign that an open one is over
			}
			continue
		}
		if row.P95 <= target {
			continue
		}
		f := contract.Finding{Rule: inboxReadBudgetRule, Subject: "coordinator " + row.Name,
			Value: row.P95, Baseline: &target, Cause: cause, Exemplars: row.Exemplars}
		text(&f, fmt.Sprintf("The 24-hour p95 for %s was %.1f ms across %d coordinator calls, above the %.0f ms budget.", row.Name, row.P95, row.Calls, target))
		findings = append(findings, f)
	}
	return findings, evaluated, nil
}

func hostSilenceCause(id string) string { return "problem:host:" + id + ":silent" }

func intermittentHostOffline(host hostRecord, seen float64, now int64) bool {
	return host.intermittent() && (seen == 0 || float64(now)-seen >= hostStaleMs)
}

// stateRules: rules over Postgres state (store-fill, absence-store, stuck, unknown) and the host filter of the span rules.
// It also fills history for spanRules.
func stateRules(ctx context.Context, a *App, outboxKnown map[string]bool, history *passHistory) ([]contract.Finding, map[string]bool, error) {
	var out []contract.Finding
	active := map[string]bool{}
	err := a.store.Read(ctx, nil, func(q *Request) error {
		open, err := q.db().ProblemsOpenOfSource(q.ctx(), "rules")
		if err != nil {
			return err
		}
		for _, p := range open {
			if o := readOpening(p.Opening); o != nil && o.Baseline != nil && strings.HasPrefix(p.Cause, "problem:absence:") {
				history.usual[p.Cause] = *o.Baseline
			}
		}
		cards, err := q.db().RulesPassCards(q.ctx())
		if err != nil {
			return err
		}
		for _, c := range cards {
			history.passes = append(history.passes, c.Pass)
			history.opened = append(history.opened, strconv.FormatInt(c.OpenedUs, 10))
			history.closed = append(history.closed, strconv.FormatInt(c.ClosedUs, 10))
		}
		stores, err := q.db().RulesStoresDown(q.ctx(), ruleStoreAbsent.Seconds())
		if err != nil {
			return err
		}
		bytes := func(v *int64) float64 {
			if v == nil {
				return 0
			}
			return float64(*v)
		}
		for _, s := range stores {
			id, host := s.ID, s.HostID
			// A brief miss is no Problem. Sole copies are unreadable meanwhile, so they raise at once.
			if s.State == "unreachable" && s.SoleCopies == 0 && !s.Lasting {
				continue
			}
			f := contract.Finding{Subject: id, StoreId: ptr(id), HostId: ptr(host), Exemplars: []string{}}
			if s.State == "full" {
				f.Rule, f.Cause = "store-fill", "problem:store:"+id+":fill"
				f.Value = bytes(s.CapacityBytes) // capacity left (store observe), compared with the warning level
				f.Baseline = ptr(bytes(s.FreeSpaceWarningBytes))
				text(&f, fmt.Sprintf("Store %s on %s has less free space than its warning level.", id, host))
			} else {
				f.Rule, f.Cause = "absence-store", "problem:store:"+id+":offline"
				f.Value = float64(s.SoleCopies)
				noun := "artifacts"
				if s.SoleCopies == 1 {
					noun = "artifact"
				}
				text(&f, fmt.Sprintf("Store %s on %s has not reported as reachable (%d sole-copy %s).", id, host, s.SoleCopies, noun))
			}
			out = append(out, f)
		}
		stuck, err := q.db().RulesStuckExecutions(q.ctx(), ruleStuck.Seconds())
		if err != nil {
			return err
		}
		idle := map[string]bool{}
		for _, s := range stuck {
			idle[s.ID] = s.Idle >= ruleStuck.Seconds()
		}
		for _, s := range stuck {
			// A step is the same work as its run; any other child is work of its own.
			if !idle[s.ID] || s.Kind == "pipeline_step" && idle[deref(s.ParentExecutionID)] {
				continue
			}
			id := s.ID
			f := contract.Finding{Rule: "stuck", Subject: id, Value: s.Idle, Cause: "problem:execution:" + id + ":stuck", ExecutionId: ptr(id), Exemplars: []string{}}
			if h := deref(s.HostID); h != "" {
				f.HostId = ptr(h)
			}
			if p := deref(s.ProjectID); p != "" {
				f.ProjectId = ptr(p)
			}
			text(&f, fmt.Sprintf("Execution %s has shown no activity for %d minutes.", id, int(s.Idle/60)))
			out = append(out, f)
		}
		// resource-failing: resource work whose retry pause reached its maximum (work_kit.go): an execution's work, a
		// project build or a metadata repair. One system question names them; it closes once they succeed.
		failing, err := q.db().RulesResourceFailing(q.ctx(), int32(kitFailingAttempts()))
		if err != nil {
			return err
		}
		items := append([]string{}, failing...)
		if len(items) > 0 {
			f := contract.Finding{Rule: "resource-failing", Subject: "resource processor", Value: float64(len(items)), Cause: "problem:resource:failing", Exemplars: []string{}}
			noun := "items"
			if len(items) == 1 {
				noun = "item"
			}
			text(&f, fmt.Sprintf("Resource processing keeps failing for %d %s (%s). Retry pauses are up to %s.", len(items), noun, strings.Join(items, ", "), kitRetryEvery()))
			out = append(out, f)
		}
		// Hosts the span rules may name: not removed, intake not paused.
		hosts, err := q.db().DispatchableHostIDs(q.ctx())
		if err != nil {
			return err
		}
		for _, h := range hosts {
			active[h] = true
		}
		observations, err := q.db().RulesHostOutboxes(q.ctx())
		if err != nil {
			return err
		}
		configured, err := hostsLive(q)
		if err != nil {
			return err
		}
		history.hostSilence = map[string]bool{}
		if slices.ContainsFunc(configured, hostRecord.intermittent) {
			rows, err := q.db().RunningByHostHarness(q.ctx())
			if err != nil {
				return err
			}
			running := make(map[string]bool, len(rows))
			for _, row := range rows {
				running[row.HostID] = running[row.HostID] || row.N > 0
			}
			seen := make(map[string]float64, len(observations))
			for _, row := range observations {
				seen[row.ID] = timeMs(row.LastSeenAt)
			}
			now := nowMs()
			for _, host := range configured {
				if intermittentHostOffline(host, q.app.effectiveHostSeen(host.ID, seen[host.ID]), now) {
					history.hostSilence[hostSilenceCause(host.ID)] = running[host.ID]
				}
			}
		}
		for _, row := range observations {
			var outbox contract.OutboxSnapshot
			known := row.Outbox != "" && json.Unmarshal([]byte(row.Outbox), &outbox) == nil && outbox.Executions != nil
			outboxKnown[row.ID] = known
			var finding *contract.Finding
			if known {
				finding = outboxStallFinding(row.ID, outbox.Oldest)
			}
			if row.ReportedAt != nil {
				var diagnosis contract.HostDiagnosis
				if json.Unmarshal(row.Diagnosis, &diagnosis) == nil {
					completeAt, _ := time.Parse(time.RFC3339Nano, row.LastCompleteOutboxAt)
					if known && row.LastSeenAt != nil {
						completeAt = *row.LastSeenAt
					}
					useAge := completeAt.IsZero() || !row.ReportedAt.Before(completeAt)
					finding = outboxDiagnosisFinding(row.ID, finding, diagnosis, useAge, time.Since(*row.ReportedAt))
				}
			}
			if finding != nil {
				out = append(out, *finding)
			}
		}
		return nil
	})
	// unknown: spans were lost within ruleDroppedFor; the question stays while losses go on.
	if spanWriter != nil {
		if loss := spanWriter.Loss(); !loss.LastAt.IsZero() && time.Since(loss.LastAt) < ruleDroppedFor {
			f := contract.Finding{Rule: "unknown", Subject: "dropped-spans", Value: float64(loss.Dropped()), Cause: "problem:unknown:dropped-spans", Exemplars: []string{}}
			text(&f, fmt.Sprintf("Telemetry lost spans (%d in all); the last loss was at %s.", loss.Dropped(), loss.LastAt.UTC().Format(time.RFC3339)))
			out = append(out, f)
		}
	}
	return out, active, err
}

func outboxStallFinding(host string, row *contract.OutboxOldest) *contract.Finding {
	if row == nil || row.AgeMs < outboxStallAge.Milliseconds() {
		return nil
	}
	f := newOutboxFinding(host)
	f.Value = float64(row.AgeMs) / 1000
	text(&f, fmt.Sprintf("Host %s outbox is delayed. Oldest row %s is %s old. Failed attempts %d. Last error %s.",
		host, row.Route, (time.Duration(row.AgeMs)*time.Millisecond).Round(time.Second),
		row.Attempts, firstString(deref(row.LastError), "unobserved")))
	return &f
}

func newOutboxFinding(host string) contract.Finding {
	return contract.Finding{Rule: "host-outbox", Cause: outboxStallPrefix + host, Subject: host, HostId: &host, Exemplars: []string{}}
}

func outboxDiagnosisFinding(host string, finding *contract.Finding, report contract.HostDiagnosis, useAge bool, sinceReport time.Duration) *contract.Finding {
	var details []string
	if finding != nil {
		details = append(details, deref(finding.Text))
	}
	age := time.Duration(0)
	if oldest := report.Outbox.OldestAt; useAge && report.Outbox.Rows > 0 && oldest != nil && *oldest > 0 && *oldest < report.At {
		age = time.Duration(report.At-*oldest) * time.Millisecond
		if finding == nil && age > time.Hour {
			details = append(details, fmt.Sprintf("Host %s outbox diagnosis observed an oldest queued row aged %s.", host, age.Round(time.Second)))
		}
	}
	for _, row := range report.OutboxFailed {
		if row.At <= 0 || row.At > report.At || report.At-row.At+max(sinceReport, 0).Milliseconds() >= (24*time.Hour).Milliseconds() ||
			!strings.HasPrefix(row.Reason, contract.OutboxSetAsideReasonPrefix) {
			continue
		}
		subject := row.Route
		if execution := deref(row.ExecutionId); execution != "" {
			subject += " for execution " + execution
		}
		details = append(details, fmt.Sprintf("Host %s set aside %s. %s", host, subject, row.Reason))
	}
	if len(details) == 0 {
		return nil
	}
	if finding == nil {
		f := newOutboxFinding(host)
		f.Value = age.Seconds()
		finding = &f
	}
	text(finding, strings.Join(details, "\n"))
	return finding
}

// cleanName: an operation name (and a client span's server.address) as it goes into a cause and a question: the span
// name character set (ASCII letters, digits and " _.:/{}@+-"), others replaced by "_", at most 120 bytes.
func cleanName(s string) string {
	b := []byte(s)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(" _.:/{}@+-", c) >= 0) {
			b[i] = '_'
		}
	}
	if len(b) > 120 {
		b = b[:120]
	}
	return string(b)
}

// groupFindings (Alertmanager-style inhibition): findings on a removed or paused host are dropped
// except for silence on an offline intermittent host with work in progress. A silent host absorbs
// other findings on that host. Recorded waits absorb findings for their runs and passes. Causes are unique.
func groupFindings(fs []contract.Finding, active map[string]bool, waits map[string]string, hostSilence map[string]bool) []contract.Finding {
	silent, seen := map[string]string{}, map[string]bool{}
	var kept []contract.Finding
	for _, f := range fs {
		alert, offline := hostSilence[f.Cause]
		if seen[f.Cause] || (offline && !alert) ||
			(!offline && f.HostId != nil && f.Rule != "stuck" && f.Rule != "host-outbox" && f.StoreId == nil && !active[*f.HostId]) {
			continue
		}
		seen[f.Cause] = true
		kept = append(kept, f)
		if f.Rule == "absence-host" {
			silent[*f.HostId] = f.Cause
		}
	}
	for i := range kept {
		if f := &kept[i]; f.HostId != nil && f.Rule != "absence-host" && f.Rule != "absence-store" && silent[*f.HostId] != "" {
			f.GroupCause = ptr(silent[*f.HostId])
		} else if f.Rule == "stuck" || f.Rule == "absence-pass" {
			run, _, _ := strings.Cut(f.Subject, ":step:") // a step waits with its run
			if cause := waits[run]; cause != "" {
				f.GroupCause = &cause
			}
		}
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].Cause < kept[j].Cause })
	return kept
}

func telemetryFindings(q *Request, r *contract.TelemetryFindingsRequest) (contract.TelemetryFindingsReply, error) {
	out := contract.TelemetryFindingsReply{Findings: []contract.Finding{}}
	if r.ProjectId == nil && fullAccess(q.person) {
		out.DatabaseTime = ptr(q.app.store.meter.databaseTime())
	}
	rulesMu.Lock()
	defer rulesMu.Unlock()
	out.Stale = ptr(rulesIncomplete || rulesLast.IsZero() || time.Since(rulesLast) > telemetryStale)
	if !rulesLast.IsZero() {
		out.RulesLastRun = ptr(rulesLast.UTC().Format(time.RFC3339))
	}
	full := fullAccess(q.person)
	for _, f := range rulesFindings {
		if r.ProjectId != nil && (f.ProjectId == nil || *f.ProjectId != *r.ProjectId) {
			continue
		}
		// System findings need full access; project findings the project grant.
		if !full && (f.ProjectId == nil || !mayAccessProjectID(q.person, *f.ProjectId)) {
			continue
		}
		out.Findings = append(out.Findings, f)
	}
	return out, nil
}

// passHistory: the longest run that each open absence-pass Problem was opened against, by cause, and when each such Problem
// of the last 7 days was open (Unix microseconds, one entry per opening in the three lists).
type passHistory struct {
	hostSilence            map[string]bool // silence cause of an offline intermittent host, true when work is in progress
	usual                  map[string]float64
	passes, opened, closed []string
	err                    error // the longest runs could not be read: absence-pass judges by the interval, the other rules as usual
}

// passLongestRuns is the longest run of each pass in the last 7 days, in seconds. A run that a release cut short does not
// count, nor does one with a Problem of its own: a hung run is not how long the pass usually takes, also after its Problem
// has closed. It is a read of its own, so its failure stops no other rule.
func passLongestRuns(ctx context.Context, history *passHistory) (map[string]float64, error) {
	var rows []struct {
		Name    string
		Longest float64
	}
	if err := spanStore.Query(ctx, `SELECT name AS Name, max(duration_ns) / 1e9 AS Longest FROM span
	WHERE service = 'coordinator' AND name LIKE 'pass.%' AND kind = 'pass' AND host_id = {h:String}
		AND start >= now64() - INTERVAL 7 DAY AND outcome != 'cancelled'
		AND NOT arrayExists((pass, opened, closed) -> pass = name AND toUnixTimestamp64Micro(start) <= closed
			AND toUnixTimestamp64Micro(start) + toInt64(intDiv(duration_ns, 1000)) >= opened,
			{passes:Array(String)}, {opened:Array(Int64)}, {closed:Array(Int64)})
	GROUP BY name`, map[string]string{"h": obs.HostID, "passes": clickhouseStrings(history.passes),
		"opened": "[" + strings.Join(history.opened, ",") + "]", "closed": "[" + strings.Join(history.closed, ",") + "]"}, &rows); err != nil {
		return nil, fmt.Errorf("longest pass runs: %w", err)
	}
	longest := make(map[string]float64, len(rows))
	for _, r := range rows {
		longest[r.Name] = r.Longest
	}
	return longest, nil
}

// readPassLastEnds is when each pass's last run ended, from its spans; everyWake reads it once after a start.
func readPassLastEnds(ctx context.Context) (map[string]time.Time, error) {
	if spanStore == nil {
		return nil, nil
	}
	var rows []struct {
		Name string
		Idle float64
	}
	if err := spanStore.Query(ctx, `SELECT name AS Name,
	(toUnixTimestamp64Micro(now64()) - max(toUnixTimestamp64Micro(start) + toInt64(intDiv(duration_ns, 1000)))) / 1e6 AS Idle FROM span
	WHERE service = 'coordinator' AND name LIKE 'pass.%' AND kind = 'pass' AND host_id = {h:String}
		AND start >= now64() - INTERVAL 2 DAY AND outcome != 'cancelled' GROUP BY name`, map[string]string{"h": obs.HostID}, &rows); err != nil {
		return nil, fmt.Errorf("last pass runs: %w", err)
	}
	ends := make(map[string]time.Time, len(rows))
	for _, r := range rows {
		ends[r.Name] = time.Now().Add(-time.Duration(r.Idle * float64(time.Second)))
	}
	return ends, nil
}

// passRuns is the scheduler's own record of each pass: whether a run is in progress, and when that run started or the last
// one ended (the pass was registered). everyWake writes it; the absence-pass rule reads it.
var passRuns = struct {
	sync.Mutex
	m map[string]passRun
}{m: map[string]passRun{}}

type passRun struct {
	running bool
	at      time.Time
}

// passSet records a run starting (running) or ending; the first call also registers the pass.
func passSet(name string, running bool) {
	passRuns.Lock()
	passRuns.m[name] = passRun{running, time.Now()}
	passRuns.Unlock()
}

// passSince is how long the pass has been in its state (running or idle); false before it is registered.
func passSince(name string) (since time.Duration, running, ok bool) {
	passRuns.Lock()
	defer passRuns.Unlock()
	r, ok := passRuns.m[name]
	return time.Since(r.at), r.running, ok
}
