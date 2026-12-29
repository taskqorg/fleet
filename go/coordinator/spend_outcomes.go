package main

import (
	"maps"
	"slices"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// spendMoneyOf puts one figure on its side of the pair: subscription is the list-price value, every other basis was paid.
func spendMoneyOf(basis string, usd float64) *contract.SpendMoney {
	if basis == string(contract.ResourceBasisSubscription) {
		return &contract.SpendMoney{SubscriptionUsd: usd}
	}
	return &contract.SpendMoney{BilledUsd: usd}
}

// addSpend adds each side to its own side; nil is nothing known.
func addSpend(a, b *contract.SpendMoney) *contract.SpendMoney {
	if b == nil {
		return a
	}
	sum := *b
	if a != nil {
		sum.BilledUsd += a.BilledUsd
		sum.SubscriptionUsd += a.SubscriptionUsd
	}
	return &sum
}

func divideSpend(a *contract.SpendMoney, n int64) *contract.SpendMoney {
	if a == nil || n <= 0 {
		return nil
	}
	return &contract.SpendMoney{BilledUsd: a.BilledUsd / float64(n), SubscriptionUsd: a.SubscriptionUsd / float64(n)}
}

type spendAmount struct {
	Spend           *contract.SpendMoney
	Partial         bool
	Priced, Pricing int64
}

func (a *spendAmount) add(b spendAmount) {
	a.Spend = addSpend(a.Spend, b.Spend)
	a.Partial = a.Partial || b.Partial
	a.Priced += b.Priced
	a.Pricing += b.Pricing
}

type spendTaskDay struct {
	ID, Day string
	spendAmount
}

type spendOverviewDetails struct {
	Items            []contract.SpendTopItem
	TaskSpend        []spendTaskDay
	BadRuns          spendAmount
	CoverageModels   []contract.SpendUnpricedModel
	CoverageProfiles []struct {
		Profile string
		USD     float64
	}
	UnknownBotUSD float64
}

type spendTaskOutcome struct {
	bucket      int
	deliveredAt time.Time
	project     string
	fallback    bool
}

const (
	spendDelivered = iota
	spendNotDelivered
	spendInFlight
)

func spendTaskOutcomes(q *Request, params db.AnalyticsSpendSummaryParams, ids []string, includeProof bool) (map[string]spendTaskOutcome, error) {
	out := make(map[string]spendTaskOutcome)
	if params.SystemMode == "only" {
		return out, nil
	}
	rows, err := q.db().AnalyticsSpendTasks(q.ctx(), db.AnalyticsSpendTasksParams{
		TaskIds: ids, WinFrom: tstz(params.WinFrom), WinTo: tstz(params.WinTo), OutcomeSince: tstz(taskOutcomeSince), IncludeProof: includeProof,
		ProjectID: params.ProjectID, ProjectIds: params.ProjectIds, ProjectIdsNull: params.ProjectIdsNull,
		ExcludeIds: params.ExcludeIds, ExcludeNull: params.ExcludeNull,
	})
	if err != nil {
		return nil, err
	}
	proofs := make(map[string]db.AnalyticsSpendDeliveryProofsRow)
	if includeProof {
		ids := make([]string, 0, len(rows))
		for _, row := range rows {
			if row.Task.CreatedAt.After(taskOutcomeSince) {
				ids = append(ids, row.Task.ID)
			}
		}
		if len(ids) != 0 {
			retained, err := q.db().AnalyticsSpendDeliveryProofs(q.ctx(), ids)
			if err != nil {
				return nil, err
			}
			for _, proof := range retained {
				proofs[proof.TaskID] = proof
			}
		}
	}
	policies := make(map[string]deliveryProjectPolicy) // read once for each project, not for each task
	policyOf := func(projectID string) deliveryProjectPolicy {
		p, ok := policies[projectID]
		if !ok {
			p = deliveryPolicyForProject(q, projectID)
			policies[projectID] = p
		}
		return p
	}
	for _, row := range rows {
		t := row.Task
		result := spendTaskOutcome{bucket: spendInFlight, project: deref(t.ProjectID), fallback: true}
		if includeProof && t.CreatedAt.After(taskOutcomeSince) {
			p := proofs[t.ID]
			retained := db.TaskDeliveryResult{TaskID: t.ID, ProjectID: t.ProjectID}
			if sameText(p.ProjectID, t.ProjectID) {
				retained.Proof, retained.VerificationKey = p.Proof, p.VerificationKey
			}
			delivery, _, installed, err := taskOutcomeInstallationWithPolicy(q, t, retained, policyOf)
			if err != nil {
				return nil, err
			}
			if facts := projectTaskOutcome(t, delivery, false, "", taskProofObservation{}); facts != nil {
				result.fallback = false
				switch facts.State {
				case "delivered":
					result.bucket, result.deliveredAt = spendDelivered, installed
				case "lost":
					result.bucket = spendNotDelivered
				}
			}
		}
		if result.fallback {
			switch t.State {
			case db.TaskStateCompleted:
				result.bucket, result.deliveredAt = spendDelivered, t.StateAt
				if t.AcceptedAt != nil {
					result.deliveredAt = *t.AcceptedAt
				}
			case db.TaskStateFailed, db.TaskStateCancelled:
				result.bucket = spendNotDelivered
			}
		}
		if result.deliveredAt.Before(params.WinFrom) || !result.deliveredAt.Before(params.WinTo) {
			result.deliveredAt = time.Time{}
		}
		out[t.ID] = result
	}
	return out, nil
}

type spendSplit [3]spendAmount

func (s spendSplit) figures() *contract.SpendOutcomeAmounts {
	value := func(a spendAmount) *contract.SpendMoney {
		if a.Spend == nil && !a.Partial {
			return &contract.SpendMoney{}
		}
		return a.Spend
	}
	coverage := func(a spendAmount) *contract.SpendPricingCoverage {
		if a.Priced < a.Pricing {
			return &contract.SpendPricingCoverage{Priced: a.Priced, Total: a.Pricing}
		}
		return nil
	}
	return &contract.SpendOutcomeAmounts{
		Delivered: value(s[spendDelivered]), NotDelivered: value(s[spendNotDelivered]), InFlight: value(s[spendInFlight]),
		DeliveredCoverage: coverage(s[spendDelivered]), NotDeliveredCoverage: coverage(s[spendNotDelivered]),
		InFlightCoverage: coverage(s[spendInFlight]),
	}
}

type spendDeliveredProject struct {
	count int64
	cost  spendAmount
}

func summarizeSpendOutcomes(q *Request, params db.AnalyticsSpendSummaryParams, details spendOverviewDetails, overview *contract.SpendOverview, dayFor func(string) *contract.SpendOverviewDay) (map[string]spendDeliveredProject, error) {
	ids := make(map[string]bool)
	for _, entry := range details.TaskSpend {
		ids[entry.ID] = true
	}
	outcomes, err := spendTaskOutcomes(q, params, slices.Collect(maps.Keys(ids)), overview != nil)
	if err != nil {
		return nil, err
	}
	var total spendSplit
	byDay := make(map[string]spendSplit)
	deliveredCost := make(map[string]spendAmount)
	fallback := false
	for _, entry := range details.TaskSpend {
		outcome, visible := outcomes[entry.ID]
		if !visible {
			continue
		}
		fallback = fallback || outcome.fallback
		total[outcome.bucket].add(entry.spendAmount)
		daily := byDay[entry.Day]
		daily[outcome.bucket].add(entry.spendAmount)
		byDay[entry.Day] = daily
		if !outcome.deliveredAt.IsZero() {
			cost := deliveredCost[entry.ID]
			cost.add(entry.spendAmount)
			deliveredCost[entry.ID] = cost
		}
	}

	projects := make(map[string]spendDeliveredProject)
	for id, outcome := range outcomes {
		if outcome.deliveredAt.IsZero() {
			continue
		}
		fallback = fallback || outcome.fallback
		project := projects[outcome.project]
		project.count++
		cost := deliveredCost[id]
		project.cost.add(cost)
		projects[outcome.project] = project
		if overview != nil {
			day := dayFor(outcome.deliveredAt.UTC().Format(time.DateOnly))
			day.Delivered = ptr(int64OrZero(day.Delivered) + 1)
			sum := spendAmount{Spend: day.DeliveredSpend, Partial: valueOr(day.DeliveredPartial)}
			sum.add(cost)
			day.DeliveredSpend, day.DeliveredPartial = sum.Spend, ptr(sum.Partial)
		}
	}
	if overview != nil {
		for key, split := range byDay {
			dayFor(key).OutcomeSpend = split.figures()
		}
		since, err := q.db().AnalyticsReviewSpendSince(q.ctx())
		if err != nil {
			return nil, err
		}
		overview.OutcomeSpend = total.figures()
		overview.StateFallback = ptr(fallback)
		overview.ReviewSpendSince = ptr(since.UTC().Format(time.DateOnly))
		overview.FailedRun = details.BadRuns.Spend
		overview.FailedRunPartial = ptr(details.BadRuns.Partial)
		if overview.FailedRun == nil && !details.BadRuns.Partial {
			overview.FailedRun = &contract.SpendMoney{}
		}
	}
	return projects, nil
}
