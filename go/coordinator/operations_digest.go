package main

import (
	"fmt"
	"log"
	"strings"
	"time"
	"unicode/utf8"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	digestCausePrefix     = "problem:digest:"
	indexCoverageRule     = "indices-coverage-gap"
	indexCoverageFirstKey = "indexCoverageFirst"
	indexCoverageKey      = "indexCoverage"
	staleYoutrackRule     = "youtrack-stale-open"
	staleYoutrackCause    = digestCausePrefix + staleYoutrackRule
)

type operationsSignals struct {
	activity []db.RulesActivityGroupsRow
	clusters []db.ProblemStuckClustersRow
	youtrack []db.RulesStaleYoutrackRow
	indices  digestIndices
	flow     db.RulesFlowRow
	// flowKnown is false when the flow read failed: the other digest rules still run.
	flowKnown        bool
	receipts         []db.RulesFlowReceiptRatesRow
	receiptsKnown    bool
	readerWatch      []db.RulesReaderWatchRow
	readerWatchKnown bool
	questions        ownerQuestionSignals
}

type digestIndices struct {
	completed, leadOutsideWindow, leadRows, covered int
	usd, unattributed, postSiteUSD                  float64
	partial                                         bool
	evidence                                        *digestIndexEvidence
}

type digestIndexEvidence struct {
	Scope           string                    `json:"scope"`
	AsOf            time.Time                 `json:"asOf"`
	From            time.Time                 `json:"completionAndLeadFrom"`
	WasteFrom       time.Time                 `json:"wasteFrom"`
	WasteTo         time.Time                 `json:"wasteToExclusive"`
	Completed       int                       `json:"completed"`
	LeadEligible    int                       `json:"leadEligible"`
	LeadCovered     int                       `json:"leadCovered"`
	LeadRows        int                       `json:"leadRows"`
	LeadExclusions  map[string]map[string]int `json:"leadExclusionsByMilestone"`
	LeadExamples    []digestLeadExclusion     `json:"leadExclusionExamples"`
	KnownUSD        float64                   `json:"knownUsd"`
	UnattributedUSD float64                   `json:"unattributedUsd"`
	PostSiteUSD     float64                   `json:"postSiteUsd"`
	Partial         bool                      `json:"partial"`
	WasteHours      []digestWasteHour         `json:"wasteHours"`
}

type digestLeadExclusion struct {
	TaskCode    *string   `json:"taskCode,omitempty"`
	CompletedAt time.Time `json:"completedAt"`
	Milestone   string    `json:"milestone"`
	MilestoneAt time.Time `json:"milestoneAt"`
	Reason      string    `json:"reason"`
}

type digestWasteHour struct {
	From                          time.Time `json:"from"`
	KnownUSD                      float64   `json:"knownUsd"`
	UnattributedUSD               float64   `json:"unattributedUsd"`
	PostSiteUSD                   float64   `json:"postSiteUsd"`
	UnattributedRunHours          int64     `json:"unattributedRunHours"`
	TimingOrAllocationGapRunHours int64     `json:"timingOrAllocationGapRunHours"`
	PricingGapRunHours            int64     `json:"pricingGapRunHours"`
	ReleaseCoverageGap            string    `json:"releaseCoverageGap,omitempty"`
	SpendOutsideFleet             bool      `json:"spendOutsideFleet"`
}

func readOperationsSignals(q *Request, at time.Time, project *string) (operationsSignals, error) {
	var out operationsSignals
	d := q.db()
	ctx := q.ctx()
	var err error
	out.activity, err = d.RulesActivityGroups(ctx, db.RulesActivityGroupsParams{ObservedAt: tstz(at), ProjectID: project})
	if err != nil {
		return out, fmt.Errorf("activity digest: %w", err)
	}
	out.youtrack, err = d.RulesStaleYoutrack(ctx, db.RulesStaleYoutrackParams{ObservedAt: tstz(at), ProjectID: project})
	if err != nil {
		return out, fmt.Errorf("YouTrack digest: %w", err)
	}
	if project != nil {
		out.clusters, err = d.ProblemStuckClusters(ctx, db.ProblemStuckClustersParams{ObservedAt: tstz(at), ProjectID: project})
		if err != nil {
			return out, fmt.Errorf("stuck digest: %w", err)
		}
	}
	out.flow, out.flowKnown, err = readDigestSignal(q, "flow", func() (db.RulesFlowRow, error) {
		return d.RulesFlow(ctx, db.RulesFlowParams{ObservedAt: tstz(at), ProjectID: project})
	})
	if err != nil {
		return out, err
	}
	out.receipts, out.receiptsKnown, err = readDigestSignal(q, "flow receipt rates", func() ([]db.RulesFlowReceiptRatesRow, error) {
		return readFlowReceiptRates(q, at.Add(-24*time.Hour), at, project)
	})
	if err != nil {
		return out, err
	}
	out.questions, err = readOwnerQuestionSignals(q, at, project)
	if err != nil {
		return out, err
	}
	out.readerWatch, out.readerWatchKnown, err = readDigestSignal(q, "reader watch", func() ([]db.RulesReaderWatchRow, error) {
		return d.RulesReaderWatch(ctx, project)
	})
	if err != nil {
		return out, err
	}
	if project != nil && out.readerWatchKnown {
		for _, row := range out.readerWatch {
			if !row.HasProjectCounts {
				out.readerWatchKnown = false
				break
			}
		}
	}
	out.indices, err = readDigestIndices(q, at, project)
	return out, err
}

