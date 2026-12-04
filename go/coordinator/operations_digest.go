package main

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"fleet/contract"
	"fleet/coordinator/db"
)

const digestCausePrefix = "problem:digest:"

type operationsSignals struct {
	activity []db.RulesActivityGroupsRow
	clusters []db.ProblemStuckClustersRow
	youtrack int64
	indices  digestIndices
}

type digestIndices struct {
	completed, leadRows, covered int
	usd, unattributed            float64
	partial                      bool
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
	out.indices, err = readDigestIndices(q, at, project)
	return out, err
}

func readDigestIndices(q *Request, at time.Time, project *string) (digestIndices, error) {
	var indices digestIndices
	d, ctx := q.db(), q.ctx()
	ids, err := d.RulesCompletedTasks(ctx, db.RulesCompletedTasksParams{ObservedAt: tstz(at), ProjectID: project})
	if err != nil || len(ids) == 0 {
		return indices, err
	}
	indices.completed = len(ids)
	from := at.Add(-6 * time.Hour)
	lead, err := d.LiveLeadTasks(ctx, db.LiveLeadTasksParams{WinFrom: from, WinTo: at, ProjectID: project})
	if err != nil {
		return indices, err
	}
	completed := make(map[string]bool, len(ids))
	for _, id := range ids {
		completed[id] = true
	}
	indices.leadRows = len(lead)
	for _, row := range lead {
		if completed[row.TaskID] {
			indices.covered++
		}
	}
	// LiveWasteSpend reads hourly buckets. Include both edge hours to retain spend
	// already observed for the exact set of recently completed tasks.
	spend, err := d.LiveWasteSpend(ctx, db.LiveWasteSpendParams{
		WinFrom: from.Truncate(time.Hour), WinTo: at.Truncate(time.Hour).Add(time.Hour), ProjectID: project, TaskIds: ids,
	})
	if err != nil {
		return indices, err
	}
	for _, row := range spend {
		indices.usd += row.Usd
		if row.Category == "unattributed" {
			indices.unattributed += row.Usd
		}
		indices.partial = indices.partial || row.IncompleteRuns > 0
	}
	return indices, nil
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
	if (i.completed > 0 && i.leadRows == 0) || (i.usd > 0 && i.unattributed/i.usd > 0.20) {
		add("indices-coverage-gap", "Live indices over the last 6h: "+i.summary()+".",
			float64(i.completed))
	}
	if s.youtrack > 0 {
		add("youtrack-stale-open", fmt.Sprintf("%d YouTrack issues lack confirmed resolution more than 24h after the linked Fleet task completed or was cancelled.", s.youtrack), float64(s.youtrack))
	}
	return out
}

func (i digestIndices) summary() string {
	waste := digestPercent(i.usd-i.unattributed, i.usd)
	if i.partial {
		waste += " (partial)"
	}
	return fmt.Sprintf("Lead coverage %s (%d/%d completed, %d Live Lead rows), Waste coverage %s",
		digestPercent(float64(i.covered), float64(i.completed)), i.covered, i.completed, i.leadRows, waste)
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
	digest := fmt.Sprintf("Fleet operations digest\nActivity 3h: %s\nIndices 6h: %s\nStale YouTrack: %d\nStuck: %d clusters, %d victims",
		firstString(strings.Join(activity, ", "), "no activity"), s.indices.summary(), s.youtrack, len(s.clusters), victims)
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
