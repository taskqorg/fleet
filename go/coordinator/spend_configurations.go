package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const comparisonMinimumTasks = 10

type configurationResult struct {
	at        time.Time
	execution string
}

func configurationPublisher(q *Request, t db.Task, pr deliveryMergedPR) (string, error) {
	ref, err := url.Parse(pr.URL)
	if err != nil || ref.Hostname() == "" || pr.Branch == "" || !validCommitSHA(pr.HeadSHA) {
		return "", nil
	}
	id, err := q.db().TaskDeliveryReviewPublisher(q.ctx(), db.TaskDeliveryReviewPublisherParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo, Host: ref.Hostname(), Branch: pr.Branch, HeadSha: pr.HeadSHA,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func configurationAcceptedExecution(q *Request, t db.Task) (string, error) {
	id, err := q.db().SpendConfigurationAcceptedExecution(q.ctx(), t.ID)
	if err != nil || id != "" {
		return id, err
	}
	if deref(t.AcceptedBy) == deliveryActor {
		raw, err := q.db().SpendConfigurationAcceptedDelivery(q.ctx(), t.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		if err == nil {
			var pr deliveryMergedPR
			if err := json.Unmarshal(raw, &pr); err != nil {
				return "", err
			}
			id, err := configurationPublisher(q, t, pr)
			if err != nil || id != "" {
				return id, err
			}
		}
	}
	if len(t.AcceptedArtifactIds) == 0 {
		return "", nil
	}
	result, err := q.db().TaskAcceptedResult(q.ctx(), db.TaskAcceptedResultParams{
		TaskID: &t.ID, Column2: jsonBytes(t.AcceptedArtifactIds),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var artifact struct {
		ExecutionID string `json:"executionId"`
	}
	err = json.Unmarshal(result, &artifact)
	return artifact.ExecutionID, err
}

func configurationCompletion(q *Request, t db.Task) (configurationResult, error) {
	if t.AcceptedAt != nil {
		id, err := configurationAcceptedExecution(q, t)
		return configurationResult{at: *t.AcceptedAt, execution: id}, err
	}
	if t.State == db.TaskStateCancelled {
		return configurationResult{}, nil
	}
	auto, pr, err := requestedAutoAcceptance(q, t)
	var conflict *HTTPError
	if errors.As(err, &conflict) && conflict.Code == 409 {
		return configurationResult{}, nil
	}
	if err != nil || !auto || pr == nil || pr.RollbackConfirmed || !deliverySuppliesResult(t, *pr) {
		return configurationResult{}, err
	}
	requirement, err := taskLiveCheck(t)
	if err != nil {
		return configurationResult{}, err
	}
	at, err := taskDeliveryMilestone(q, t, requirement, *pr)
	if err != nil || at == nil {
		return configurationResult{}, err
	}
	id, err := configurationPublisher(q, t, *pr)
	if err != nil {
		return configurationResult{}, err
	}
	rejected, err := deliveryRejectedEarlier(q, t.ID, id, *pr)
	if err != nil || rejected {
		return configurationResult{}, err
	}
	// A PR alone cannot substitute for separately required results.
	rules, err := q.db().ArtTaskArtifactRules(q.ctx(), t.ID)
	if err != nil || len(jsonStrings(rules)) != 0 {
		return configurationResult{}, err
	}
	if id != "" {
		artifacts, err := artifactRequirement(withTx(q), q.app, id, nil)
		if err != nil {
			return configurationResult{}, err
		}
		if artifacts.requiredRefused || len(artifacts.Missing)+len(artifacts.Failed)+len(artifacts.Pending)+len(artifacts.storedRequired) != 0 {
			return configurationResult{}, nil
		}
		refused, err := installedResultArtifactRefused(q, t.ID, id, nil)
		if err != nil || refused {
			return configurationResult{}, err
		}
	}
	return configurationResult{at: *at, execution: id}, nil
}

type spendConfiguration struct {
	profile, revision, model, harness, host string
}

func configurationOf(run db.SpendConfigurationRunsRow, split contract.SpendConfigurationSplit) spendConfiguration {
	c := spendConfiguration{
		profile:  firstString(run.Profile, "Unknown profile"),
		revision: firstString(run.Revision, "unknown"),
		model:    firstString(run.Model, "Unknown model"),
	}
	if split == contract.SpendConfigurationSplitHarness || split == contract.SpendConfigurationSplitBoth {
		c.harness = firstString(run.Harness, "Unknown harness")
	}
	if split == contract.SpendConfigurationSplitHost || split == contract.SpendConfigurationSplitBoth {
		c.host = firstString(run.Host, "Unknown host")
	}
	return c
}

type comparisonMetric struct {
	total float64
	known int64
	basis contract.ResourceBasis
}

func (m *comparisonMetric) add(value float64, basis contract.ResourceBasis) {
	m.total += value
	m.known++
	if m.basis == "" || basisOrder(basis) < basisOrder(m.basis) {
		m.basis = basis
	}
}

func (m comparisonMetric) average(tasks, expected int64, unit string) contract.MeasuredNumber {
	if expected == 0 || m.known != expected {
		return contract.MeasuredNumber{Basis: contract.ResourceBasisUnavailable,
			Reason: ptr(fmt.Sprintf("%d of %d %s", m.known, expected, unit))}
	}
	return contract.MeasuredNumber{Value: ptr(m.total / float64(tasks)), Basis: m.basis}
}

type comparisonBucket struct {
	tasks, runs, recovered                     int64
	priced, billed, subscription, api, elapsed comparisonMetric
}

func (b *comparisonBucket) addCost(cost *spendBucketAcc) {
	if cost == nil || cost.unpriced != 0 || len(cost.costs) == 0 {
		return
	}
	for key := range cost.costs {
		if key.currency != "USD" {
			return
		}
	}
	b.priced.known++
	for key, value := range cost.costs {
		metric := &b.billed
		if key.basis == contract.ResourceBasisSubscription {
			metric = &b.subscription
		}
		metric.add(value.value, key.basis)
	}
}

func (b *comparisonBucket) averageCost(m comparisonMetric) contract.MeasuredNumber {
	if b.priced.known != b.runs {
		return contract.MeasuredNumber{Basis: contract.ResourceBasisUnavailable,
			Reason: ptr(fmt.Sprintf("USD pricing covers %d of %d runs", b.priced.known, b.runs))}
	}
	if m.known == 0 {
		return contract.MeasuredNumber{Basis: contract.ResourceBasisUnavailable, Reason: ptr("No USD amount for this billing basis")}
	}
	return contract.MeasuredNumber{Value: ptr(m.total / float64(b.tasks)), Basis: m.basis}
}

func spendConfigurations(q *Request, r *contract.SpendConfigurationsRequest) (*contract.SpendConfigurationsReply, error) {
	if r.ProjectId != "" && r.ProjectId != "-" && !mayAccessProjectID(q.person, r.ProjectId) {
		return nil, fail(404, "Unknown project")
	}
	return spendScopedConfigurationComparison(q, &contract.SpendSummaryRequest{
		Configuration: &contract.SpendConfigurationRequest{ProjectId: r.ProjectId, Split: r.Split, Window: &r.Window},
	}, time.Time{}, time.Time{})
}

func spendScopedConfigurationComparison(q *Request, r *contract.SpendSummaryRequest, from, to time.Time) (*contract.SpendConfigurationComparison, error) {
	c := r.Configuration
	project := c.ProjectId
	if project == "" || project == "-" {
		return nil, fail(400, "Configuration comparison requires a projectId")
	}
	if deref(r.ProjectId) != "" && deref(r.ProjectId) != project ||
		len(r.ProjectIds) != 0 && !slices.Contains(r.ProjectIds, project) || slices.Contains(r.ExcludeProjectIds, project) {
		return nil, fail(400, "Configuration project is outside the Spend scope")
	}
	if c.Window != nil {
		var err error
		from, err = parseAnalyticsBound(c.Window.From)
		if err != nil {
			return nil, err
		}
		to, err = parseAnalyticsBound(c.Window.To)
		if err != nil {
			return nil, err
		}
		if !from.Before(to) {
			return nil, fail(400, "configuration.window.from must be before window.to")
		}
	}
	return spendConfigurationComparison(q, project, c.Split, from, to)
}

func spendConfigurationComparison(q *Request, project string, split contract.SpendConfigurationSplit, from, to time.Time) (*contract.SpendConfigurationComparison, error) {
	out := &contract.SpendConfigurationComparison{MinimumTasks: comparisonMinimumTasks, Rows: []contract.SpendConfigurationRow{}}
	candidates, err := q.db().SpendConfigurationCandidates(q.ctx(), db.SpendConfigurationCandidatesParams{
		ProjectID: &project, WinFrom: from, WinTo: to,
	})
	if err != nil {
		return nil, err
	}
	results := make(map[string]configurationResult, len(candidates))
	var ids, recoveryTargets []string
	for _, candidate := range candidates {
		t := candidate.Task
		result, err := configurationCompletion(q, t)
		if err != nil {
			return nil, err
		}
		if result.at.Before(from) || !result.at.Before(to) {
			continue
		}
		results[t.ID] = result
		ids = append(ids, t.ID)
		recoveryTargets = append(recoveryTargets, "task:"+t.ID)
	}
	if len(ids) == 0 {
		return out, nil
	}
	runs, err := q.db().SpendConfigurationRuns(q.ctx(), db.SpendConfigurationRunsParams{ProjectID: &project, TaskIds: ids, WinTo: to})
	if err != nil {
		return nil, err
	}
	recoveries, err := q.db().SpendConfigurationRecovery(q.ctx(), db.SpendConfigurationRecoveryParams{ProjectID: &project, Targets: recoveryTargets, WinTo: to})
	if err != nil {
		return nil, err
	}
	recovered := map[string]bool{}
	for _, action := range recoveries {
		taskID := strings.TrimPrefix(action.Target, "task:")
		if !action.At.After(results[taskID].at) {
			recovered[taskID] = true
		}
	}

	byTask := map[string][]db.SpendConfigurationRunsRow{}
	var runIDs []string
	earliest := to
	for _, run := range runs {
		taskID := deref(run.TaskID)
		result := results[taskID]
		seenAt := run.StartedAt
		if seenAt == nil {
			seenAt = run.EndedAt
		}
		if seenAt == nil || seenAt.After(result.at) {
			continue
		}
		byTask[taskID] = append(byTask[taskID], run)
		if run.StartedAt != nil && run.EndedAt != nil && !run.EndedAt.After(result.at) {
			runIDs = append(runIDs, run.ID)
			if run.StartedAt.Before(earliest) {
				earliest = *run.StartedAt
			}
		}
	}
	costByRun := map[string]*spendBucketAcc{}
	if len(runIDs) != 0 {
		costs, err := q.db().AnalyticsSpendSummary(q.ctx(), db.AnalyticsSpendSummaryParams{
			WinFrom: earliest, WinTo: to, ProjectID: &project, ExecutionIds: runIDs, GroupBy: "execution", SystemMode: "include", TokenOnlyGemini: true,
		})
		if err != nil {
			return nil, err
		}
		for _, cost := range costs {
			a := costByRun[cost.DimKey]
			if a == nil {
				a = newSpendBucketAcc()
				costByRun[cost.DimKey] = a
			}
			if err := a.add(cost); err != nil {
				return nil, err
			}
		}
	}
	buckets := map[spendConfiguration]*comparisonBucket{}
	for _, id := range ids {
		result := results[id]
		var producer db.SpendConfigurationRunsRow
		for _, run := range byTask[id] {
			if run.ID == result.execution {
				producer = run
				break
			}
		}
		config := configurationOf(producer, split)
		b := buckets[config]
		if b == nil {
			b = &comparisonBucket{}
			buckets[config] = b
		}
		b.tasks++
		var firstStart *time.Time
		for _, run := range byTask[id] {
			b.runs++
			recovered[id] = recovered[id] || run.Recovery
			if run.StartedAt != nil && (firstStart == nil || run.StartedAt.Before(*firstStart)) {
				firstStart = run.StartedAt
			}
			if run.EndedAt == nil || run.EndedAt.After(result.at) {
				continue
			}
			b.addCost(costByRun[run.ID])
			if run.ApiMs != nil && run.ApiBasis != "unavailable" {
				b.api.add(float64(*run.ApiMs), contract.ResourceBasis(run.ApiBasis))
			}
		}
		if firstStart != nil {
			b.elapsed.add(float64(result.at.Sub(*firstStart).Milliseconds()), contract.ResourceBasisMeasured)
		}
		if recovered[id] {
			b.recovered++
		}
	}
	for c, b := range buckets {
		out.Rows = append(out.Rows, contract.SpendConfigurationRow{
			Profile: c.profile, Revision: c.revision, Model: c.model, Harness: strPtr(c.harness), Host: strPtr(c.host),
			Tasks: b.tasks, Runs: b.runs, Recovered: b.recovered,
			Billed: b.averageCost(b.billed), Subscription: b.averageCost(b.subscription),
			ModelTimeMs: b.api.average(b.tasks, b.runs, "runs with model API time"),
			ElapsedMs:   b.elapsed.average(b.tasks, b.tasks, "tasks with a recorded start"),
		})
	}
	slices.SortFunc(out.Rows, func(a, b contract.SpendConfigurationRow) int {
		return cmp.Or(cmp.Compare(a.Profile, b.Profile), cmp.Compare(a.Model, b.Model), cmp.Compare(a.Revision, b.Revision),
			cmp.Compare(deref(a.Harness), deref(b.Harness)), cmp.Compare(deref(a.Host), deref(b.Host)))
	})
	return out, nil
}