// A failed observation leaves the transaction usable for the other digest rules.
func readDigestSignal[T any](q *Request, name string, read func() (T, error)) (T, bool, error) {
	var zero T
	if err := exec(q, "SAVEPOINT digest_signal"); err != nil {
		return zero, false, err
	}
	value, err := read()
	if err != nil {
		log.Printf("rules: %s read: %v", name, err)
		if rollbackErr := exec(q, "ROLLBACK TO SAVEPOINT digest_signal"); rollbackErr != nil {
			return zero, false, fmt.Errorf("%s digest: %w", name, rollbackErr)
		}
	}
	if releaseErr := exec(q, "RELEASE SAVEPOINT digest_signal"); releaseErr != nil {
		return zero, false, fmt.Errorf("%s digest: %w", name, releaseErr)
	}
	return value, err == nil, nil
}

func readDigestIndices(q *Request, at time.Time, project *string) (digestIndices, error) {
	var indices digestIndices
	at = at.UTC().Truncate(time.Microsecond)
	d, ctx := q.db(), q.ctx()
	ids, err := d.RulesCompletedTasks(ctx, db.RulesCompletedTasksParams{ObservedAt: tstz(at), ProjectID: project})
	if err != nil || len(ids) == 0 {
		return indices, err
	}
	indices.completed = len(ids)
	from := at.Add(-6 * time.Hour)
	// Live Waste reads hourly buckets. Include the hour containing each edge.
	wasteFrom, wasteTo := from.Truncate(time.Hour), at.Truncate(time.Hour).Add(time.Hour)
	leadParams := db.LiveLeadTasksParams{WinFrom: from, WinTo: at, ProjectID: project, ExplainTaskIds: ids}
	if project == nil {
		indices.evidence = &digestIndexEvidence{
			Scope: "system", AsOf: at, From: from, WasteFrom: wasteFrom, WasteTo: wasteTo,
			Completed: len(ids), LeadExclusions: map[string]map[string]int{},
			LeadExamples: []digestLeadExclusion{}, WasteHours: []digestWasteHour{},
		}
	}
	lead, err := d.LiveLeadTasks(ctx, leadParams)
	if err != nil {
		return indices, err
	}
	completed := make(map[string]bool, len(ids))
	for _, id := range ids {
		completed[id] = true
	}
	for _, row := range lead {
		if row.Exclusion != "" {
			switch row.Exclusion {
			case "before_window", "at_or_after_window_end":
				indices.leadOutsideWindow++
			}
			if indices.evidence != nil {
				indices.evidence.addLeadExclusion(row)
			}
			continue
		}
		indices.leadRows++
		if completed[row.TaskID] {
			indices.covered++
		}
	}
	spend, err := d.LiveWasteSpend(ctx, db.LiveWasteSpendParams{
		WinFrom: wasteFrom, WinTo: wasteTo, ProjectID: project, TaskIds: ids,
	})
	if err != nil {
		return indices, err
	}
	for _, row := range spend {
		indices.usd += row.Usd
		indices.postSiteUSD += row.PostSiteUsd
		if row.Category == "unattributed" {
			indices.unattributed += row.Usd
		}
		indices.partial = indices.partial || row.IncompleteRuns > 0
	}
	if indices.evidence != nil && indices.coverageGap() {
		indices.captureWasteEvidence(q, spend)
	}
	return indices, nil
}

func (e *digestIndexEvidence) addLeadExclusion(row db.LiveLeadTasksRow) {
	if e.LeadExclusions[row.Milestone] == nil {
		e.LeadExclusions[row.Milestone] = map[string]int{}
	}
	e.LeadExclusions[row.Milestone][row.Exclusion]++
	if len(e.LeadExamples) < 5 {
		e.LeadExamples = append(e.LeadExamples, digestLeadExclusion{
			TaskCode: row.TaskCode, CompletedAt: row.CompletedAt.UTC(), Milestone: row.Milestone,
			MilestoneAt: row.MilestoneAt.UTC(), Reason: row.Exclusion,
		})
	}
}

func (i digestIndices) captureWasteEvidence(q *Request, spend []db.LiveWasteSpendRow) {
	e := i.evidence
	e.LeadRows, e.LeadCovered = i.leadRows, i.covered
	e.LeadEligible = i.completed - i.leadOutsideWindow
	e.KnownUSD, e.UnattributedUSD, e.Partial = i.usd, i.unattributed, i.partial
	e.PostSiteUSD = i.postSiteUSD
	if len(spend) == 0 {
		return
	}
	releases, releaseErr := readDigestReleaseCoverage(q)
	for _, row := range spend {
		hour := row.HourAt.UTC()
		last := len(e.WasteHours) - 1
		if last < 0 || !e.WasteHours[last].From.Equal(hour) {
			_, reason := releases.during(hour)
			if releaseErr != nil {
				reason = "Release coverage read unavailable"
			}
			e.WasteHours = append(e.WasteHours, digestWasteHour{From: hour, ReleaseCoverageGap: reason})
			last++
		}
		bucket := &e.WasteHours[last]
		bucket.KnownUSD += row.Usd
		bucket.PostSiteUSD += row.PostSiteUsd
		if row.Category == "unattributed" {
			bucket.UnattributedUSD += row.Usd
			bucket.UnattributedRunHours += row.RunCount
		}
		bucket.TimingOrAllocationGapRunHours += row.TimingGapRuns
		bucket.PricingGapRunHours += row.PricingGapRuns
		bucket.SpendOutsideFleet = bucket.SpendOutsideFleet || row.ExternalSpend
	}
}

// Supplement the alert from the same snapshot. A release coverage read
// failure must leave the spend-based rule usable.
func readDigestReleaseCoverage(q *Request) (liveReleaseCoverage, error) {
	if err := exec(q, "SAVEPOINT digest_release_coverage"); err != nil {
		return liveReleaseCoverage{}, err
	}
	releases, err := readLiveReleaseCoverage(q)
	if err != nil {
		if rollbackErr := exec(q, "ROLLBACK TO SAVEPOINT digest_release_coverage"); rollbackErr != nil {
			return releases, rollbackErr
		}
	}
	if releaseErr := exec(q, "RELEASE SAVEPOINT digest_release_coverage"); releaseErr != nil {
		return releases, releaseErr
	}
	return releases, err
}

func (i digestIndices) coverageGap() bool {
	eligibleUSD := i.usd - i.postSiteUSD
	return (i.completed > i.leadOutsideWindow && i.covered == 0) ||
		(eligibleUSD > 0 && (i.unattributed-i.postSiteUSD)/eligibleUSD > 0.20)
}

func (s operationsSignals) findings() []contract.Finding {
	var out []contract.Finding
	add := func(kind, message string, value float64) {
		out = append(out, contract.Finding{
			Rule: kind, Subject: kind, Value: value, Cause: digestCausePrefix + kind,
			Text: &message, Exemplars: []string{},
		})
	}
	var floods []string
	for _, row := range s.activity {
		if row.Flood {
			floods = append(floods, fmt.Sprintf("%s (%d of %d rows, %.1f%%)", digestActivityName(row), row.N, row.Total, 100*float64(row.N)/float64(row.Total)))
		}
	}
	if len(floods) > 0 {
		add("activity-flood", "Activity patterns over both thresholds in the last 3h: "+strings.Join(floods, ", ")+".", float64(len(floods)))
	}
	i := s.indices
	if i.coverageGap() {
		add(indexCoverageRule, "Live indices over the last 6h: "+i.summary()+".",
			float64(i.completed))
	}
	for _, row := range s.youtrack {
		labels := strings.Join(row.Labels, ", ")
		if remaining := row.Total - int64(len(row.Labels)); remaining > 0 {
			labels += fmt.Sprintf(" and %d more", remaining)
		}
		message := fmt.Sprintf("YouTrack issues without confirmed resolution more than 24h after task completion or cancellation (%d): %s.", row.Total, labels)
		out = append(out, contract.Finding{
			Rule: staleYoutrackRule, Subject: row.ProjectID, ProjectId: &row.ProjectID,
			Value: float64(row.Total), Cause: staleYoutrackCause + ":" + row.ProjectID,
			Text: &message, Exemplars: []string{},
		})
	}
	if s.flowKnown {
		for _, f := range flowFindings(s.flow) {
			add(f.rule, f.text, f.value)
		}
	}
	return append(out, s.questions.findings...)
}

func (i digestIndices) summary() string {
	waste := digestPercent(i.usd-i.unattributed, i.usd-i.postSiteUSD)
	if i.partial {
		waste += " (partial)"
	}
	eligible := i.completed - i.leadOutsideWindow
	return fmt.Sprintf("Lead coverage %s (%d/%d eligible completions, %d Live Lead rows), Waste coverage %s",
		digestPercent(float64(i.covered), float64(eligible)), i.covered, eligible, i.leadRows, waste)
}

func digestPercent(covered, total float64) string {
	if total <= 0 {
		return "unknown"
	}
	return fmt.Sprintf("%.1f%%", 100*covered/total)
}

// Keep each value on one line and truncate at a UTF-8 boundary.
func digestLabel(value string, limit int) string {
	value = strings.Join(strings.Fields(value), " ")
	if len(value) <= limit {
		return value
	}
	end := limit - len("…")
	for !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end] + "…"
}

func digestActivityName(row db.RulesActivityGroupsRow) string {
	return fmt.Sprintf("%s / %s / %s", digestLabel(row.Kind, 18), digestLabel(row.GroupKey, 28), digestLabel(row.Title, 48))
}

func (s operationsSignals) digest() string {
	var activity []string
	for _, row := range s.activity {
		activity = append(activity, fmt.Sprintf("%s ×%d", digestActivityName(row), row.N))
	}
	var victims int64
	for _, cluster := range s.clusters {
		victims += cluster.Victims
	}
	var staleYoutrack int64
	for _, row := range s.youtrack {
		staleYoutrack += row.Total
	}
	digest := fmt.Sprintf("Fleet operations digest\nActivity 3h: %s\nIndices 6h: %s\nFlow 24h: %s, %s\nStale YouTrack: %d\nStuck: %d clusters, %d victims",
		firstString(strings.Join(activity, ", "), "no activity"), s.indices.summary(), s.flowSummary(), s.receiptSummary(), staleYoutrack, len(s.clusters), victims)
	rw := s.readerWatchSummary()
	qBudget := max(950-len(digest)-1-(len(rw)+1), 0)
	digest += "\n" + s.questions.summary(qBudget) + "\n" + rw
	for idx, cluster := range s.clusters {
		line := fmt.Sprintf("\n%s %s: %s ×%d (%s)", digestLabel(firstString(cluster.Project, "system"), 24),
			digestLabel(cluster.Source, 24), digestLabel(cluster.Reason, 64), cluster.Victims, clusterExamples(cluster.Examples))
		if len(digest)+len(line) >= 950 {
			digest += fmt.Sprintf("\n%d more clusters", len(s.clusters)-idx)
			break
		}
		digest += line
	}
	return digest
}

func (s operationsSignals) readerWatchSummary() string {
	if !s.readerWatchKnown {
		return "Reader watch: unknown"
	}
	if len(s.readerWatch) == 0 {
		return "Reader watch: 0 misses"
	}
	var total int32
	parts := make([]string, 0, len(s.readerWatch))
	for _, row := range s.readerWatch {
		total += row.Count
		reason := firstString(row.Reason, strings.TrimPrefix(row.Cause, readerUnavailablePrefix))
		parts = append(parts, fmt.Sprintf("%s ×%d", reason, row.Count))
	}
	return fmt.Sprintf("Reader watch: %d waiting (%s)", total, strings.Join(parts, ", "))
}

// Unknown observations keep their open Problems and break the sequence of clean passes.
func digestProblemsSync(q *Request, current []Problem, flowKnown, questionsKnown, dispatchComplete bool) error {
	isSubscription := func(cause string) bool { return strings.HasPrefix(cause, subscriptionStallPrefix) }
	return problemsSyncObserved(q, "digest-rules", current, func(p db.ProblemsOpenOfSourceRow) (*Problem, bool, error) {
		if !dispatchComplete && isSubscription(p.Cause) {
			open, err := q.db().ProblemGet(q.ctx(), p.ID)
			if err != nil {
				return nil, true, err
			}
			return unknownSubscriptionStall(open), true, nil
		}
		return nil, !flowKnown && strings.HasPrefix(p.Cause, digestCausePrefix+"flow-") ||
			!questionsKnown && (p.Cause == ownerQuestionCause || strings.HasPrefix(p.Cause, ownerQuestionCause+":")), nil
	})
}

func clusterExamples(seqs []int64) string {
	codes := make([]string, 0, len(seqs))
	for _, seq := range seqs {
		codes = append(codes, problemCode(seq))
	}
	return strings.Join(codes, ", ")
}

// The snapshot matches the project visibility of the retained bot message.
func botOperationsDigest(b *botFull) string {
	duty := b.Settings.Duty
	if duty == nil || duty.Problems == nil || duty.Problems.System == nil || !*duty.Problems.System {
		return ""
	}
	rulesMu.Lock()
	defer rulesMu.Unlock()
	digest := rulesDigests[b.ProjectId]
	if digest == "" || time.Since(rulesDigestAt) > telemetryStale {
		return "Fleet operations digest: unknown (rules snapshot unavailable or stale)."
	}
	return digest
}
